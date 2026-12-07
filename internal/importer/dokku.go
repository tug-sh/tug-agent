package importer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"tug.sh/pkg/protocol"
)

func checkDokku(ctx context.Context) PanelInfo {
	basePath := "/home/dokku"
	dirExists := false
	if fi, err := os.Stat(basePath); err == nil && fi.IsDir() {
		dirExists = true
	}
	varDirExists := false
	if fi, err := os.Stat("/var/lib/dokku"); err == nil && fi.IsDir() {
		varDirExists = true
	}
	_, binErr := exec.LookPath("dokku")

	if !dirExists && !varDirExists && binErr != nil {
		return PanelInfo{Name: "dokku", IsInstalled: false}
	}

	version := ""
	if raw, err := os.ReadFile("/var/lib/dokku/VERSION"); err == nil {
		version = strings.TrimSpace(string(raw))
	}
	if version == "" && binErr == nil {
		if out, err := exec.CommandContext(ctx, "dokku", "version").Output(); err == nil {
			version = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "dokku version"))
		}
	}
	if version == "" {
		version = "auto-detected"
	}

	return PanelInfo{
		Name:                "dokku",
		Version:             version,
		IsInstalled:         true,
		IsCompatible:        true,
		CompatibilityStatus: "compatible",
		Notes:               "Dokku detected. App ENV files, VHOST domains, and running containers can be scanned and imported.",
		BasePath:            basePath,
	}
}

// ScanDokku inspects /home/dokku/<app> directories (ENV, VHOST, TLS) and running
// Dokku containers to build migration plans.
func ScanDokku(ctx context.Context, basePath string) ([]protocol.ImportProjectPlan, error) {
	if strings.TrimSpace(basePath) == "" {
		basePath = "/home/dokku"
	}
	entries, err := os.ReadDir(basePath)
	if err != nil {
		return ScanDockerCompose(ctx)
	}

	skipDirs := map[string]bool{
		"tls": true, ".ssh": true, ".basher": true, ".dokkurc": true,
		"data": true, "services": true, "plugins": true,
	}

	var projects []protocol.ImportProjectPlan
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		appName := entry.Name()
		if strings.HasPrefix(appName, ".") || skipDirs[strings.ToLower(appName)] {
			continue
		}
		appDir := filepath.Join(basePath, appName)
		if !looksLikeDokkuAppDir(appDir) {
			continue
		}

		env := make(map[string]string)
		if envBytes, err := os.ReadFile(filepath.Join(appDir, "ENV")); err == nil {
			env = parseDokkuEnv(string(envBytes))
		}

		hasTLS := false
		if _, err := os.Stat(filepath.Join(appDir, "tls", "server.crt")); err == nil {
			hasTLS = true
		}

		domains := readDokkuDomains(appDir, appName, hasTLS)
		containers := findDokkuContainers(ctx, appName)
		compose := generateFallbackCompose(ctx, containers)
		if len(containers) == 0 {
			compose = "version: '3.8'\nservices:\n  " + slugify(appName) + ":\n    image: dokku/" + appName + ":latest\n    restart: unless-stopped\n"
		}

		var warnings []string
		if len(domains) == 0 {
			warnings = append(warnings, "No VHOST domains found in /home/dokku/"+appName+".")
		}
		if len(containers) == 0 {
			warnings = append(warnings, "No running containers matched this Dokku app; image defaulted to dokku/"+appName+":latest.")
		}

		projects = append(projects, protocol.ImportProjectPlan{
			ID:              slugify(appName),
			Name:            appName,
			SourceType:      "dokku",
			OriginalCompose: compose,
			CleanedCompose:  compose,
			Env:             env,
			Domains:         domains,
			Containers:      containers,
			Warnings:        warnings,
		})
	}

	return projects, nil
}

func looksLikeDokkuAppDir(appDir string) bool {
	markers := []string{"ENV", "VHOST", "URLS", "DOKKU_SCALE", "DOCKER_OPTIONS_RUN", "HEAD", "refs"}
	for _, m := range markers {
		if _, err := os.Stat(filepath.Join(appDir, m)); err == nil {
			return true
		}
	}
	return false
}

// parseDokkuEnv parses Dokku's /home/dokku/<app>/ENV format (`export KEY='VAL'`).
func parseDokkuEnv(raw string) map[string]string {
	var cleaned strings.Builder
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "export ") {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "export "))
		}
		cleaned.WriteString(trimmed)
		cleaned.WriteByte('\n')
	}
	return ParseEnvFile(cleaned.String())
}

func readDokkuDomains(appDir, appName string, hasTLS bool) []protocol.ImportDomainRoute {
	seen := make(map[string]bool)
	var routes []protocol.ImportDomainRoute
	for _, fname := range []string{"VHOST", "DOMAINS"} {
		data, err := os.ReadFile(filepath.Join(appDir, fname))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			dom := strings.ToLower(strings.TrimSpace(line))
			if dom == "" || strings.HasPrefix(dom, "#") || seen[dom] {
				continue
			}
			seen[dom] = true
			routes = append(routes, protocol.ImportDomainRoute{
				Domain:        dom,
				TargetService: slugify(appName),
				TargetPort:    5000,
				HTTPS:         hasTLS,
			})
		}
	}
	return routes
}

func findDokkuContainers(ctx context.Context, appName string) []string {
	cmd := exec.CommandContext(ctx, "docker", "ps", "-a", "--filter", "label=com.dokku.app-name="+appName, "--format", "{{.Names}}")
	out, err := cmd.Output()
	seen := make(map[string]bool)
	var names []string
	if err == nil {
		for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			l = strings.TrimSpace(l)
			if l != "" && !seen[l] {
				seen[l] = true
				names = append(names, l)
			}
		}
	}
	if len(names) > 0 {
		return names
	}
	// Fallback: Dokku container naming convention `<app>.web.1`, `<app>.worker.1`
	cmd2 := exec.CommandContext(ctx, "docker", "ps", "-a", "--format", "{{.Names}}")
	out2, err2 := cmd2.Output()
	if err2 != nil {
		return nil
	}
	prefix := appName + "."
	for _, l := range strings.Split(strings.TrimSpace(string(out2)), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, prefix) && !seen[l] {
			seen[l] = true
			names = append(names, l)
		}
	}
	return names
}
