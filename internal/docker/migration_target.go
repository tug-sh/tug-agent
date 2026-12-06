package docker

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type targetMigrationSession struct {
	id         string
	dir        string
	fifoPath   string
	sshUser    string
	pubKey     string
	cancel     context.CancelFunc
	done       chan struct{}
	loadOut    string
	loadErr    error
	cleanupOne sync.Once
	timer      *time.Timer
}

var (
	targetMigMu       sync.Mutex
	targetMigSessions = map[string]*targetMigrationSession{}
)

func sanitizeMigrationID(id string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(id) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// PrepareTargetReceiver sets up a pure-transport migration receiver on the
// target VPS:
//  1. Confirms this agent itself can talk to the local Docker daemon.
//  2. Creates a private FIFO owned by the SSH login user.
//  3. Installs a restricted ephemeral SSH key in that user's authorized_keys
//     that ONLY permits "probe" (connectivity check) and "stream" (writing raw
//     image bytes into the FIFO) — no shell, no forwarding, no Docker access
//     needed for the SSH user.
//  4. Starts `docker load` in the background using this agent's own Docker
//     privileges, reading directly from the FIFO with zero extra disk usage.
func PrepareTargetReceiver(ctx context.Context, migrationID, ephemeralPublicKey, preferredUser string) (string, string, error) {
	cleanID := sanitizeMigrationID(migrationID)
	if cleanID == "" {
		return "", "", fmt.Errorf("valid migration_id is required")
	}
	cleanKey, keyErr := sanitizeSSHPublicKey(ephemeralPublicKey)
	if keyErr != nil {
		return "", "", keyErr
	}
	ephemeralPublicKey = cleanKey

	// Verify the target agent itself can access Docker before opening the tunnel.
	if out, err := combined(ctx, "info", "--format", "{{.ServerVersion}}"); err != nil {
		return "", "", fmt.Errorf("target agent cannot access Docker: %w (%s)", err, strings.TrimSpace(out))
	}

	// Clean up any stale session with the same ID.
	CleanupTargetReceiver(cleanID)

	username, sshDir, uid, gid := migrationTargetUser(preferredUser)
	if username == "" || sshDir == "" {
		return "", "", fmt.Errorf("target ssh user %q does not exist", preferredUser)
	}

	// Create private directory and FIFO for streaming the image tar directly into docker load.
	baseDir, baseErr := migrationRuntimeBaseDir()
	if baseErr != nil {
		return "", "", fmt.Errorf("failed to create migration runtime dir: %w", baseErr)
	}
	dir, dirErr := os.MkdirTemp(baseDir, "tug-mig-"+cleanID+"-*")
	if dirErr != nil {
		return "", "", fmt.Errorf("failed to create migration staging dir: %w", dirErr)
	}
	_ = os.Chmod(dir, 0750)

	fifoPath := filepath.Join(dir, "image.tar")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", fmt.Errorf("failed to create migration FIFO: %w", err)
	}
	_ = os.Chmod(fifoPath, 0600)

	if uid >= 0 && gid >= 0 && os.Geteuid() == 0 {
		_ = os.Chown(dir, uid, gid)
		_ = os.Chown(fifoPath, uid, gid)
	}

	// Restrict the ephemeral SSH key so it can ONLY answer "probe" or stream bytes into the FIFO.
	forcedCmd := fmt.Sprintf("sh -c 'case $SSH_ORIGINAL_COMMAND in probe) echo TUG_MIG_OK;; stream) cat > %s;; *) exit 1;; esac'", fifoPath)
	restrictedLine := fmt.Sprintf(`restrict,command="%s" %s`, forcedCmd, ephemeralPublicKey)

	if err := installAuthorizedKeyLine(sshDir, uid, gid, ephemeralPublicKey, restrictedLine); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", err
	}

	loadCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	session := &targetMigrationSession{
		id:       cleanID,
		dir:      dir,
		fifoPath: fifoPath,
		sshUser:  username,
		pubKey:   ephemeralPublicKey,
		cancel:   cancel,
		done:     make(chan struct{}),
	}

	session.timer = time.AfterFunc(30*time.Minute, func() {
		CleanupTargetReceiver(cleanID)
	})

	targetMigMu.Lock()
	targetMigSessions[cleanID] = session
	targetMigMu.Unlock()

	// Start the FIFO -> docker load reader goroutine under this agent's Docker permissions.
	go func() {
		defer close(session.done)

		f, err := os.Open(fifoPath)
		if err != nil {
			session.loadErr = fmt.Errorf("failed to open migration FIFO: %w", err)
			return
		}
		defer f.Close()

		if loadCtx.Err() != nil {
			session.loadErr = loadCtx.Err()
			return
		}

		var out bytes.Buffer
		cmd := execCommandContext(loadCtx, "docker", "load")
		cmd.Stdin = f
		cmd.Stdout = &out
		cmd.Stderr = &out
		err = cmd.Run()
		session.loadOut = strings.TrimSpace(out.String())
		if err != nil {
			if session.loadOut != "" {
				session.loadErr = fmt.Errorf("docker load failed: %w\n%s", err, session.loadOut)
			} else {
				session.loadErr = fmt.Errorf("docker load failed: %w", err)
			}
		}
	}()

	return username, fifoPath, nil
}

// FinalizeTargetReceiver waits for the streamed image to finish loading via
// docker load, starts the container with its runtime arguments using the target
// agent's own Docker permissions, verifies status and HEALTHCHECK, and cleans
// up the FIFO and ephemeral SSH key.
func FinalizeTargetReceiver(
	ctx context.Context,
	migrationID string,
	containerName string,
	imageTag string,
	originalImage string,
	runArgs []string,
	report func(string),
) error {
	cleanID := sanitizeMigrationID(migrationID)
	if cleanID == "" {
		return fmt.Errorf("valid migration_id is required")
	}
	containerName = strings.TrimPrefix(strings.TrimSpace(containerName), "/")
	imageTag = strings.TrimSpace(imageTag)
	if containerName == "" || imageTag == "" {
		CleanupTargetReceiver(cleanID)
		return fmt.Errorf("container_name and migration_image_tag are required")
	}

	note := func(format string, args ...any) {
		if report != nil {
			report(fmt.Sprintf(format, args...))
		}
	}

	targetMigMu.Lock()
	session := targetMigSessions[cleanID]
	targetMigMu.Unlock()
	if session == nil {
		return fmt.Errorf("migration session %q not found on target agent (it may have expired)", cleanID)
	}
	defer CleanupTargetReceiver(cleanID)

	// 1. Wait for docker load (reading from FIFO) to complete.
	select {
	case <-session.done:
	case <-ctx.Done():
		return fmt.Errorf("timed out waiting for docker load on target: %w", ctx.Err())
	}
	if session.loadErr != nil {
		return session.loadErr
	}
	if session.loadOut != "" {
		for _, line := range strings.Split(session.loadOut, "\n") {
			if trimmed := strings.TrimSpace(line); trimmed != "" {
				note("%s", trimmed)
			}
		}
	}

	// 2. Retag loaded snapshot back to its original image name when available so
	// the migrated container keeps its clean image name instead of a temporary
	// tug-migrated-* tag, then start it using the agent's own Docker privileges.
	runImage := imageTag
	cleanOriginal := strings.TrimSpace(originalImage)
	if cleanOriginal != "" && cleanOriginal != imageTag && !strings.HasPrefix(cleanOriginal, "sha256:") && !strings.HasPrefix(cleanOriginal, "tug-migrated-") {
		if _, tagErr := combined(ctx, "tag", imageTag, cleanOriginal); tagErr == nil {
			runImage = cleanOriginal
			defer func() {
				_, _ = combined(context.Background(), "rmi", imageTag)
			}()
		}
	}

	if !validContainerRe.MatchString(containerName) {
		return fmt.Errorf("invalid target container name %q", containerName)
	}
	safeRunArgs, argErr := validateMigrationRunArgs(runArgs)
	if argErr != nil {
		return fmt.Errorf("unsafe migration run arguments: %w", argErr)
	}

	note("[step:start_target] Starting container %s on target VPS...", containerName)
	_, _ = combined(ctx, "rm", "-f", containerName)

	args := make([]string, 0, len(safeRunArgs)+5)
	args = append(args, "run", "-d", "--name", containerName)
	args = append(args, safeRunArgs...)
	args = append(args, runImage)

	cidOut, err := combined(ctx, args...)
	if err != nil {
		return fmt.Errorf("failed to start container %s on target: %w\n%s", containerName, err, strings.TrimSpace(cidOut))
	}
	cidLines := strings.Split(strings.TrimSpace(cidOut), "\n")
	cid := strings.TrimSpace(cidLines[len(cidLines)-1])

	// 3. Verify container status and Docker HEALTHCHECK (up to 5x2s while starting).
	note("[step:verify_health] Verifying container status & health on target VPS...")
	time.Sleep(2 * time.Second)

	inspectStatus := func() (string, string) {
		st, err := output(ctx, "inspect", "--format={{.State.Status}}", cid)
		if err != nil {
			st = "unknown"
		}
		h, err := output(ctx, "inspect", "--format={{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}", cid)
		if err != nil || strings.TrimSpace(h) == "" {
			h = "none"
		}
		return strings.TrimSpace(st), strings.TrimSpace(h)
	}

	status, health := inspectStatus()
	for tries := 0; health == "starting" && tries < 5; tries++ {
		time.Sleep(2 * time.Second)
		status, health = inspectStatus()
	}

	if status != "running" || health == "unhealthy" {
		logsOut, _ := combined(ctx, "logs", "--tail", "25", cid)
		detail := strings.TrimSpace(logsOut)
		if detail != "" {
			return fmt.Errorf("CONTAINER_ERROR: container %s failed health verification (status: %s, health: %s)\n%s", containerName, status, health, detail)
		}
		return fmt.Errorf("CONTAINER_ERROR: container %s failed health verification (status: %s, health: %s)", containerName, status, health)
	}

	shortCID := cid
	if len(shortCID) > 12 {
		shortCID = shortCID[:12]
	}
	if health != "" && health != "none" {
		note("✓ Container %s verified on target (ID: %s, Status: %s, Health: %s).", containerName, shortCID, status, health)
	} else {
		note("✓ Container %s successfully restored & running on target (ID: %s, Status: %s).", containerName, shortCID, status)
	}

	return nil
}

// CleanupTargetReceiver idempotently cancels any pending FIFO reader, removes
// the staging directory, and strips the ephemeral SSH key from authorized_keys.
func CleanupTargetReceiver(migrationID string) {
	cleanID := sanitizeMigrationID(migrationID)
	if cleanID == "" {
		return
	}

	targetMigMu.Lock()
	session := targetMigSessions[cleanID]
	delete(targetMigSessions, cleanID)
	targetMigMu.Unlock()

	if session == nil {
		return
	}

	session.cleanupOne.Do(func() {
		if session.timer != nil {
			session.timer.Stop()
		}
		session.cancel()

		// Unblock os.Open(fifoPath) if no SSH writer ever connected.
		if w, err := os.OpenFile(session.fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}

		_ = os.RemoveAll(session.dir)
		_ = CleanupMigrationTargetKey(context.Background(), session.pubKey, session.sshUser)
	})
}

func installAuthorizedKeyLine(sshDir string, uid, gid int, rawPubKey, line string) error {
	if err := os.MkdirAll(sshDir, 0700); err != nil {
		return fmt.Errorf("failed to create .ssh directory: %w", err)
	}
	if uid >= 0 && gid >= 0 && os.Geteuid() == 0 {
		_ = os.Chown(sshDir, uid, gid)
	}

	authKeysPath := filepath.Join(sshDir, "authorized_keys")
	if existing, err := os.ReadFile(authKeysPath); err == nil {
		if strings.Contains(string(existing), rawPubKey) {
			return nil
		}
	}

	f, err := os.OpenFile(authKeysPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("failed to open authorized_keys: %w", err)
	}
	defer f.Close()

	if _, err := f.WriteString("\n" + line + "\n"); err != nil {
		return fmt.Errorf("failed to write key to authorized_keys: %w", err)
	}
	if uid >= 0 && gid >= 0 && os.Geteuid() == 0 {
		_ = os.Chown(authKeysPath, uid, gid)
	}
	return nil
}
