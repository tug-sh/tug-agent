package importer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"tug.sh/pkg/protocol"
)

type capRoverConfig struct {
	RootDomain     string                        `json:"rootDomain"`
	HasRootSSL     bool                          `json:"hasRootSsl"`
	AppDefinitions map[string]capRoverAppDef     `json:"appDefinitions"`
}

type capRoverAppDef struct {
	HasDefaultSubDomainSSL bool `json:"hasDefaultSubDomainSsl"`
	NotExposeAsWebApp      bool `json:"notExposeAsWebApp"`
	ContainerHTTPPort      any  `json:"containerHttpPort"`
	CustomDomain           []struct {
		PublicDomain string `json:"publicDomain"`
		HasSSL       bool   `json:"hasSsl"`
	} `json:"customDomain"`
	EnvVars []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	} `json:"envVars"`
	Volumes []struct {
		ContainerPath string `json:"containerPath"`
		VolumeName    string `json:"volumeName"`
		HostPath      string `json:"hostPath"`
	} `json:"volumes"`
}

func checkCapRover(ctx context.Context) PanelInfo {
	basePath := "/captain"
	cfgPath := filepath.Join(basePath, "data", "config-captain.json")
	cfgExists := false
	if _, err := os.Stat(cfgPath); err == nil {
		cfgExists = true
	}
	containerFound, imageTag := inspectContainerImage(ctx, "captain-captain")
	if !cfgExists && !containerFound {
		return PanelInfo{Name: "caprover", IsInstalled: false}
	}

	version := extractVersionFromImage(imageTag)
	if version == "" {
		version = "auto-detected"
	}

	return PanelInfo{
		Name:                "caprover",
		Version:             version,
		IsInstalled:         true,
		IsCompatible:        true,
		CompatibilityStatus: "compatible",
		Notes:               "CapRover detected. App definitions, custom domains, SSL settings, volumes, and ENV vars from /captain/data/config-captain.json are supported.",
		BasePath:            basePath,
	}
}

// ScanCapRover parses /captain/data/config-captain.json and matches live
// `srv-captain--<app>` containers to construct complete migration plans.
func ScanCapRover(ctx context.Context, basePath string) ([]protocol.ImportProjectPlan, error) {
	if strings.TrimSpace(basePath) == "" {
		basePath = "/captain"
	}
	cfgBytes, err := os.ReadFile(filepath.Join(basePath, "data", "config-captain.json"))
	if err != nil {
		return ScanDockerCompose(ctx)
	}
	cfg, err := parseCapRoverConfig(cfgBytes)
	if err != nil {
		return nil, fmt.Errorf("parse caprover config: %w", err)
	}

	names := make([]string, 0, len(cfg.AppDefinitions))
	for name := range cfg.AppDefinitions {
		names = append(names, name)
	}
	sort.Strings(names)

	var projects []protocol.ImportProjectPlan
	for _, appName := range names {
		def := cfg.AppDefinitions[appName]
		containers := findCapRoverContainers(ctx, appName)

		env := make(map[string]string, len(def.EnvVars))
		for _, pair := range def.EnvVars {
			if strings.TrimSpace(pair.Key) != "" {
				env[pair.Key] = pair.Value
			}
		}

		port := parseCapRoverPort(def.ContainerHTTPPort)
		var domains []protocol.ImportDomainRoute
		if !def.NotExposeAsWebApp {
			seen := make(map[string]bool)
			for _, cd := range def.CustomDomain {
				dom := strings.ToLower(strings.TrimSpace(cd.PublicDomain))
				if dom != "" && !seen[dom] {
					seen[dom] = true
					domains = append(domains, protocol.ImportDomainRoute{
						Domain:        dom,
						TargetService: slugify(appName),
						TargetPort:    port,
						HTTPS:         cd.HasSSL,
					})
				}
			}
			if root := strings.TrimSpace(cfg.RootDomain); root != "" {
				defaultDom := strings.ToLower(appName + "." + root)
				if !seen[defaultDom] {
					domains = append(domains, protocol.ImportDomainRoute{
						Domain:        defaultDom,
						TargetService: slugify(appName),
						TargetPort:    port,
						HTTPS:         def.HasDefaultSubDomainSSL,
					})
				}
			}
		}

		compose := buildCapRoverCompose(ctx, appName, containers, def)
		var warnings []string
		if len(containers) == 0 {
			warnings = append(warnings, "No running srv-captain--"+appName+" containers found.")
		}

		projects = append(projects, protocol.ImportProjectPlan{
			ID:              slugify(appName),
			Name:            appName,
			SourceType:      "caprover",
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

func parseCapRoverConfig(raw []byte) (capRoverConfig, error) {
	var cfg capRoverConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return capRoverConfig{}, err
	}
	return cfg, nil
}

func parseCapRoverPort(raw any) int {
	switch v := raw.(type) {
	case float64:
		if v > 0 {
			return int(v)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			return n
		}
	}
	return 80
}

func findCapRoverContainers(ctx context.Context, appName string) []string {
	out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--format", "{{.Names}}").Output()
	if err != nil {
		return nil
	}
	prefix := "srv-captain--" + appName
	var names []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		l = strings.TrimSpace(l)
		if l == prefix || strings.HasPrefix(l, prefix+".") {
			names = append(names, l)
		}
	}
	return names
}

func buildCapRoverCompose(ctx context.Context, appName string, containers []string, def capRoverAppDef) string {
	image := "img-captain-" + appName + ":latest"
	if len(containers) > 0 {
		if out, err := exec.CommandContext(ctx, "docker", "inspect", containers[0], "--format", "{{.Config.Image}}").Output(); err == nil {
			if img := strings.TrimSpace(string(out)); img != "" {
				image = img
			}
		}
	}
	var sb strings.Builder
	sb.WriteString("version: '3.8'\nservices:\n")
	sb.WriteString(fmt.Sprintf("  %s:\n    image: %s\n    restart: unless-stopped\n", slugify(appName), image))
	if len(def.Volumes) > 0 {
		sb.WriteString("    volumes:\n")
		for _, v := range def.Volumes {
			if v.ContainerPath == "" {
				continue
			}
			src := v.HostPath
			if src == "" && v.VolumeName != "" {
				src = "captain--" + v.VolumeName
			}
			if src != "" {
				sb.WriteString(fmt.Sprintf("      - %s:%s\n", src, v.ContainerPath))
			}
		}
	}
	return sb.String()
}
