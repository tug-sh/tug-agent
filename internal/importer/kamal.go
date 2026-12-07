package importer

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"

	"tug.sh/pkg/protocol"
)

func checkKamal(ctx context.Context) PanelInfo {
	proxyFound, proxyImage := inspectContainerImage(ctx, "kamal-proxy")
	hasKamalContainers := hasKamalLabeledContainers(ctx)
	dirExists := false
	for _, candidate := range []string{"/root/.kamal", "/home/ubuntu/.kamal", "/home/deploy/.kamal"} {
		if fi, err := os.Stat(candidate); err == nil && fi.IsDir() {
			dirExists = true
			break
		}
	}

	if !proxyFound && !hasKamalContainers && !dirExists {
		return PanelInfo{Name: "kamal", IsInstalled: false}
	}

	version := "v2 (kamal-proxy)"
	if proxyFound {
		if tag := extractVersionFromImage(proxyImage); tag != "" {
			version = "kamal-proxy " + tag
		}
	} else if hasKamalContainers {
		version = "v1/v2 (auto-detected)"
	}

	return PanelInfo{
		Name:                "kamal",
		Version:             version,
		IsInstalled:         true,
		IsCompatible:        true,
		CompatibilityStatus: "compatible",
		Notes:               "Kamal detected. Services, container environment variables, and kamal-proxy / Traefik routes can be scanned and imported.",
	}
}

func hasKamalLabeledContainers(ctx context.Context) bool {
	cmd := exec.CommandContext(ctx, "docker", "ps", "-a", "--filter", "label=service", "--filter", "label=role", "--format", "{{.ID}}")
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) != ""
}

// ScanKamal discovers Kamal-managed services via Docker labels (`service`, `role`),
// extracts live environment variables from Docker inspect, and resolves domains from
// `kamal-proxy list` (Kamal v2) or Traefik labels (Kamal v1).
func ScanKamal(ctx context.Context) ([]protocol.ImportProjectPlan, error) {
	cmd := exec.CommandContext(ctx, "docker", "ps", "-a", "--filter", "label=service", "--format", "{{.Names}}\t{{.Label \"service\"}}\t{{.Label \"role\"}}")
	out, err := cmd.Output()
	if err != nil {
		return ScanDockerCompose(ctx)
	}

	serviceContainers := make(map[string][]string)
	var order []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) < 2 {
			continue
		}
		cname := strings.TrimSpace(parts[0])
		svc := strings.TrimSpace(parts[1])
		if cname == "" || svc == "" {
			continue
		}
		low := strings.ToLower(cname)
		if strings.Contains(low, "kamal-proxy") || strings.Contains(low, "traefik") || shouldIgnoreProject(svc, cname) {
			continue
		}
		if _, exists := serviceContainers[svc]; !exists {
			order = append(order, svc)
		}
		serviceContainers[svc] = append(serviceContainers[svc], cname)
	}

	// Best-effort read of active routes from kamal-proxy (Kamal v2)
	proxyRoutes := readKamalProxyRoutes(ctx)

	var projects []protocol.ImportProjectPlan
	for _, svc := range order {
		containers := serviceContainers[svc]
		env := inspectContainerEnv(ctx, containers[0])
		compose := generateFallbackCompose(ctx, containers)

		routes := proxyRoutes[svc]
		if len(routes) == 0 {
			routes = extractRoutesFromContainers(ctx, containers)
		}

		var warnings []string
		if len(routes) == 0 {
			warnings = append(warnings, "No kamal-proxy or Traefik domain routes detected for this service.")
		}

		projects = append(projects, protocol.ImportProjectPlan{
			ID:              slugify(svc),
			Name:            svc,
			SourceType:      "kamal",
			OriginalCompose: compose,
			CleanedCompose:  compose,
			Env:             env,
			Domains:         routes,
			Containers:      containers,
			Warnings:        warnings,
		})
	}

	if len(projects) == 0 {
		return ScanDockerCompose(ctx)
	}
	return projects, nil
}

func readKamalProxyRoutes(ctx context.Context) map[string][]protocol.ImportDomainRoute {
	out, err := exec.CommandContext(ctx, "docker", "exec", "kamal-proxy", "kamal-proxy", "list").Output()
	if err != nil {
		return nil
	}
	return parseKamalProxyList(string(out))
}

// parseKamalProxyList parses tabular output from `kamal-proxy list`:
// Service   Host              Path   Target            State    TLS
// myapp     app.example.com   /      172.17.0.3:3000   running  yes
func parseKamalProxyList(raw string) map[string][]protocol.ImportDomainRoute {
	routes := make(map[string][]protocol.ImportDomainRoute)
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		if strings.EqualFold(fields[0], "service") {
			continue
		}
		svc := fields[0]
		hostField := fields[1]
		if hostField == "*" || hostField == "-" || hostField == "" {
			continue
		}
		https := true
		for _, f := range fields[3:] {
			low := strings.ToLower(f)
			if low == "no" || low == "false" {
				https = false
			}
		}
		for _, dom := range strings.Split(hostField, ",") {
			dom = strings.ToLower(strings.TrimSpace(dom))
			if dom == "" || dom == "*" {
				continue
			}
			routes[svc] = append(routes[svc], protocol.ImportDomainRoute{
				Domain:        dom,
				TargetService: slugify(svc),
				HTTPS:         https,
			})
		}
	}
	return routes
}

func inspectContainerEnv(ctx context.Context, containerName string) map[string]string {
	out, err := exec.CommandContext(ctx, "docker", "inspect", containerName, "--format", "{{json .Config.Env}}").Output()
	if err != nil {
		return map[string]string{}
	}
	var pairs []string
	if err := json.Unmarshal(out, &pairs); err != nil {
		return map[string]string{}
	}
	skipKeys := map[string]bool{
		"PATH": true, "HOME": true, "HOSTNAME": true, "TERM": true,
		"LANG": true, "LC_ALL": true, "SHLVL": true, "PWD": true,
	}
	env := make(map[string]string)
	for _, entry := range pairs {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" || skipKeys[k] {
			continue
		}
		env[k] = v
	}
	return env
}
