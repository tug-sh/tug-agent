package security

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
)

type FirewallRule struct {
	Port     string
	Protocol string // "tcp", "udp", "both"
	Action   string // "allow", "deny", "limit"
	SourceIP string
}

func validateFirewallPort(port string) (string, error) {
	port = strings.TrimSpace(port)
	if port == "" || strings.HasPrefix(port, "-") {
		return "", fmt.Errorf("invalid port")
	}
	parts := strings.Split(port, ":")
	if len(parts) > 2 {
		return "", fmt.Errorf("invalid port range %q", port)
	}
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("port out of range: %q", port)
		}
	}
	if len(parts) == 2 {
		a, _ := strconv.Atoi(parts[0])
		b, _ := strconv.Atoi(parts[1])
		if a > b {
			return "", fmt.Errorf("invalid port range %q", port)
		}
	}
	return port, nil
}

func validateFirewallRule(rule FirewallRule) (port, action, protocol, source string, err error) {
	port, err = validateFirewallPort(rule.Port)
	if err != nil {
		return "", "", "", "", err
	}
	action = strings.ToLower(strings.TrimSpace(rule.Action))
	if action == "" {
		action = "allow"
	}
	if action != "allow" && action != "deny" && action != "limit" {
		return "", "", "", "", fmt.Errorf("invalid firewall action %q", rule.Action)
	}
	protocol = strings.ToLower(strings.TrimSpace(rule.Protocol))
	if protocol == "" || protocol == "both" {
		protocol = "tcp"
	}
	if protocol != "tcp" && protocol != "udp" {
		return "", "", "", "", fmt.Errorf("invalid firewall protocol %q", rule.Protocol)
	}
	source = strings.TrimSpace(rule.SourceIP)
	if source != "" && source != "0.0.0.0/0" && source != "::/0" {
		if _, parseAddrErr := netip.ParseAddr(source); parseAddrErr != nil {
			if _, parsePrefixErr := netip.ParsePrefix(source); parsePrefixErr != nil {
				return "", "", "", "", fmt.Errorf("invalid source IP/CIDR %q", source)
			}
		}
	} else {
		source = ""
	}
	return port, action, protocol, source, nil
}

// ApplyFirewallRule executes ufw commands to enforce firewall rules on Linux VPS.
func ApplyFirewallRule(ctx context.Context, rule FirewallRule) error {
	port, action, protocol, source, err := validateFirewallRule(rule)
	if err != nil {
		return err
	}

	args := []string{action}
	if source != "" {
		args = append(args, "from", source, "to", "any")
	}
	args = append(args, "port", port, "proto", protocol)

	cmd := exec.CommandContext(ctx, "ufw", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ufw error: %s: %w", string(out), err)
	}

	return nil
}

// DeleteFirewallRule deletes a ufw rule from the Linux VPS.
func DeleteFirewallRule(ctx context.Context, rule FirewallRule) error {
	port, action, protocol, source, err := validateFirewallRule(rule)
	if err != nil {
		return err
	}

	args := []string{"delete", action}
	if source != "" {
		args = append(args, "from", source, "to", "any")
	}
	args = append(args, "port", port, "proto", protocol)

	cmd := exec.CommandContext(ctx, "ufw", args...)
	_ = cmd.Run()
	return nil
}
