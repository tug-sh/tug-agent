// Package lifecycle manages the agent's own installation on the host: self
// update of the binary and detached uninstall.
package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const maxUpdateBinaryBytes = 100 << 20 // 100 MiB

func validateUpdateURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("invalid update URL")
	}
	if parsed.User != nil {
		return fmt.Errorf("update URL must not contain credentials")
	}
	host := strings.ToLower(parsed.Hostname())
	isLoopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		isLoopback = true
	}
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && isLoopback) {
		return fmt.Errorf("update URL must use https")
	}
	if isLoopback {
		return nil
	}
	// Allow official tug.sh / GitHub release hosts, plus the configured API host if custom.
	allowedExact := map[string]bool{
		"api.tug.sh":                         true,
		"tug.sh":                             true,
		"github.com":                         true,
		"objects.githubusercontent.com":      true,
		"release-assets.githubusercontent.com": true,
	}
	if apiWS := strings.TrimSpace(os.Getenv("TUG_API_WS_URL")); apiWS != "" {
		if parsedAPI, err := url.Parse(apiWS); err == nil && parsedAPI.Hostname() != "" {
			allowedExact[strings.ToLower(parsedAPI.Hostname())] = true
		}
	}
	if allowedExact[host] {
		return nil
	}
	return fmt.Errorf("untrusted update host %q", host)
}

type Updater struct{}

func NewUpdater() *Updater {
	return &Updater{}
}

type ProgressFunc func(downloaded uint64, total uint64, percent int)

// progressReportInterval throttles download progress frames sent to the API.
const progressReportInterval = 250 * time.Millisecond

type progressReader struct {
	reader     io.Reader
	total      uint64
	downloaded uint64
	lastReport time.Time
	lastPct    int
	onProgress ProgressFunc
}

func (progress *progressReader) Read(buffer []byte) (int, error) {
	bytesRead, err := progress.reader.Read(buffer)
	if bytesRead == 0 {
		return bytesRead, err
	}
	progress.downloaded += uint64(bytesRead)
	if progress.total == 0 || progress.onProgress == nil {
		return bytesRead, err
	}

	percent := int((progress.downloaded * 100) / progress.total)
	now := time.Now()
	if percent == progress.lastPct && now.Sub(progress.lastReport) <= progressReportInterval {
		return bytesRead, err
	}
	progress.lastPct = percent
	progress.lastReport = now
	progress.onProgress(progress.downloaded, progress.total, percent)
	return bytesRead, err
}

func (updater *Updater) SafeUpdate(ctx context.Context, binaryURL string) error {
	return updater.SafeUpdateWithProgress(ctx, binaryURL, "", nil)
}

// SafeUpdateWithProgress downloads, health-tests, and swaps in the new binary.
// expectedVersion, when set, is the version the caller asked for: the downloaded
// binary is asked to report its own version and the swap is refused on a
// mismatch. This is what turns "the release host is still serving the old build"
// from a silent no-op that restarts into the same version into a clear failure.
func (updater *Updater) SafeUpdateWithProgress(ctx context.Context, binaryURL string, expectedVersion string, onProgress ProgressFunc) error {
	if err := validateUpdateURL(binaryURL); err != nil {
		return fmt.Errorf("refusing untrusted update URL: %w", err)
	}

	downloadCtx, cancelDownload := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancelDownload()

	request, err := http.NewRequestWithContext(downloadCtx, http.MethodGet, binaryURL, nil)
	if err != nil {
		return fmt.Errorf("failed to create update request: %w", err)
	}
	client := &http.Client{
		Timeout: 120 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			return validateUpdateURL(req.URL.String())
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("failed to download update binary: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download server returned HTTP status %d", response.StatusCode)
	}

	totalBytes := uint64(0)
	if response.ContentLength > 0 {
		if response.ContentLength > maxUpdateBinaryBytes {
			return fmt.Errorf("update binary exceeds maximum size (%d bytes)", maxUpdateBinaryBytes)
		}
		totalBytes = uint64(response.ContentLength)
	}

	currentBinary, err := os.Executable()
	if err == nil {
		currentBinary = strings.TrimSpace(strings.TrimSuffix(currentBinary, " (deleted)"))
	} else {
		currentBinary = "/usr/local/bin/tug-agent"
	}

	limitedBody := io.LimitReader(response.Body, maxUpdateBinaryBytes+1)
	hasher := sha256.New()
	var reader io.Reader = io.TeeReader(limitedBody, hasher)
	if onProgress != nil {
		reader = &progressReader{
			reader:     reader,
			total:      totalBytes,
			onProgress: onProgress,
		}
	}

	file, err := os.CreateTemp(filepath.Dir(currentBinary), ".tug-agent.next-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary binary: %w", err)
	}
	nextBinary := file.Name()

	written, copyErr := io.Copy(file, reader)
	syncErr := file.Sync()
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(nextBinary)
		return fmt.Errorf("failed to read binary payload: %w", copyErr)
	}
	if syncErr != nil || closeErr != nil {
		_ = os.Remove(nextBinary)
		return fmt.Errorf("failed to save temporary binary")
	}
	if written < 1000 || written > maxUpdateBinaryBytes {
		_ = os.Remove(nextBinary)
		return fmt.Errorf("invalid binary size (%d bytes)", written)
	}

	if expectedSHA := strings.ToLower(strings.TrimSpace(os.Getenv("TUG_UPDATE_SHA256"))); expectedSHA != "" {
		actualSHA := hex.EncodeToString(hasher.Sum(nil))
		if actualSHA != expectedSHA {
			_ = os.Remove(nextBinary)
			return fmt.Errorf("update binary sha256 mismatch (got %s)", actualSHA)
		}
	}
	if err := os.Chmod(nextBinary, 0o755); err != nil {
		_ = os.Remove(nextBinary)
		return fmt.Errorf("failed to chmod temporary binary: %w", err)
	}

	if onProgress != nil && totalBytes > 0 {
		onProgress(uint64(written), uint64(written), 100)
	}

	testCtx, cancelTest := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelTest()

	testCmd := exec.CommandContext(testCtx, nextBinary, "--test-mode")
	if err := testCmd.Start(); err != nil {
		_ = os.Remove(nextBinary)
		return fmt.Errorf("new binary execution test failed: %w", err)
	}
	if err := testCmd.Wait(); err != nil {
		_ = os.Remove(nextBinary)
		return fmt.Errorf("new binary failed health test: %w", err)
	}

	// Refuse the swap when the downloaded binary is not the version that was
	// asked for. Without this the agent would restart into the very same build
	// the release host handed back, and the task would still close as a success.
	if expected := normalizeReportedVersion(expectedVersion); expected != "" {
		got, err := binaryVersion(ctx, nextBinary)
		if err != nil {
			_ = os.Remove(nextBinary)
			return fmt.Errorf("could not read the downloaded binary's version: %w", err)
		}
		if got != expected {
			_ = os.Remove(nextBinary)
			return fmt.Errorf(
				"the release host served agent v%s, not the requested v%s. The requested release is probably not published yet",
				got, expected,
			)
		}
	}

	if err := os.Rename(nextBinary, currentBinary); err != nil {
		return fmt.Errorf("failed to replace agent binary: %w", err)
	}

	return nil
}

// binaryVersion asks a built agent binary to print its version. The command
// prints "tug-agent v<version>"; only the number is returned.
func binaryVersion(ctx context.Context, path string) (string, error) {
	versionCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(versionCtx, path, "version").Output()
	if err != nil {
		return "", err
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) == 0 {
		return "", fmt.Errorf("empty version output")
	}
	return normalizeReportedVersion(fields[len(fields)-1]), nil
}

func normalizeReportedVersion(value string) string {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "v")
	if strings.EqualFold(value, "latest") {
		return ""
	}
	return value
}
