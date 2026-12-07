package importer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractRoutesAndCleanCompose(t *testing.T) {
	rawCompose := `version: '3.8'
services:
  web:
    image: nginx:alpine
    ports:
      - "80:80"
    labels:
      - "traefik.enable=true"
      - "traefik.http.routers.web.rule=Host('app.example.com')"
      - "traefik.http.routers.web.entrypoints=websecure"
      - "traefik.http.services.web.loadbalancer.server.port=80"
      - "coolify.managed=true"
  db:
    image: postgres:15
    environment:
      POSTGRES_PASSWORD: secret
`

	result := ExtractRoutesAndCleanCompose(rawCompose)

	if len(result.Routes) != 1 {
		t.Fatalf("expected 1 route, got %d", len(result.Routes))
	}

	route := result.Routes[0]
	if route.Domain != "app.example.com" {
		t.Errorf("expected domain app.example.com, got %s", route.Domain)
	}
	if route.TargetPort != 80 {
		t.Errorf("expected target port 80, got %d", route.TargetPort)
	}
	if route.TargetService != "web" {
		t.Errorf("expected target service 'web', got %s", route.TargetService)
	}

	// Cleaned YAML must not contain Traefik or Coolify labels
	if strings.Contains(result.CleanedYAML, "traefik.") {
		t.Errorf("cleaned YAML still contains traefik labels:\n%s", result.CleanedYAML)
	}
	if strings.Contains(result.CleanedYAML, "coolify.") {
		t.Errorf("cleaned YAML still contains coolify labels:\n%s", result.CleanedYAML)
	}
	if !strings.Contains(result.CleanedYAML, "image: nginx:alpine") {
		t.Errorf("cleaned YAML lost service image:\n%s", result.CleanedYAML)
	}
	if !strings.Contains(result.CleanedYAML, "image: postgres:15") {
		t.Errorf("cleaned YAML lost db service:\n%s", result.CleanedYAML)
	}
}

func TestParseEnvFile(t *testing.T) {
	rawEnv := `
# Configuration
PORT=3000
DATABASE_URL="postgres://user:pass@localhost:5432/db"
NODE_ENV='production'
EMPTY_VAL=
# Comment line
`
	env := ParseEnvFile(rawEnv)

	if env["PORT"] != "3000" {
		t.Errorf("expected PORT=3000, got %q", env["PORT"])
	}
	if env["DATABASE_URL"] != "postgres://user:pass@localhost:5432/db" {
		t.Errorf("expected unquoted DATABASE_URL, got %q", env["DATABASE_URL"])
	}
	if env["NODE_ENV"] != "production" {
		t.Errorf("expected unquoted NODE_ENV, got %q", env["NODE_ENV"])
	}
	if _, ok := env["EMPTY_VAL"]; !ok {
		t.Errorf("expected EMPTY_VAL to be present in map")
	}
	if _, ok := env["# Comment line"]; ok {
		t.Errorf("comments should not be in map")
	}
}

func TestSlugify(t *testing.T) {
	cases := map[string]string{
		"My Great App":      "my-great-app",
		"coolify_service_1": "coolify-service-1",
		"Dokploy-App!":      "dokploy-app",
		"  spaces  ":        "spaces",
	}

	for in, expected := range cases {
		got := slugify(in)
		if got != expected {
			t.Errorf("slugify(%q) = %q, want %q", in, got, expected)
		}
	}
}

func TestExtractVersionFromImage(t *testing.T) {
	if got := extractVersionFromImage("dokploy/dokploy:v0.8.4"); got != "v0.8.4" {
		t.Errorf("extractVersionFromImage() = %q, want v0.8.4", got)
	}
	if got := extractVersionFromImage("ghcr.io/coollabsio/coolify:v4.0.0-beta.330"); got != "v4.0.0-beta.330" {
		t.Errorf("extractVersionFromImage() = %q, want v4.0.0-beta.330", got)
	}
}

func TestParseDokkuEnvAndScan(t *testing.T) {
	dir := t.TempDir()
	appDir := filepath.Join(dir, "billing-api")
	if err := os.MkdirAll(filepath.Join(appDir, "tls"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(appDir, "ENV"), []byte("export PORT='8080'\nexport DATABASE_URL='postgres://u:p@db/app'\n"), 0o600)
	_ = os.WriteFile(filepath.Join(appDir, "VHOST"), []byte("billing.example.com\n"), 0o644)
	_ = os.WriteFile(filepath.Join(appDir, "tls", "server.crt"), []byte("cert"), 0o644)

	projects, err := ScanDokku(context.Background(), dir)
	if err != nil {
		t.Fatalf("ScanDokku failed: %v", err)
	}
	if len(projects) != 1 {
		t.Fatalf("expected 1 dokku project, got %d", len(projects))
	}
	p := projects[0]
	if p.Name != "billing-api" || p.SourceType != "dokku" {
		t.Fatalf("unexpected project metadata: %+v", p)
	}
	if p.Env["PORT"] != "8080" || p.Env["DATABASE_URL"] != "postgres://u:p@db/app" {
		t.Fatalf("unexpected env: %+v", p.Env)
	}
	if len(p.Domains) != 1 || p.Domains[0].Domain != "billing.example.com" || !p.Domains[0].HTTPS {
		t.Fatalf("unexpected domains: %+v", p.Domains)
	}
}

func TestParseKamalProxyList(t *testing.T) {
	raw := `
Service      Host                              Path  Target           State    TLS
northstar    app.northstar.dev,www.northstar.dev  /  172.18.0.5:3000  running  yes
internal     *                                 /     172.18.0.6:4000  running  no
docs         docs.northstar.dev                /     172.18.0.7:80    running  no
`
	routes := parseKamalProxyList(raw)
	if len(routes["northstar"]) != 2 {
		t.Fatalf("expected 2 routes for northstar, got %+v", routes["northstar"])
	}
	if routes["northstar"][0].Domain != "app.northstar.dev" || !routes["northstar"][0].HTTPS {
		t.Fatalf("unexpected first route: %+v", routes["northstar"][0])
	}
	if len(routes["internal"]) != 0 {
		t.Fatalf("wildcard host should be skipped, got %+v", routes["internal"])
	}
	if len(routes["docs"]) != 1 || routes["docs"][0].HTTPS {
		t.Fatalf("expected docs route with HTTPS=false, got %+v", routes["docs"])
	}
}

func TestScanCapRover(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
		"rootDomain": "apps.example.com",
		"hasRootSsl": true,
		"appDefinitions": {
			"shop-web": {
				"hasDefaultSubDomainSsl": true,
				"notExposeAsWebApp": false,
				"containerHttpPort": 3000,
				"customDomain": [
					{ "publicDomain": "shop.example.com", "hasSsl": true }
				],
				"envVars": [
					{ "key": "NODE_ENV", "value": "production" }
				],
				"volumes": [
					{ "containerPath": "/app/uploads", "volumeName": "shop-uploads" }
				]
			}
		}
	}`
	_ = os.WriteFile(filepath.Join(dataDir, "config-captain.json"), []byte(cfgJSON), 0o600)

	projects, err := ScanCapRover(context.Background(), dir)
	if err != nil {
		t.Fatalf("ScanCapRover failed: %v", err)
	}
	if len(projects) != 1 {
		t.Fatalf("expected 1 caprover project, got %d", len(projects))
	}
	p := projects[0]
	if p.Name != "shop-web" || p.SourceType != "caprover" {
		t.Fatalf("unexpected project: %+v", p)
	}
	if p.Env["NODE_ENV"] != "production" {
		t.Fatalf("expected NODE_ENV=production, got %+v", p.Env)
	}
	if len(p.Domains) != 2 || p.Domains[0].Domain != "shop.example.com" || p.Domains[0].TargetPort != 3000 {
		t.Fatalf("unexpected domains: %+v", p.Domains)
	}
	if !strings.Contains(p.CleanedCompose, "captain--shop-uploads:/app/uploads") {
		t.Fatalf("expected volume mapping in compose:\n%s", p.CleanedCompose)
	}
}
