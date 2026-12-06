package docker

import (
	"encoding/base64"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	validSSHUserRe    = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	validSSHHostRe    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,252}$`)
	validContainerRe  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	validPortSpecRe   = regexp.MustCompile(`^[0-9a-fA-F.:]+(:[0-9]+)?(/[a-z]+)?$`)
	allowedKeyTypes   = map[string]bool{
		"ssh-ed25519":                         true,
		"ssh-rsa":                             true,
		"ecdsa-sha2-nistp256":                 true,
		"ecdsa-sha2-nistp384":                 true,
		"ecdsa-sha2-nistp521":                 true,
		"sk-ssh-ed25519@openssh.com":          true,
		"sk-ecdsa-sha2-nistp256@openssh.com":  true,
	}
	allowedRestarts = map[string]bool{
		"no":             true,
		"always":         true,
		"unless-stopped": true,
		"on-failure":     true,
	}
)

func validateSSHUser(u string) error {
	if !validSSHUserRe.MatchString(u) {
		return fmt.Errorf("invalid ssh user %q", u)
	}
	return nil
}

func validateSSHHost(host string) error {
	if host == "" || strings.HasPrefix(host, "-") || len(host) > 253 {
		return fmt.Errorf("invalid target host %q", host)
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	if validSSHHostRe.MatchString(host) {
		return nil
	}
	return fmt.Errorf("invalid target host %q", host)
}

// sanitizeSSHPublicKey ensures the authorized key is a single canonical
// "<keytype> <base64>" entry with no newlines or injected authorized_keys options.
func sanitizeSSHPublicKey(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return "", fmt.Errorf("invalid ssh public key")
	}
	fields := strings.Fields(raw)
	if len(fields) < 2 {
		return "", fmt.Errorf("malformed ssh public key")
	}
	keyType := fields[0]
	keyBlob := fields[1]
	if !allowedKeyTypes[keyType] {
		return "", fmt.Errorf("unsupported ssh key type %q", keyType)
	}
	decoded, err := base64.StdEncoding.DecodeString(keyBlob)
	if err != nil || len(decoded) < 16 {
		return "", fmt.Errorf("invalid ssh public key encoding")
	}
	return keyType + " " + keyBlob, nil
}

func migrationRuntimeBaseDir() (string, error) {
	if os.Geteuid() == 0 {
		dir := "/run/tug-agent/migrations"
		if err := os.MkdirAll(dir, 0o700); err == nil {
			_ = os.Chmod(dir, 0o700)
			return dir, nil
		}
	}
	dir, err := os.MkdirTemp("", "tug-mig-runtime-*")
	if err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	return dir, nil
}

func writePrivateTempKey(ephemeralPrivateKey string) (string, func(), error) {
	dir, err := os.MkdirTemp("", "tug-mig-key-*")
	if err != nil {
		return "", nil, fmt.Errorf("failed to create private key dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	keyPath := filepath.Join(dir, "id_ed25519")
	f, err := os.OpenFile(keyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("failed to create ephemeral key file: %w", err)
	}
	if _, err := f.WriteString(ephemeralPrivateKey + "\n"); err != nil {
		_ = f.Close()
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	return keyPath, func() { _ = os.RemoveAll(dir) }, nil
}

// validateMigrationRunArgs restricts target docker run flags strictly to safe
// port bindings, restart policies, and container labels, preventing lateral
// privilege escalation via --privileged, host bind mounts, or --entrypoint.
func validateMigrationRunArgs(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		flag := raw[i]
		switch flag {
		case "-p":
			if i+1 >= len(raw) {
				return nil, fmt.Errorf("missing value for -p")
			}
			val := strings.TrimSpace(raw[i+1])
			if !validPortSpecRe.MatchString(val) || strings.HasPrefix(val, "-") {
				return nil, fmt.Errorf("invalid port mapping %q", val)
			}
			out = append(out, "-p", val)
			i++
		case "--restart":
			if i+1 >= len(raw) {
				return nil, fmt.Errorf("missing value for --restart")
			}
			val := strings.TrimSpace(raw[i+1])
			if !allowedRestarts[val] && !strings.HasPrefix(val, "on-failure:") {
				return nil, fmt.Errorf("invalid restart policy %q", val)
			}
			out = append(out, "--restart", val)
			i++
		case "--label":
			if i+1 >= len(raw) {
				return nil, fmt.Errorf("missing value for --label")
			}
			val := raw[i+1]
			if strings.ContainsRune(val, 0) || !strings.Contains(val, "=") || strings.HasPrefix(val, "-") {
				return nil, fmt.Errorf("invalid label argument")
			}
			out = append(out, "--label", val)
			i++
		default:
			return nil, fmt.Errorf("disallowed docker run flag in migration: %q", flag)
		}
	}
	return out, nil
}

func posixSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
