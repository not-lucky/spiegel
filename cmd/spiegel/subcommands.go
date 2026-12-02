package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spiegel-sync/spiegel/internal/clientembed"
	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/funnel"
	"github.com/spiegel-sync/spiegel/internal/ignore"
	"github.com/spiegel-sync/spiegel/internal/patch"
	"github.com/spiegel-sync/spiegel/internal/sandbox"
	"github.com/spiegel-sync/spiegel/internal/server"
	"github.com/spiegel-sync/spiegel/internal/stage"
	"github.com/spiegel-sync/spiegel/internal/txlog"
)

func pickSession(homeDir, wantedID string) (server.SessionRecord, error) {
	sessions, err := server.ListSessions(homeDir)
	if err != nil {
		return server.SessionRecord{}, err
	}
	if len(sessions) == 0 {
		return server.SessionRecord{}, fmt.Errorf("no active spiegel sessions found")
	}
	if wantedID == "" {
		if len(sessions) == 1 {
			return sessions[0], nil
		}
		return server.SessionRecord{}, fmt.Errorf("multiple active sessions (%d); specify a session-id (see 'spiegel ps')", len(sessions))
	}
	for _, s := range sessions {
		if s.SessionID == wantedID || strings.HasPrefix(s.SessionID, wantedID) {
			return s, nil
		}
	}
	return server.SessionRecord{}, fmt.Errorf("session %q not found", wantedID)
}

func detectPreset(dir string) string {
	checks := []struct {
		file   string
		preset string
	}{
		{"go.mod", "go"},
		{"Cargo.toml", "rust"},
		{"pyproject.toml", "python"},
		{"requirements.txt", "python"},
		{"package.json", "node"},
		{"pom.xml", "java"},
		{"build.gradle", "java"},
	}
	for _, c := range checks {
		if _, err := os.Stat(filepath.Join(dir, c.file)); err == nil {
			return c.preset
		}
	}
	return ""
}

// spiegel init [--preset <lang>] [--from-gitignore] [--with-config]
func cmdInit(args []string) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	preset := fs.String("preset", "", "Language preset: go|rust|python|node|java|web|monorepo (auto-detected if omitted)")
	fromGitignore := fs.Bool("from-gitignore", false, "Include @include .gitignore")
	withConfig := fs.Bool("with-config", false, "Also scaffold a starter .spiegel.toml")
	if err := fs.Parse(args); err != nil {
		return 1
	}

	chosenPreset := strings.ToLower(*preset)
	autoDetected := false
	if chosenPreset == "" {
		if det := detectPreset("."); det != "" {
			chosenPreset = det
			autoDetected = true
		}
	}

	var lines []string
	lines = append(lines, "# spiegel ignore rules (gitignore syntax)")
	if *fromGitignore {
		lines = append(lines, "@include .gitignore")
	}
	presets := map[string][]string{
		"go":       {"bin/", "*.test", "coverage.out"},
		"rust":     {"target/", "**/*.rs.bk"},
		"python":   {"__pycache__/", "*.pyc", ".venv/", ".pytest_cache/", ".mypy_cache/"},
		"node":     {"node_modules/", "dist/", ".next/", "*.log"},
		"java":     {"target/", "build/", "*.class", "*.jar"},
		"web":      {"node_modules/", "dist/", ".vite/", ".cache/"},
		"monorepo": {"node_modules/", "dist/", "build/", "target/", ".turbo/"},
	}
	if p, ok := presets[chosenPreset]; ok {
		lines = append(lines, p...)
	}
	lines = append(lines, "*.log", "tmp/")

	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(".spiegelignore", []byte(content), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "spiegel init: %v\n", err)
		return 1
	}
	if autoDetected {
		fmt.Printf("Created .spiegelignore (auto-detected preset: %s)\n", chosenPreset)
	} else if chosenPreset != "" {
		fmt.Printf("Created .spiegelignore (preset: %s)\n", chosenPreset)
	} else {
		fmt.Println("Created .spiegelignore")
	}
	if *withConfig {
		starter := "# Project-local spiegel settings (read-only from remote clients)\nmode = \"direct\"\nrespect_gitignore = true\n# writable = [\"src/**\", \"tests/**\"]\n"
		if _, err := os.Stat(".spiegel.toml"); os.IsNotExist(err) {
			if err := os.WriteFile(".spiegel.toml", []byte(starter), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "spiegel init: %v\n", err)
				return 1
			}
			fmt.Println("Created .spiegel.toml")
		} else {
			fmt.Println("Skipped .spiegel.toml (already exists)")
		}
	}
	return 0
}

// spiegel config <show|path|edit>
func cmdConfig(args []string) int {
	sub := "show"
	if len(args) > 0 {
		sub = args[0]
	}
	home := config.DefaultHome()
	cfgPath := filepath.Join(home, "config.toml")

	switch sub {
	case "path":
		fmt.Println(cfgPath)
		return 0
	case "edit":
		_ = config.EnsureHomeLayout(home)
		editor := os.Getenv("EDITOR")
		if editor == "" {
			editor = "vi"
		}
		cmd := exec.Command(editor, cfgPath)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "spiegel config edit: %v\n", err)
			return 1
		}
		return 0
	case "show":
		cfg, _, err := resolveServeConfig(nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel config show: %v\n", err)
			return 1
		}
		keys := make([]string, 0, len(cfg.Sources))
		for k := range cfg.Sources {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		vals := map[string]any{
			"home": cfg.Home, "root": cfg.Root, "mode": cfg.Mode, "host": cfg.Host,
			"port": cfg.Port, "funnel_path": cfg.FunnelPath, "ttl": cfg.TTL.String(),
			"ttl_action": cfg.TTLAction, "idle_timeout": cfg.IdleTimeout.String(),
			"trash_retention": cfg.TrashRetention.String(), "max_file_size": cfg.MaxFileSize,
			"max_archive_size": cfg.MaxArchiveSize, "max_archive_files": cfg.MaxArchiveFiles,
			"max_delete_ratio": cfg.MaxDeleteRatio, "bandwidth_limit": cfg.BandwidthLimit,
			"respect_gitignore": cfg.RespectGitignore, "no_default_ignores": cfg.NoDefaultIgnores,
			"unsafe_allow_secrets": cfg.UnsafeAllowSecrets, "require_clean_git": cfg.RequireCleanGit,
			"git_checkpoint": cfg.GitCheckpoint, "hard_delete": cfg.HardDelete,
			"log_level": cfg.LogLevel, "writable": cfg.Writable, "ignore": cfg.Ignore,
		}
		for _, k := range keys {
			fmt.Printf("%-20s = %-30v  (%s)\n", k, vals[k], cfg.Sources[k])
		}
		return 0
	default:
		fmt.Fprintln(os.Stderr, "Usage: spiegel config <show|path|edit>")
		return 1
	}
}

// spiegel ps [--json] [-q]
func cmdPS(args []string) int {
	fs := flag.NewFlagSet("ps", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	quiet := fs.Bool("q", false, "Print only session IDs")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	sessions, err := server.ListSessions(config.DefaultHome())
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel ps: %v\n", err)
		return 1
	}
	if *asJSON {
		fmt.Println(mustJSON(sessions))
		return 0
	}
	if *quiet {
		for _, s := range sessions {
			fmt.Println(s.SessionID)
		}
		return 0
	}
	if len(sessions) == 0 {
		fmt.Println("No active spiegel sessions.")
		return 0
	}
	fmt.Printf("%-24s %-7s %-14s %-10s %-8s %-10s %s\n", "SESSION_ID", "PID", "PROJECT", "MODE", "STATUS", "TTL", "URL")
	for _, s := range sessions {
		status := "ACTIVE"
		if s.Paused {
			status = "PAUSED"
		}
		ttlStr := "unlimited"
		if s.ExpiresAt != "" {
			if exp, err := time.Parse(time.RFC3339, s.ExpiresAt); err == nil {
				rem := int64(time.Until(exp).Seconds())
				if rem < 0 {
					ttlStr = "expired"
				} else {
					ttlStr = fmtDuration(rem)
				}
			}
		}
		fmt.Printf("%-24s %-7d %-14s %-10s %-8s %-10s %s\n", s.SessionID, s.PID, s.Project, s.Mode, status, ttlStr, s.PublicURL)
	}
	return 0
}

// spiegel stats [session-id] [--json] [--watch]
func cmdStats(args []string) int {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	watch := fs.Bool("watch", false, "Refresh live stats every 1s")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	rec, err := pickSession(config.DefaultHome(), fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel stats: %v\n", err)
		return 1
	}
	printOnce := func(clearScreen bool) error {
		data, _, err := server.CallControlSocket(rec.SocketPath, http.MethodGet, "/stats", nil)
		if err != nil {
			return err
		}
		if clearScreen {
			fmt.Print("\x1b[2J\x1b[H")
		}
		if *asJSON {
			fmt.Println(string(data))
			return nil
		}
		var st server.StatsSnapshot
		_ = json.Unmarshal(data, &st)
		hitPct := 0.0
		if st.RequestsTotal > 0 {
			hitPct = float64(st.Cache304) * 100 / float64(st.RequestsTotal)
		}
		hashHitPct := 0.0
		if hcTot := st.HashCacheHits + st.HashCacheMisses; hcTot > 0 {
			hashHitPct = float64(st.HashCacheHits) * 100 / float64(hcTot)
		}
		status := "ACTIVE"
		if st.Paused {
			status = "PAUSED (503)"
		}
		ttlStr := "unlimited"
		if st.TTLRemaining > 0 {
			ttlStr = fmtDuration(st.TTLRemaining)
		}
		fmt.Printf("Session : %s (%s, mode=%s, status=%s, uptime=%s)\n", st.SessionID, st.ProjectName, st.Mode, status, fmtDuration(st.UptimeSeconds))
		fmt.Printf("URL     : %s\n", st.PublicURL)
		fmt.Printf("Traffic : %d reqs (writes: %d, 304: %d / %.1f%%, err: %d, avg: %dms, p95: %dms) | In: %s | Out: %s\n",
			st.RequestsTotal, st.WritesTotal, st.Cache304, hitPct, st.ErrorsTotal, st.AvgLatencyMs, st.P95LatencyMs, fmtBytes(st.BytesIn), fmtBytes(st.BytesOut))
		fmt.Printf("Cache   : %d entries (hit rate: %.1f%%) | Conflicts: %d | Staged: %d\n",
			st.HashCacheEntries, hashHitPct, st.Conflicts, st.StagedTasks)
		fmt.Printf("TTL     : %s | Active Clients (%d): %v\n", ttlStr, len(st.ActiveClients), st.ActiveClients)
		return nil
	}
	if err := printOnce(false); err != nil {
		fmt.Fprintf(os.Stderr, "spiegel stats: %v\n", err)
		return 1
	}
	if !*watch {
		return 0
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-sigCh:
			return 0
		case <-ticker.C:
			if err := printOnce(true); err != nil {
				fmt.Fprintf(os.Stderr, "spiegel stats: %v\n", err)
				return 1
			}
		}
	}
}

// spiegel top [session-id] [--json]
func cmdTop(args []string) int {
	fs := flag.NewFlagSet("top", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	rec, err := pickSession(config.DefaultHome(), fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel top: %v\n", err)
		return 1
	}
	data, _, err := server.CallControlSocket(rec.SocketPath, http.MethodGet, "/stats", nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel top: %v\n", err)
		return 1
	}
	var st server.StatsSnapshot
	_ = json.Unmarshal(data, &st)
	if *asJSON {
		fmt.Println(mustJSON(map[string]any{
			"session_id":    st.SessionID,
			"project_name":  st.ProjectName,
			"req_per_sec":   st.ReqPerSec,
			"p50_latency_ms": st.P50LatencyMs,
			"p95_latency_ms": st.P95LatencyMs,
			"client_stats":  st.ClientStats,
			"top_endpoints": st.TopEndpoints,
		}))
		return 0
	}
	fmt.Printf("Session: %s (%s)  %.1f req/s  p50=%dms  p95=%dms\n\n",
		st.SessionID, st.ProjectName, st.ReqPerSec, st.P50LatencyMs, st.P95LatencyMs)
	fmt.Println("Active Clients (15m):")
	if len(st.ClientStats) == 0 {
		fmt.Println("  (none)")
	} else {
		fmt.Printf("  %-18s  %6s  %9s  %9s  %s\n", "IP", "REQS", "IN", "OUT", "LAST_SEEN")
		for _, c := range st.ClientStats {
			fmt.Printf("  %-18s  %6d  %9s  %9s  %s\n", c.IP, c.Requests, fmtBytes(c.BytesIn), fmtBytes(c.BytesOut), c.LastSeen)
		}
	}
	fmt.Println("\nHot Endpoints:")
	if len(st.TopEndpoints) == 0 {
		fmt.Println("  (none)")
	} else {
		fmt.Printf("  %-6s  %-36s  %5s  %4s  %6s  %9s\n", "METHOD", "PATH", "HITS", "ERR", "AVG", "OUT")
		for _, ep := range st.TopEndpoints {
			fmt.Printf("  %-6s  %-36s  %5d  %4d  %4dms  %9s\n", ep.Method, ep.Path, ep.Count, ep.Errors, ep.AvgMs, fmtBytes(ep.BytesOut))
		}
	}
	return 0
}

// spiegel history [session-id] [--limit 20] [--json]
func cmdHistory(args []string) int {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	limit := fs.Int("limit", 20, "Max transactions")
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	txs, err := txlog.ReadHistory(config.DefaultHome(), fs.Arg(0), *limit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel history: %v\n", err)
		return 1
	}
	if *asJSON {
		fmt.Println(mustJSON(txs))
		return 0
	}
	if len(txs) == 0 {
		fmt.Println("No committed remote transactions.")
		return 0
	}
	for _, tx := range txs {
		var paths []string
		for _, op := range tx.Ops {
			paths = append(paths, op.Op+":"+op.Path)
		}
		cp := ""
		if tx.GitCheckpoint != "" {
			cp = " git_checkpoint=" + tx.GitCheckpoint[:min(10, len(tx.GitCheckpoint))]
		}
		fmt.Printf("%s  %s  %-12s %s%s\n", tx.TxID, tx.Timestamp, tx.Method, strings.Join(paths, ", "), cp)
	}
	return 0
}

// spiegel undo [tx-id | --last N] [--dry-run] [--force]
func cmdUndo(args []string) int {
	fs := flag.NewFlagSet("undo", flag.ContinueOnError)
	lastN := fs.Int("last", 1, "Undo last N transactions")
	dryRun := fs.Bool("dry-run", false, "Preview rollback without modifying disk")
	force := fs.Bool("force", false, "Override local-modification conflict check")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	home := config.DefaultHome()
	txs, err := txlog.ReadHistory(home, "", 100)
	if err != nil || len(txs) == 0 {
		fmt.Fprintln(os.Stderr, "spiegel undo: no transaction history found")
		return 1
	}

	var targets []txlog.Transaction
	if id := fs.Arg(0); id != "" {
		for _, tx := range txs {
			if tx.TxID == id {
				targets = append(targets, tx)
				break
			}
		}
		if len(targets) == 0 {
			fmt.Fprintf(os.Stderr, "spiegel undo: transaction %q not found\n", id)
			return 1
		}
	} else {
		n := min(*lastN, len(txs))
		targets = txs[:n]
	}

	for _, tx := range targets {
		trashDir := filepath.Join(home, "trash", config.ProjectSlug(tx.RootDir))
		res, err := txlog.Undo(tx, trashDir, *dryRun, *force)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel undo: %v\n", err)
			return 1
		}
		prefix := "Undid"
		if *dryRun {
			prefix = "Would undo"
		}
		fmt.Printf("%s %s:\n", prefix, res.TxID)
		for _, act := range res.Actions {
			fmt.Printf("  - %s\n", act)
		}
	}
	return 0
}

// spiegel prompt [session-id | @alias] [--format compact|full] [--copy]
func cmdPrompt(args []string) int {
	fs := flag.NewFlagSet("prompt", flag.ContinueOnError)
	format := fs.String("format", "full", "compact|full")
	copyFlag := fs.Bool("copy", false, "Copy to clipboard")
	withNix := fs.Bool("with-nix", false, "Auto-install Nix during VM bootstrap (SPIEGEL_ENSURE_NIX=1)")
	rawEnv := fs.Bool("raw-env", false, "Print only shell export statements (SPIEGEL_URL, SPIEGEL_TOKEN)")
	projectFlag := fs.String("project", "", "Generate prompt for a configured @alias without an active session")
	var posArg string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") && posArg == "" && (i == 0 || !strings.HasPrefix(args[i-1], "-")) {
			posArg = args[i]
			continue
		}
		flagArgs = append(flagArgs, args[i])
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 1
	}
	if posArg == "" {
		posArg = fs.Arg(0)
	}
	home := config.DefaultHome()
	target := *projectFlag
	if target == "" && strings.HasPrefix(posArg, "@") {
		target = posArg
	}

	var spec PromptSpec
	spec.Compact = (*format == "compact")
	spec.WithNix = *withNix

	if target != "" {
		alias := strings.TrimPrefix(target, "@")
		rv, err := config.LoadTOML(filepath.Join(home, "config.toml"))
		if err != nil || rv == nil {
			fmt.Fprintf(os.Stderr, "spiegel prompt: project @%s not found\n", alias)
			return 1
		}
		prof, ok := rv.Projects[alias]
		if !ok {
			fmt.Fprintf(os.Stderr, "spiegel prompt: project @%s not found\n", alias)
			return 1
		}
		spec.ProjectName = alias
		spec.Mode = prof.Mode
		spec.Writable = prof.Writable
		liveURL, liveTok := resolveLiveSessionPrompt(home, prof.FunnelPath)
		if liveURL != "" {
			spec.URL = liveURL
		} else {
			spec.URL = "https://<your-funnel-host>.ts.net" + prof.FunnelPath
		}
		spec.Token = liveTok
	} else {
		rec, err := pickSession(home, posArg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel prompt: %v\n", err)
			return 1
		}
		spec.ProjectName = rec.Project
		spec.URL = rec.PublicURL
		spec.Mode = rec.Mode
		if data, code, cerr := server.CallControlSocket(rec.SocketPath, http.MethodGet, "/prompt", nil); cerr == nil && code == http.StatusOK {
			var pr struct {
				URL      string   `json:"url"`
				Token    string   `json:"token"`
				Writable []string `json:"writable"`
			}
			if json.Unmarshal(data, &pr) == nil {
				if pr.URL != "" {
					spec.URL = pr.URL
				}
				spec.Token = pr.Token
				spec.Writable = pr.Writable
			}
		}
		if len(rec.Projects) > 0 {
			spec.MultiHub = make(map[string]string, len(rec.Projects))
			for _, a := range rec.Projects {
				spec.MultiHub[a] = strings.TrimRight(spec.URL, "/") + "/p/" + a
			}
		}
	}

	var out string
	if *rawEnv {
		out = fmt.Sprintf("export SPIEGEL_URL=%q\nexport SPIEGEL_TOKEN=%q\n", spec.URL, spec.Token)
	} else {
		out = BuildGeminiTaskPrompt(spec)
	}
	fmt.Print(out)
	if *copyFlag {
		if err := funnel.CopyToClipboard(out); err != nil {
			fmt.Fprintf(os.Stderr, "spiegel prompt: clipboard error: %v\n", err)
		}
	}
	return 0
}

// spiegel ui [session-id] [--open]
func cmdUI(args []string) int {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	openFlag := fs.Bool("open", false, "Open the local Web Inspector in your default browser")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	home := config.DefaultHome()
	rec, err := pickSession(home, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel ui: %v\n", err)
		return 1
	}
	srv := &http.Server{
		Addr:              "127.0.0.1:0",
		Handler:           server.NewLocalWebUIHandler(home, rec),
		ReadHeaderTimeout: 5 * time.Second,
	}
	ln, _, err := bindListener("127.0.0.1", 0, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel ui: %v\n", err)
		return 1
	}
	url := fmt.Sprintf("http://%s", ln.Addr().String())
	fmt.Printf("Local loopback-only inspector running at %s (Ctrl-C to exit)\n", url)
	if *openFlag {
		if err := funnel.OpenBrowser(url); err != nil {
			fmt.Fprintf(os.Stderr, "spiegel ui: could not open browser: %v\n", err)
		}
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	_ = srv.Serve(ln)
	return 0
}

func cmdPauseResume(args []string, pause bool) int {
	var wanted string
	if len(args) > 0 {
		wanted = args[0]
	}
	rec, err := pickSession(config.DefaultHome(), wanted)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel: %v\n", err)
		return 1
	}
	ep := "/resume"
	if pause {
		ep = "/pause"
	}
	data, code, err := server.CallControlSocket(rec.SocketPath, http.MethodPost, ep, nil)
	if err != nil || code >= 400 {
		fmt.Fprintf(os.Stderr, "spiegel: %v (%s)\n", err, string(data))
		return 1
	}
	fmt.Println(string(data))
	return 0
}

func cmdExtend(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: spiegel extend <duration> [session-id]")
		return 1
	}
	dur := args[0]
	var wanted string
	if len(args) > 1 {
		wanted = args[1]
	}
	rec, err := pickSession(config.DefaultHome(), wanted)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel extend: %v\n", err)
		return 1
	}
	payload, _ := json.Marshal(map[string]string{"duration": dur})
	data, code, err := server.CallControlSocket(rec.SocketPath, http.MethodPost, "/extend", payload)
	if err != nil || code >= 400 {
		fmt.Fprintf(os.Stderr, "spiegel extend: %v %s\n", err, string(data))
		return 1
	}
	fmt.Println(string(data))
	return 0
}

func cmdRotateToken(args []string) int {
	fs := flag.NewFlagSet("rotate-token", flag.ContinueOnError)
	grace := fs.String("grace", "0s", "Grace period accepting old token")
	copyFlag := fs.Bool("copy", false, "Copy new token to clipboard")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	rec, err := pickSession(config.DefaultHome(), fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel rotate-token: %v\n", err)
		return 1
	}
	payload, _ := json.Marshal(map[string]string{"grace": *grace})
	data, code, err := server.CallControlSocket(rec.SocketPath, http.MethodPost, "/rotate-token", payload)
	if err != nil || code >= 400 {
		fmt.Fprintf(os.Stderr, "spiegel rotate-token: %v %s\n", err, string(data))
		return 1
	}
	var resp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(data, &resp)
	fmt.Fprintf(os.Stderr, "export SPIEGEL_TOKEN=%q\n", resp.Token)
	if *copyFlag {
		_ = funnel.CopyToClipboard(fmt.Sprintf("export SPIEGEL_TOKEN=%q\n", resp.Token))
	}
	return 0
}

func cmdStop(args []string) int {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	all := fs.Bool("all", false, "Stop all active sessions")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	home := config.DefaultHome()
	if *all {
		sessions, _ := server.ListSessions(home)
		for _, s := range sessions {
			_, _, _ = server.CallControlSocket(s.SocketPath, http.MethodPost, "/stop", nil)
			fmt.Printf("Stopped %s\n", s.SessionID)
		}
		return 0
	}
	rec, err := pickSession(home, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel stop: %v\n", err)
		return 1
	}
	if _, _, err := server.CallControlSocket(rec.SocketPath, http.MethodPost, "/stop", nil); err != nil {
		fmt.Fprintf(os.Stderr, "spiegel stop: %v\n", err)
		return 1
	}
	fmt.Printf("Stopped %s\n", rec.SessionID)
	return 0
}

// spiegel stage <list|diff|apply|export|discard|gc> [task-id]
func cmdStage(args []string) int {
	if len(args) == 0 {
		args = []string{"list"}
	}
	sub := args[0]
	rest := args[1:]
	home := config.DefaultHome()
	rootDir, _ := filepath.Abs(".")
	rootDir, _ = filepath.EvalSymlinks(rootDir)
	store := stage.NewStore(home, rootDir, filepath.Base(rootDir), filepath.Join(home, "trash", config.ProjectSlug(rootDir)))

	switch sub {
	case "list":
		tasks, err := store.ListTasks()
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel stage list: %v\n", err)
			return 1
		}
		if len(tasks) == 0 {
			fmt.Println("No staged tasks.")
			return 0
		}
		for _, t := range tasks {
			fmt.Printf("%-24s  ops=%-3d  updated=%s\n", t.TaskID, len(t.Operations), t.UpdatedAt)
		}
		return 0
	case "diff":
		taskID := "default"
		if len(rest) > 0 {
			taskID = rest[0]
		}
		diffText, _, err := store.DiffTask(taskID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel stage diff: %v\n", err)
			return 1
		}
		fmt.Print(diffText)
		return 0
	case "export":
		fs := flag.NewFlagSet("stage export", flag.ContinueOnError)
		outFile := fs.String("o", "", "Output .patch file")
		var taskID string
		var fargs []string
		for _, a := range rest {
			if !strings.HasPrefix(a, "-") && taskID == "" {
				taskID = a
			} else {
				fargs = append(fargs, a)
			}
		}
		_ = fs.Parse(fargs)
		if taskID == "" {
			taskID = "default"
		}
		diffText, _, err := store.DiffTask(taskID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel stage export: %v\n", err)
			return 1
		}
		if *outFile != "" {
			if err := os.WriteFile(*outFile, []byte(diffText), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "spiegel stage export: %v\n", err)
				return 1
			}
			fmt.Printf("Exported patch to %s\n", *outFile)
		} else {
			fmt.Print(diffText)
		}
		return 0
	case "apply":
		fs := flag.NewFlagSet("stage apply", flag.ContinueOnError)
		force := fs.Bool("force", false, "Override base-hash conflict check")
		interactive := fs.Bool("interactive", false, "Prompt per file")
		var taskID string
		var fargs []string
		for _, a := range rest {
			if !strings.HasPrefix(a, "-") && taskID == "" {
				taskID = a
			} else {
				fargs = append(fargs, a)
			}
		}
		_ = fs.Parse(fargs)
		if taskID == "" {
			taskID = "default"
		}
		var selected map[string]bool
		if *interactive {
			_, meta, err := store.DiffTask(taskID)
			if err != nil {
				fmt.Fprintf(os.Stderr, "spiegel stage apply: %v\n", err)
				return 1
			}
			selected = make(map[string]bool)
			rd := bufio.NewReader(os.Stdin)
			for p, op := range meta.Operations {
				fmt.Printf("Apply %s %s? [y/N]: ", op.Op, p)
				ans, _ := rd.ReadString('\n')
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(ans)), "y") {
					selected[p] = true
				}
			}
		}
		applied, err := store.ApplyTask(taskID, selected, *force)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel stage apply: %v\n", err)
			return 1
		}
		fmt.Printf("Applied %d file(s): %s\n", len(applied), strings.Join(applied, ", "))
		return 0
	case "discard":
		taskID := "default"
		if len(rest) > 0 {
			taskID = rest[0]
		}
		if err := store.DiscardTask(taskID); err != nil {
			fmt.Fprintf(os.Stderr, "spiegel stage discard: %v\n", err)
			return 1
		}
		fmt.Printf("Discarded staged task %s\n", taskID)
		return 0
	case "gc":
		n, err := store.GC(7 * 24 * time.Hour)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel stage gc: %v\n", err)
			return 1
		}
		fmt.Printf("Removed %d expired staged task(s)\n", n)
		return 0
	default:
		fmt.Fprintln(os.Stderr, "Usage: spiegel stage <list|diff|apply|export|discard|gc> [task-id]")
		return 1
	}
}

func logLevelRank(lvl string) int {
	switch strings.ToUpper(lvl) {
	case "DEBUG":
		return 0
	case "INFO":
		return 1
	case "WARN", "WARNING":
		return 2
	case "ERROR":
		return 3
	default:
		return 1
	}
}

// spiegel logs [session-id] [-f] [--level <lvl>] [--errors-only] [--tail N] [--raw]
func cmdLogs(args []string) int {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	follow := fs.Bool("f", false, "Follow log output")
	raw := fs.Bool("raw", false, "Raw JSONL output")
	level := fs.String("level", "", "Minimum log level: debug|info|warn|error")
	tailN := fs.Int("tail", 0, "Show only the last N matching lines")
	errorsOnly := fs.Bool("errors-only", false, "Only show status >= 400 or error/warn logs")
	methodFilter := fs.String("method", "", "Filter HTTP logs by method (e.g. PUT, GET)")
	pathFilter := fs.String("path", "", "Filter HTTP logs by path substring")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	home := config.DefaultHome()
	sessID := fs.Arg(0)
	if sessID == "" {
		if rec, err := pickSession(home, ""); err == nil {
			sessID = rec.SessionID
		} else {
			matches, _ := filepath.Glob(filepath.Join(home, "logs", "s_*.jsonl"))
			if len(matches) == 0 {
				fmt.Fprintln(os.Stderr, "spiegel logs: no log files found")
				return 1
			}
			slices.Sort(matches)
			sessID = strings.TrimSuffix(filepath.Base(matches[len(matches)-1]), ".jsonl")
		}
	}
	logPath := filepath.Join(home, "logs", sessID+".jsonl")
	f, err := os.Open(logPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel logs: %v\n", err)
		return 1
	}
	defer f.Close()

	minRank := -1
	if *level != "" {
		minRank = logLevelRank(*level)
	}

	formatLine := func(line string) (string, bool) {
		if *raw {
			return line, true
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			return line, true
		}
		status, hasStatus := m["status"].(float64)
		lvl, _ := m["level"].(string)
		if minRank >= 0 && logLevelRank(lvl) < minRank {
			return "", false
		}
		if *errorsOnly && status < 400 && lvl != "ERROR" && lvl != "WARN" {
			return "", false
		}
		if *methodFilter != "" {
			meth, _ := m["method"].(string)
			if !strings.EqualFold(meth, *methodFilter) {
				return "", false
			}
		}
		if *pathFilter != "" {
			reqP, _ := m["path"].(string)
			if !strings.Contains(reqP, *pathFilter) {
				return "", false
			}
		}
		ts, _ := m["time"].(string)
		if len(ts) >= 19 {
			ts = ts[11:19]
		}
		msg, _ := m["msg"].(string)
		if hasStatus {
			method, _ := m["method"].(string)
			reqPath, _ := m["path"].(string)
			dur, _ := m["duration_ms"].(float64)
			bOut, _ := m["bytes_out"].(float64)
			bIn, _ := m["bytes_in"].(float64)
			sz := max(int64(bOut), int64(bIn))
			return fmt.Sprintf("%s %-5s %-6s %-36s %3.0f  %7s  %4.0fms", ts, lvl, method, reqPath, status, fmtBytes(sz), dur), true
		}
		return fmt.Sprintf("%s %-5s %s", ts, lvl, msg), true
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var initial []string
	for sc.Scan() {
		if out, ok := formatLine(sc.Text()); ok {
			if *tailN > 0 {
				initial = append(initial, out)
				if len(initial) > *tailN {
					initial = initial[len(initial)-*tailN:]
				}
			} else {
				fmt.Println(out)
			}
		}
	}
	for _, l := range initial {
		fmt.Println(l)
	}
	for *follow {
		time.Sleep(300 * time.Millisecond)
		for sc.Scan() {
			if out, ok := formatLine(sc.Text()); ok {
				fmt.Println(out)
			}
		}
	}
	return 0
}

// spiegel trash <list|diff|restore|gc>
func cmdTrash(args []string) int {
	if len(args) == 0 {
		args = []string{"list"}
	}
	sub := args[0]
	rest := args[1:]
	home := config.DefaultHome()
	rootDir, _ := filepath.Abs(".")
	rootDir, _ = filepath.EvalSymlinks(rootDir)
	trashDir := filepath.Join(home, "trash", config.ProjectSlug(rootDir))

	switch sub {
	case "list":
		entries, err := os.ReadDir(trashDir)
		if err != nil {
			fmt.Println("Trash is empty.")
			return 0
		}
		for _, tsDir := range entries {
			if !tsDir.IsDir() {
				continue
			}
			_ = filepath.WalkDir(filepath.Join(trashDir, tsDir.Name()), func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					rel, _ := filepath.Rel(filepath.Join(trashDir, tsDir.Name()), p)
					fmt.Printf("%s  %s\n", tsDir.Name(), filepath.ToSlash(rel))
				}
				return nil
			})
		}
		return 0
	case "diff":
		if len(rest) < 2 {
			fmt.Fprintln(os.Stderr, "Usage: spiegel trash diff <timestamp> <relpath>")
			return 1
		}
		snapAbs := filepath.Join(trashDir, rest[0], filepath.FromSlash(rest[1]))
		liveAbs := filepath.Join(rootDir, filepath.FromSlash(rest[1]))
		snapBytes, err := os.ReadFile(snapAbs)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel trash diff: %v\n", err)
			return 1
		}
		liveBytes, _ := os.ReadFile(liveAbs)
		fmt.Print(patch.GenerateUnifiedDiff("trash/"+rest[1], "live/"+rest[1], snapBytes, liveBytes))
		return 0
	case "restore":
		if len(rest) < 2 {
			fmt.Fprintln(os.Stderr, "Usage: spiegel trash restore <timestamp> <relpath>")
			return 1
		}
		snapAbs := filepath.Join(trashDir, rest[0], filepath.FromSlash(rest[1]))
		liveAbs := filepath.Join(rootDir, filepath.FromSlash(rest[1]))
		if err := sandbox.CopyToTrash(snapAbs, liveAbs); err != nil {
			fmt.Fprintf(os.Stderr, "spiegel trash restore: %v\n", err)
			return 1
		}
		fmt.Printf("Restored %s from %s\n", rest[1], rest[0])
		return 0
	case "gc":
		fs := flag.NewFlagSet("trash gc", flag.ContinueOnError)
		dryRun := fs.Bool("dry-run", false, "Preview prune")
		retStr := fs.String("retention", "7d", "Max age")
		_ = fs.Parse(rest)
		ret, _, err := config.ParseDuration(*retStr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel trash gc: %v\n", err)
			return 1
		}
		n, err := server.PruneTrash(trashDir, ret, *dryRun)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel trash gc: %v\n", err)
			return 1
		}
		fmt.Printf("Pruned %d trash snapshot(s) (dry_run=%v)\n", n, *dryRun)
		return 0
	default:
		fmt.Fprintln(os.Stderr, "Usage: spiegel trash <list|diff|restore|gc>")
		return 1
	}
}

// spiegel ignore-check [--json] <path...>
func cmdIgnoreCheck(args []string) int {
	fs := flag.NewFlagSet("ignore-check", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	cfg, _, err := resolveServeConfig(nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel ignore-check: %v\n", err)
		return 1
	}
	_ = cfg.Validate()
	m := ignore.New(ignore.Options{
		RootDir:            cfg.Root,
		TrashDir:           cfg.TrashDir,
		CLIIgnores:         cfg.Ignore,
		WritableGlobs:      cfg.Writable,
		RespectGitignore:   cfg.RespectGitignore,
		NoDefaultIgnores:   cfg.NoDefaultIgnores,
		UnsafeAllowSecrets: cfg.UnsafeAllowSecrets,
	})
	var results []ignore.CheckResult
	for _, p := range fs.Args() {
		res := m.Explain(p, strings.HasSuffix(p, "/"))
		if *asJSON {
			results = append(results, res)
			continue
		}
		state := "SYNCED"
		if res.Ignored {
			state = "IGNORED"
		} else if res.Protected {
			state = "PROTECTED"
		} else if !res.Writable {
			state = "READ_ONLY"
		}
		detail := ""
		if res.Rule != "" {
			detail = fmt.Sprintf(" (%s:%d '%s')", res.Source, res.Line, res.Rule)
		}
		fmt.Printf("%-10s %s%s\n", state, res.Path, detail)
	}
	if *asJSON {
		if results == nil {
			results = []ignore.CheckResult{}
		}
		fmt.Println(mustJSON(results))
	}
	return 0
}

// spiegel nix <status|install|print> [args...]
func cmdNix(args []string) int {
	sub := "status"
	var rest []string
	if len(args) > 0 {
		sub = args[0]
		rest = args[1:]
	}
	switch sub {
	case "print", "script":
		_, _ = os.Stdout.Write(clientembed.InstallNixSh)
		return 0
	case "status", "check":
		if nixPath, err := exec.LookPath("nix"); err == nil {
			out, verr := exec.Command(nixPath, "--version").CombinedOutput()
			ver := strings.TrimSpace(string(out))
			if verr != nil || ver == "" {
				ver = "unknown version"
			}
			kind := "native"
			if home, herr := os.UserHomeDir(); herr == nil {
				if _, serr := os.Stat(filepath.Join(home, ".local", "bin", "nix-portable")); serr == nil && strings.HasPrefix(nixPath, filepath.Join(home, ".local", "bin")) {
					kind = "nix-portable"
				}
			}
			fmt.Printf("nix: installed (%s, %s, %s)\n", ver, kind, nixPath)
			return 0
		}
		fmt.Println("nix: not installed (run 'spiegel nix install' to set up nix-portable)")
		return 1
	case "install", "ensure":
		tmp, err := os.CreateTemp("", "spiegel-install-nix-*.sh")
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel nix: %v\n", err)
			return 1
		}
		tmpPath := tmp.Name()
		defer os.Remove(tmpPath)
		if _, err := tmp.Write(clientembed.InstallNixSh); err != nil {
			_ = tmp.Close()
			fmt.Fprintf(os.Stderr, "spiegel nix: %v\n", err)
			return 1
		}
		_ = tmp.Close()
		_ = os.Chmod(tmpPath, 0o700)
		cmdArgs := append([]string{tmpPath}, rest...)
		cmd := exec.Command("bash", cmdArgs...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				return exitErr.ExitCode()
			}
			fmt.Fprintf(os.Stderr, "spiegel nix: %v\n", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintln(os.Stderr, "Usage: spiegel nix <status|install|print> [--force] [--quiet] [--with-example [DIR]]")
		return 1
	}
}

// spiegel doctor [--fix] [--json]
func cmdDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fix := fs.Bool("fix", false, "Repair permissions and stale session sockets")
	asJSON := fs.Bool("json", false, "Output structured JSON report")
	_ = fs.Parse(args)
	type checkItem struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Detail string `json:"detail"`
	}
	var report []checkItem
	emit := func(name, status, detail string) {
		report = append(report, checkItem{Name: name, Status: status, Detail: detail})
		if !*asJSON {
			fmt.Printf("[%-5s] %s\n", status, detail)
		}
	}

	home := config.DefaultHome()
	okAll := true

	// 1. Check ~/.spiegel permissions
	st, err := os.Stat(home)
	if err != nil {
		if *fix {
			_ = config.EnsureHomeLayout(home)
			emit("home", "FIXED", fmt.Sprintf("Created %s (0700)", home))
		} else {
			emit("home", "WARN", fmt.Sprintf("%s does not exist (run --fix)", home))
			okAll = false
		}
	} else if st.Mode().Perm() != 0o700 {
		if *fix {
			_ = os.Chmod(home, 0o700)
			emit("home", "FIXED", fmt.Sprintf("Chmod %s -> 0700", home))
		} else {
			emit("home", "WARN", fmt.Sprintf("%s has mode %04o, expected 0700 (run --fix)", home, st.Mode().Perm()))
			okAll = false
		}
	} else {
		emit("home", "OK", fmt.Sprintf("%s permissions (0700)", home))
	}

	// 2. Prune stale sockets/sessions
	if sessions, err := server.ListSessions(home); err == nil {
		emit("sessions", "OK", fmt.Sprintf("Active sessions: %d (stale entries pruned)", len(sessions)))
	}

	// 3. Check Tailscale
	if tsOK, msg := funnel.CheckTailscale(); tsOK {
		emit("tailscale", "OK", msg)
	} else {
		emit("tailscale", "INFO", msg)
	}

	// 4. Check loopback port 8787
	if ln, _, err := bindListener("127.0.0.1", 8787, true); err == nil {
		_ = ln.Close()
		emit("port", "OK", "Loopback 127.0.0.1:8787 available")
	} else {
		emit("port", "INFO", "Loopback 127.0.0.1:8787 currently in use (auto-port fallback 8788-8797 available)")
	}

	// 5. Check .spiegelignore syntax in CWD
	cwd, _ := os.Getwd()
	if errs := ignore.ValidateIgnoreSyntax(cwd); len(errs) > 0 {
		for _, e := range errs {
			emit("ignore", "WARN", fmt.Sprintf(".spiegelignore: %v", e))
		}
		okAll = false
	} else {
		emit("ignore", "OK", ".spiegelignore syntax")
	}

	// 6. Check global config.toml syntax
	cfgPath := filepath.Join(home, "config.toml")
	if _, err := config.LoadTOML(cfgPath); err != nil {
		emit("config", "WARN", fmt.Sprintf("%s: %v", cfgPath, err))
		okAll = false
	} else {
		emit("config", "OK", fmt.Sprintf("%s syntax", cfgPath))
	}

	// 7. Check git, python3, and nix availability
	if gitPath, err := exec.LookPath("git"); err == nil {
		emit("git", "OK", fmt.Sprintf("git available (%s)", gitPath))
	} else {
		emit("git", "INFO", "git not found in PATH (--require-clean-git / --git-checkpoint unavailable)")
	}
	if pyPath, err := exec.LookPath("python3"); err == nil {
		emit("python3", "OK", fmt.Sprintf("python3 available (%s)", pyPath))
	} else {
		emit("python3", "INFO", "python3 not found in PATH (needed on remote VM for spiegel client)")
	}
	if nixPath, err := exec.LookPath("nix"); err == nil {
		emit("nix", "OK", fmt.Sprintf("nix available (%s)", nixPath))
	} else {
		emit("nix", "INFO", "nix not found in PATH (run 'spiegel nix install' to configure nix-portable)")
	}

	if *asJSON {
		fmt.Println(mustJSON(map[string]any{"ok": okAll, "checks": report}))
	}
	if !okAll {
		return 1
	}
	return 0
}

// spiegel completion <bash|zsh|fish>
func cmdCompletion(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: spiegel completion <bash|zsh|fish>")
		return 1
	}
	cmds := "serve up add remove projects init config ps stats top open history undo prompt ui pause resume extend rotate-token stop review stage logs trash ignore-check nix doctor completion version"
	flags := "--funnel --tui --copy --qr --notify --mode --read-only --writable --port --ttl --idle-timeout --respect-gitignore --log-level --json --open --fix --watch --preset --from-gitignore --with-config --with-nix --raw-env --errors-only --tail --level --method --path -q"
	switch args[0] {
	case "bash":
		fmt.Printf(`_spiegel() {
  local cur="${COMP_WORDS[COMP_CWORD]}"
  if [[ "$cur" == -* ]]; then
    COMPREPLY=( $(compgen -W %q -- "$cur") )
  elif [[ "$COMP_CWORD" -eq 1 ]]; then
    COMPREPLY=( $(compgen -W %q -- "$cur") )
  fi
}
complete -F _spiegel spiegel
`, flags, cmds)
	case "zsh":
		fmt.Printf("#compdef spiegel\n_arguments '1:command:(%s)' '*:flags:(%s)'\n", cmds, flags)
	case "fish":
		for c := range strings.FieldsSeq(cmds) {
			fmt.Printf("complete -c spiegel -n '__fish_use_subcommand' -f -a %s\n", c)
		}
		for fl := range strings.FieldsSeq(flags) {
			if strings.HasPrefix(fl, "--") {
				fmt.Printf("complete -c spiegel -l %s\n", strings.TrimPrefix(fl, "--"))
			} else if strings.HasPrefix(fl, "-") {
				fmt.Printf("complete -c spiegel -s %s\n", strings.TrimPrefix(fl, "-"))
			}
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown shell %q\n", args[0])
		return 1
	}
	return 0
}

func fmtBytes(b int64) string {
	if b < 1024 {
		return fmt.Sprintf("%dB", b)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	val := float64(b) / 1024
	for _, u := range units {
		if val < 1024 || u == "TB" {
			if val < 10 {
				return fmt.Sprintf("%.1f%s", val, u)
			}
			return fmt.Sprintf("%.0f%s", val, u)
		}
		val /= 1024
	}
	return fmt.Sprintf("%dB", b)
}

func fmtDuration(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	if m > 0 {
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}
