package router

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// PortConflict describes a running container occupying TugRouter's HTTP/HTTPS
// ports (80/443) or running a competing reverse proxy (Traefik, kamal-proxy, etc.).
type PortConflict struct {
	ContainerID string
	Name        string
	Image       string
	Ports       []int
}

func (c PortConflict) Summary() string {
	if len(c.Ports) > 0 {
		parts := make([]string, 0, len(c.Ports))
		for _, p := range c.Ports {
			parts = append(parts, strconv.Itoa(p))
		}
		return fmt.Sprintf("%s (%s, ports %s)", c.Name, c.Image, strings.Join(parts, "/"))
	}
	return fmt.Sprintf("%s (%s, competing reverse proxy)", c.Name, c.Image)
}

func (r *Router) findPortConflicts(ctx context.Context) []PortConflict {
	out, err := exec.CommandContext(ctx, "docker", "ps", "--format", "{{.ID}}\t{{.Names}}\t{{.Image}}\t{{.Ports}}").Output()
	if err != nil {
		return nil
	}
	httpPort := r.spec.HTTPPort
	if httpPort <= 0 {
		httpPort = 80
	}
	httpsPort := r.spec.HTTPSPort
	if httpsPort <= 0 {
		httpsPort = 443
	}
	return parseDockerPortConflicts(string(out), httpPort, httpsPort)
}

func parseDockerPortConflicts(dockerPSOutput string, httpPort, httpsPort int) []PortConflict {
	var conflicts []PortConflict
	for _, line := range strings.Split(dockerPSOutput, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 3 {
			continue
		}
		id := strings.TrimSpace(parts[0])
		name := strings.TrimSpace(parts[1])
		image := strings.TrimSpace(parts[2])
		rawPorts := ""
		if len(parts) >= 4 {
			rawPorts = strings.TrimSpace(parts[3])
		}

		lowName := strings.ToLower(name)
		if lowName == appLabel || strings.HasPrefix(lowName, containerPrefix) {
			continue
		}

		matchedPorts := matchPublishedPorts(rawPorts, httpPort, httpsPort)
		if len(matchedPorts) > 0 || isKnownCompetingProxy(name, image) {
			conflicts = append(conflicts, PortConflict{
				ContainerID: id,
				Name:        name,
				Image:       image,
				Ports:       matchedPorts,
			})
		}
	}
	return conflicts
}

func matchPublishedPorts(rawPorts string, httpPort, httpsPort int) []int {
	if rawPorts == "" {
		return nil
	}
	seen := make(map[int]bool)
	var out []int
	for _, chunk := range strings.Split(rawPorts, ",") {
		entry := strings.TrimSpace(chunk)
		arrow := strings.Index(entry, "->")
		if arrow <= 0 {
			continue
		}
		hostSide := entry[:arrow]
		colon := strings.LastIndex(hostSide, ":")
		portStr := hostSide
		if colon >= 0 {
			portStr = hostSide[colon+1:]
		}
		p, err := strconv.Atoi(strings.TrimSpace(portStr))
		if err != nil {
			continue
		}
		if (p == httpPort || p == httpsPort) && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func isKnownCompetingProxy(name, image string) bool {
	combined := strings.ToLower(name + " " + image)
	for _, needle := range []string{
		"dokploy-traefik",
		"coolify-proxy",
		"kamal-proxy",
		"captain-nginx",
		"nginx-proxy-manager",
		"traefik",
	} {
		if strings.Contains(combined, needle) {
			return true
		}
	}
	return false
}
