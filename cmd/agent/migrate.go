package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"tug.sh/pkg/protocol"
	"tug.sh/services/agent/internal/config"
	"tug.sh/services/agent/internal/docker"
	"tug.sh/services/agent/internal/importer"
	"tug.sh/services/agent/internal/router"
)

type migrateOptions struct {
	apply           bool
	source          string
	asJSON          bool
	disableOldProxy bool
	yes             bool
	help            bool
	projects        []string
}

func parseMigrateArgs(args []string) migrateOptions {
	opts := migrateOptions{source: "auto"}
	// Skip leading "migrate" token if present.
	start := 0
	if len(args) > 0 && strings.EqualFold(strings.TrimSpace(args[0]), "migrate") {
		start = 1
	}
	for i := start; i < len(args); i++ {
		tok := strings.TrimSpace(args[i])
		switch {
		case tok == "scan" || tok == "--scan":
			opts.apply = false
		case tok == "apply" || tok == "--apply":
			opts.apply = true
		case tok == "--json":
			opts.asJSON = true
		case tok == "--disable-old-proxy":
			opts.disableOldProxy = true
		case tok == "--yes" || tok == "-y":
			opts.yes = true
		case tok == "--help" || tok == "-h" || tok == "help":
			opts.help = true
		case strings.HasPrefix(tok, "--source="):
			opts.source = strings.TrimSpace(strings.TrimPrefix(tok, "--source="))
		case tok == "--source" && i+1 < len(args):
			i++
			opts.source = strings.TrimSpace(args[i])
		case strings.HasPrefix(tok, "--project="):
			if val := strings.TrimSpace(strings.TrimPrefix(tok, "--project=")); val != "" {
				opts.projects = append(opts.projects, val)
			}
		case tok == "--project" && i+1 < len(args):
			i++
			if val := strings.TrimSpace(args[i]); val != "" {
				opts.projects = append(opts.projects, val)
			}
		}
	}
	if opts.source == "" {
		opts.source = "auto"
	}
	return opts
}

func printMigrateHelp() {
	fmt.Println("\033[1;36mtug migrate\033[0m - Detect and migrate workloads from Dokploy, Coolify, CapRover, Dokku, Kamal, or Docker Compose")
	fmt.Println()
	fmt.Println("\033[1;33mUSAGE:\033[0m")
	fmt.Println("  tug migrate [scan|apply] [flags]")
	fmt.Println()
	fmt.Println("\033[1;33mFLAGS:\033[0m")
	fmt.Println("  --scan                  Dry-run discovery of installed panel, containers, ENV, and domains (default)")
	fmt.Println("  --apply                 Write cleaned compose & .env files into Tug apps sandbox and configure routes")
	fmt.Println("  --source=<panel>        Force source: auto, dokploy, coolify, caprover, dokku, kamal, docker")
	fmt.Println("  --project=<name>        Import only the named project (may be repeated)")
	fmt.Println("  --disable-old-proxy     Stop legacy Traefik / kamal-proxy / captain-nginx container during apply")
	fmt.Println("  --json                  Emit machine-readable JSON output")
	fmt.Println("  -y, --yes               Skip interactive confirmation prompt when using --apply")
	fmt.Println()
}

func runMigrate(cfg config.Config, args []string) error {
	opts := parseMigrateArgs(args)
	if opts.help {
		printMigrateHelp()
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var dockerMgr *docker.Manager
	var rt *router.Router
	if opts.apply {
		dockerMgr = docker.NewManager()
		rt = router.New(dockerMgr, router.SpecFromConfig(cfg))
	}
	mgr := importer.New(dockerMgr, rt)

	scanRes, err := mgr.Scan(ctx, opts.source)
	if err != nil {
		return err
	}

	if !opts.apply {
		if opts.asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(scanRes)
		}
		printMigrateScanReport(scanRes)
		return nil
	}

	selected := filterProjects(scanRes.Projects, opts.projects)
	if len(selected) == 0 {
		return fmt.Errorf("no matching projects found to migrate (detected source: %s)", scanRes.DetectedSource)
	}

	if !opts.yes && !opts.asJSON {
		printMigrateScanReport(scanRes)
		fmt.Printf("\nProceed to import %d project(s) into Tug sandbox", len(selected))
		if opts.disableOldProxy {
			fmt.Print(" and stop legacy reverse proxy")
		}
		fmt.Print("? [y/N]: ")
		reader := bufio.NewReader(os.Stdin)
		answer, _ := reader.ReadString('\n')
		answer = strings.ToLower(strings.TrimSpace(answer))
		if answer != "y" && answer != "yes" {
			fmt.Println("Migration cancelled.")
			return nil
		}
	}

	req := protocol.ImportApplyRequest{
		DisableOldProxy: opts.disableOldProxy,
		Projects:        make([]protocol.ImportProjectApply, 0, len(selected)),
	}
	for _, p := range selected {
		compose := p.CleanedCompose
		if strings.TrimSpace(compose) == "" {
			compose = p.OriginalCompose
		}
		req.Projects = append(req.Projects, protocol.ImportProjectApply{
			Name:       p.Name,
			Compose:    compose,
			Env:        p.Env,
			Domains:    p.Domains,
			SourceType: p.SourceType,
			SourceID:   p.SourceID,
		})
	}

	applyRes, err := mgr.Apply(ctx, req)
	if err != nil {
		return err
	}
	if opts.asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(applyRes)
	}
	printMigrateApplyReport(applyRes)
	return nil
}

func filterProjects(all []protocol.ImportProjectPlan, names []string) []protocol.ImportProjectPlan {
	if len(names) == 0 {
		return all
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[strings.ToLower(strings.TrimSpace(n))] = true
	}
	var out []protocol.ImportProjectPlan
	for _, p := range all {
		if want[strings.ToLower(p.Name)] || want[strings.ToLower(p.ID)] {
			out = append(out, p)
		}
	}
	return out
}

func printMigrateScanReport(res *protocol.ImportScanResult) {
	fmt.Printf("\033[1;36mDetected platform:\033[0m %s (%s) [%s]\n", res.DetectedSource, res.DetectedVersion, res.CompatibilityStatus)
	if res.CompatibilityNotes != "" {
		fmt.Printf("  %s\n", res.CompatibilityNotes)
	}
	if res.ProxyStatus.TraefikRunning {
		fmt.Printf("\033[1;33mLegacy proxy active:\033[0m %s (port 80: %v, port 443: %v)\n",
			res.ProxyStatus.ProxyName, res.ProxyStatus.Port80Bound, res.ProxyStatus.Port443Bound)
	} else {
		fmt.Println("\033[1;32mLegacy proxy:\033[0m none detected on ports 80/443")
	}

	fmt.Printf("\n\033[1;37mDiscovered projects (%d):\033[0m\n", len(res.Projects))
	if len(res.Projects) == 0 {
		fmt.Println("  (no projects discovered)")
		return
	}
	for _, p := range res.Projects {
		var doms []string
		for _, d := range p.Domains {
			doms = append(doms, d.Domain)
		}
		domainStr := "none"
		if len(doms) > 0 {
			domainStr = strings.Join(doms, ", ")
		}
		fmt.Printf("  - \033[1m%s\033[0m [%s] | containers: %d | env vars: %d | domains: %s\n",
			p.Name, p.SourceType, len(p.Containers), len(p.Env), domainStr)
		for _, w := range p.Warnings {
			fmt.Printf("      ! %s\n", w)
		}
	}
	fmt.Println("\nNext step: run `tug migrate --apply` (add `--disable-old-proxy` when ready to cut over ports 80/443).")
}

func printMigrateApplyReport(res *protocol.ImportApplyResult) {
	fmt.Printf("\033[1;32mImported projects (%d):\033[0m %s\n", len(res.ImportedProjects), strings.Join(res.ImportedProjects, ", "))
	if len(res.ConfiguredRoutes) > 0 {
		fmt.Printf("\033[1;32mConfigured TugRouter routes (%d):\033[0m %s\n", len(res.ConfiguredRoutes), strings.Join(res.ConfiguredRoutes, ", "))
	}
	if res.StoppedProxy {
		fmt.Println("\033[1;33mLegacy proxy stopped.\033[0m")
	}
	for _, e := range res.Errors {
		fmt.Printf("\033[1;31mWarning/Error:\033[0m %s\n", e)
	}
}
