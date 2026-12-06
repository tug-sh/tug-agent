package lifecycle

import (
	"fmt"
	"os"
	"os/exec"
)

func RunDetachedUninstall(cleanDocker bool) error {
	mode := "keep"
	if cleanDocker {
		mode = "clean"
	}

	privateDir := "/run/tug-agent"
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		privateDir = "/var/lib/tug"
		if err2 := os.MkdirAll(privateDir, 0o700); err2 != nil {
			return fmt.Errorf("cannot create private uninstall dir: %w", err2)
		}
	}
	_ = os.Chmod(privateDir, 0o700)

	tmpFile, err := os.CreateTemp(privateDir, "tug-uninstall-*.sh")
	if err != nil {
		return fmt.Errorf("cannot create uninstall script: %w", err)
	}
	scriptPath := tmpFile.Name()
	script := fmt.Sprintf(`#!/usr/bin/env sh
set -eu

systemctl stop tug-agent.service || true
systemctl disable tug-agent.service || true
rm -f /etc/systemd/system/tug-agent.service
systemctl daemon-reload || true
rm -rf /etc/tug /var/lib/tug

if [ "%s" = "clean" ]; then
  docker ps -aq | xargs -r docker rm -f
fi

rm -f /usr/local/bin/tug-agent /usr/local/bin/tug /usr/local/bin/tug-agent.next /usr/local/bin/tug.next
rm -f "$0"
`, mode)

	if _, err := tmpFile.WriteString(script); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(scriptPath)
		return err
	}
	if err := tmpFile.Chmod(0o700); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(scriptPath)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(scriptPath)
		return err
	}

	cmd := exec.Command("nohup", scriptPath)
	if err := cmd.Start(); err != nil {
		return err
	}
	return nil
}
