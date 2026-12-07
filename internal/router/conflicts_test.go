package router

import "testing"

func TestParseDockerPortConflicts(t *testing.T) {
	ps := "" +
		"aaa111\tdokploy-traefik\ttraefik:v3.1\t0.0.0.0:80->80/tcp, [::]:80->80/tcp, 0.0.0.0:443->443/tcp\n" +
		"bbb222\tkamal-proxy\tghcr.io/basecamp/kamal-proxy:v0.8.7\t0.0.0.0:80->80/tcp, 0.0.0.0:443->443/tcp\n" +
		"ccc333\ttug-router-9f1a2b3c\tcaddy:2-alpine\t0.0.0.0:80->80/tcp, 0.0.0.0:443->443/tcp\n" +
		"ddd444\tmy-postgres\tpostgres:17-alpine\t127.0.0.1:5432->5432/tcp\n" +
		"eee555\tcaptain-nginx.1.xyz\tnginx:1.25\t\n"

	conflicts := parseDockerPortConflicts(ps, 80, 443)
	if len(conflicts) != 3 {
		t.Fatalf("expected 3 conflicts (dokploy-traefik, kamal-proxy, captain-nginx), got %d: %+v", len(conflicts), conflicts)
	}
	if conflicts[0].Name != "dokploy-traefik" || len(conflicts[0].Ports) != 2 {
		t.Fatalf("unexpected first conflict: %+v", conflicts[0])
	}
	if conflicts[1].Name != "kamal-proxy" || len(conflicts[1].Ports) != 2 {
		t.Fatalf("unexpected second conflict: %+v", conflicts[1])
	}
	if conflicts[2].Name != "captain-nginx.1.xyz" {
		t.Fatalf("expected Swarm captain-nginx to be detected even without explicit ps ports, got %+v", conflicts[2])
	}
}
