package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// MigrateContainerTransportOnly snapshots the source container and streams its
// image tar over SSH using the restricted "stream" command (which writes
// directly into the target tug-agent's FIFO). It returns the container's
// metadata and structured `docker run` arguments so the target agent can start
// and verify the container using its own Docker privileges.
func (manager *Manager) MigrateContainerTransportOnly(
	ctx context.Context,
	containerID string,
	targetIP string,
	targetSSHPort int,
	sshUser string,
	ephemeralPrivateKey string,
	report func(string),
) (containerName string, tempImageTag string, originalImage string, runArgs []string, err error) {
	note := func(format string, args ...any) {
		if report != nil {
			report(fmt.Sprintf(format, args...))
		}
	}

	containerID = strings.TrimSpace(containerID)
	targetIP = strings.TrimSpace(targetIP)
	ephemeralPrivateKey = strings.TrimSpace(ephemeralPrivateKey)
	sshUser = strings.TrimSpace(sshUser)
	if sshUser == "" {
		sshUser = "root"
	}
	if containerID == "" || targetIP == "" || ephemeralPrivateKey == "" {
		return "", "", "", nil, fmt.Errorf("container_id, target_ip, and ephemeral_key are required")
	}
	if targetSSHPort <= 0 {
		targetSSHPort = 22
	}

	// 1. Inspect container info (name, original image, ports, restart policy, labels).
	note("[step:snapshot] Inspecting container %s...", containerID)
	containerName = containerID

	if inspectJSON, inspectErr := output(ctx, "inspect", containerID); inspectErr == nil {
		var inspectList []struct {
			Name   string `json:"Name"`
			Config struct {
				Image  string            `json:"Image"`
				Labels map[string]string `json:"Labels"`
			} `json:"Config"`
			HostConfig struct {
				RestartPolicy struct {
					Name string `json:"Name"`
				} `json:"RestartPolicy"`
				PortBindings map[string][]struct {
					HostIP   string `json:"HostIp"`
					HostPort string `json:"HostPort"`
				} `json:"PortBindings"`
			} `json:"HostConfig"`
		}
		if unmarshalErr := json.Unmarshal([]byte(inspectJSON), &inspectList); unmarshalErr == nil && len(inspectList) > 0 {
			info := inspectList[0]
			containerName = strings.TrimPrefix(strings.TrimSpace(info.Name), "/")
			if img := strings.TrimSpace(info.Config.Image); img != "" && !strings.HasPrefix(img, "sha256:") {
				originalImage = img
			}

			for containerPort, bindings := range info.HostConfig.PortBindings {
				for _, b := range bindings {
					if b.HostPort != "" {
						if b.HostIP != "" && b.HostIP != "0.0.0.0" {
							runArgs = append(runArgs, "-p", fmt.Sprintf("%s:%s:%s", b.HostIP, b.HostPort, containerPort))
						} else {
							runArgs = append(runArgs, "-p", fmt.Sprintf("%s:%s", b.HostPort, containerPort))
						}
					}
				}
			}

			if r := info.HostConfig.RestartPolicy.Name; r != "" && r != "no" {
				runArgs = append(runArgs, "--restart", r)
			}

			for k, v := range info.Config.Labels {
				runArgs = append(runArgs, "--label", fmt.Sprintf("%s=%s", k, v))
			}
		}
	} else {
		name, nameErr := output(ctx, "inspect", "--format={{.Name}}", containerID)
		if nameErr != nil {
			return "", "", "", nil, fmt.Errorf("failed to inspect container name: %w", nameErr)
		}
		containerName = strings.TrimPrefix(strings.TrimSpace(name), "/")
	}

	// 2. Commit container to temporary snapshot image (source stays online).
	tempImageTag = fmt.Sprintf("tug-migrated-%s:%d", containerID, time.Now().Unix())
	note("[step:snapshot] Committing container %s to snapshot image %s...", containerName, tempImageTag)
	if out, commitErr := combined(ctx, "commit", containerID, tempImageTag); commitErr != nil {
		return "", "", "", nil, fmt.Errorf("failed to commit container image: %w\n%s", commitErr, strings.TrimSpace(out))
	}
	defer func() {
		_, _ = combined(context.Background(), "rmi", tempImageTag)
	}()

	var imageSizeBytes int64
	if szStr, szErr := output(ctx, "image", "inspect", "--format={{.Size}}", tempImageTag); szErr == nil {
		_, _ = fmt.Sscanf(strings.TrimSpace(szStr), "%d", &imageSizeBytes)
	}
	if imageSizeBytes > 0 {
		note("[step:transfer] Committed image size: %.1f MB. Streaming to %s:%d...", float64(imageSizeBytes)/(1024*1024), targetIP, targetSSHPort)
	} else {
		note("[step:transfer] Streaming image to %s:%d...", targetIP, targetSSHPort)
	}

	if err := validateSSHUser(sshUser); err != nil {
		return "", "", "", nil, err
	}
	if err := validateSSHHost(targetIP); err != nil {
		return "", "", "", nil, err
	}

	// 3. Write ephemeral private key to private temp file.
	keyPath, cleanupKey, writeErr := writePrivateTempKey(ephemeralPrivateKey)
	if writeErr != nil {
		return "", "", "", nil, fmt.Errorf("failed to write ephemeral private key: %w", writeErr)
	}
	defer cleanupKey()

	// 4. Stream `docker save` directly into target agent's FIFO via restricted SSH "stream".
	sshArgs := []string{
		"-p", fmt.Sprintf("%d", targetSSHPort),
		"-i", keyPath,
		"-o", "BatchMode=yes",
		"-o", "NumberOfPasswordPrompts=0",
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "ConnectTimeout=15",
		"--",
		fmt.Sprintf("%s@%s", sshUser, targetIP),
		"stream",
	}

	cmdSSH := execCommandContext(ctx, "ssh", sshArgs...)
	cmdSave := execCommandContext(ctx, "docker", "save", tempImageTag)

	var sshOut bytes.Buffer
	var saveErr bytes.Buffer
	cmdSSH.Stdout = &sshOut
	cmdSSH.Stderr = &sshOut
	cmdSave.Stderr = &saveErr

	pipeReader, pipeWriter, pipeErr := os.Pipe()
	if pipeErr != nil {
		return "", "", "", nil, fmt.Errorf("failed to create transfer pipe: %w", pipeErr)
	}

	pw := &progressWriter{
		target:  pipeWriter,
		total:   imageSizeBytes,
		lastLog: time.Now(),
		report:  note,
	}
	cmdSave.Stdout = pw
	cmdSSH.Stdin = pipeReader

	if startErr := cmdSave.Start(); startErr != nil {
		pipeReader.Close()
		pipeWriter.Close()
		return "", "", "", nil, fmt.Errorf("failed to start docker save: %w", startErr)
	}
	if startErr := cmdSSH.Start(); startErr != nil {
		pipeReader.Close()
		pipeWriter.Close()
		return "", "", "", nil, fmt.Errorf("failed to start ssh transfer: %w", startErr)
	}

	saveDone := make(chan error, 1)
	go func() {
		e := cmdSave.Wait()
		pipeWriter.Close()
		saveDone <- e
	}()

	sshErr := cmdSSH.Wait()
	pipeReader.Close()
	saveWaitErr := <-saveDone

	if sshErr != nil {
		detail := sshNoise(sshOut.String())
		if detail == "" {
			detail = fmt.Sprintf("could not stream to %s@%s:%d over SSH", sshUser, targetIP, targetSSHPort)
		}
		return "", "", "", nil, fmt.Errorf("ssh image transfer failed: %w (%s)", sshErr, detail)
	}
	if saveWaitErr != nil {
		return "", "", "", nil, fmt.Errorf("docker save failed: %w (%s)", saveWaitErr, strings.TrimSpace(saveErr.String()))
	}

	note("[step:transfer] Image transfer completed (100%%).")
	return containerName, tempImageTag, originalImage, runArgs, nil
}
