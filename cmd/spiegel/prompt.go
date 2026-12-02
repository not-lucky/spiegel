package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/funnel"
	"github.com/spiegel-sync/spiegel/internal/server"
)

// PromptSpec holds the parameters used to render a copy-pasteable Gemini Task prompt.
type PromptSpec struct {
	ProjectName string
	URL         string
	Token       string // empty unless explicitly included on startup/flag
	Mode        string
	Writable    []string
	MultiHub    map[string]string // alias -> URL (for `spiegel up`)
	Compact     bool
	WithNix     bool
}

// resolveLiveSessionPrompt inspects any active local spiegel session (via its control socket)
// to fill in a real public URL and active bearer token instead of placeholders.
func resolveLiveSessionPrompt(home, funnelPath string) (pubURL, tok string) {
	sessions, err := server.ListSessions(home)
	if err == nil && len(sessions) > 0 {
		for _, rec := range sessions {
			data, code, cerr := server.CallControlSocket(rec.SocketPath, http.MethodGet, "/prompt", nil)
			if cerr == nil && code == http.StatusOK {
				var resp struct {
					URL   string `json:"url"`
					Token string `json:"token"`
				}
				if json.Unmarshal(data, &resp) == nil {
					if resp.Token != "" {
						tok = resp.Token
					}
					if resp.URL != "" {
						pubURL = attachFunnelPath(resp.URL, funnelPath)
					}
					if pubURL != "" && tok != "" {
						return pubURL, tok
					}
				}
			}
			if pubURL == "" && rec.PublicURL != "" {
				pubURL = attachFunnelPath(rec.PublicURL, funnelPath)
			}
		}
	}

	if pubURL == "" {
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		if inferred, ierr := funnel.InferPublicURL(probeCtx, funnelPath); ierr == nil && inferred != "" {
			pubURL = inferred
		}
		probeCancel()
	}

	if tok == "" {
		if envTok := strings.TrimSpace(os.Getenv("SPIEGEL_TOKEN")); envTok != "" {
			tok = envTok
		} else if rv, lerr := config.LoadTOML(filepath.Join(home, "config.toml")); lerr == nil && rv != nil {
			if rv.Token != nil && strings.TrimSpace(*rv.Token) != "" {
				tok = strings.TrimSpace(*rv.Token)
			} else if rv.TokenName != nil && strings.TrimSpace(*rv.TokenName) != "" {
				if b, rerr := os.ReadFile(filepath.Join(home, "tokens", strings.TrimSpace(*rv.TokenName)+".token")); rerr == nil {
					tok = strings.TrimSpace(string(b))
				}
			}
		}
	}
	return pubURL, tok
}

func attachFunnelPath(baseURL, funnelPath string) string {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" || funnelPath == "" || funnelPath == "/" {
		return baseURL
	}
	if u, err := url.Parse(baseURL); err == nil && u.Scheme != "" && u.Host != "" {
		return u.Scheme + "://" + u.Host + "/" + strings.TrimLeft(funnelPath, "/")
	}
	if strings.HasSuffix(baseURL, funnelPath) {
		return baseURL
	}
	return baseURL + "/" + strings.TrimLeft(funnelPath, "/")
}

// BuildGeminiTaskPrompt renders a concise, high-signal, copy-pasteable instruction block
// tailored for Gemini and remote coding agents working against a live spiegel daemon.
func BuildGeminiTaskPrompt(spec PromptSpec) string {
	u := spec.URL
	if u == "" {
		u = "https://<your-funnel-host>.ts.net"
	}
	mode := spec.Mode
	if mode == "" {
		mode = "direct"
	}
	tokVal := "<YOUR_SPIEGEL_TOKEN>"
	if spec.Token != "" {
		tokVal = spec.Token
	}

	var sb strings.Builder
	sb.WriteString("=== GEMINI TASK PROMPT (copy & paste) ===\n")

	// Session context
	if len(spec.MultiHub) > 0 {
		sb.WriteString("You have live access to multiple local projects via `spiegel`:\n")
		aliases := make([]string, 0, len(spec.MultiHub))
		for a := range spec.MultiHub {
			aliases = append(aliases, a)
		}
		slices.Sort(aliases)
		for _, a := range aliases {
			fmt.Fprintf(&sb, "  - %s: %s\n", a, spec.MultiHub[a])
		}
		sb.WriteString("Pass `--url <project-url>` or run `spiegel login --url <project-url>` to switch projects.\n\n")
	} else {
		fmt.Fprintf(&sb, "Live project access via `spiegel`: project=%q  mode=%s\n", spec.ProjectName, mode)
		if len(spec.Writable) > 0 {
			fmt.Fprintf(&sb, "Writable scope: %s (all other files are read-only).\n", strings.Join(spec.Writable, ", "))
		}
		switch mode {
		case "stage":
			sb.WriteString("Staging active: your pushes are isolated for local review (saved under SPIEGEL_TASK_ID).\n")
		case "read-only":
			sb.WriteString("Read-only mode: you can pull, search, and inspect files, but all remote writes are disabled.\n")
		}
		sb.WriteString("\n")
	}

	// 1. One-shot setup (persists session.json + links to PATH)
	sb.WriteString("1) Bootstrap (run once — saves URL, token & installs `spiegel` to PATH):\n")
	sb.WriteString("```bash\n")
	envPrefix := fmt.Sprintf("SPIEGEL_URL=%q SPIEGEL_TOKEN=%q", u, tokVal)
	if spec.WithNix {
		envPrefix = "SPIEGEL_ENSURE_NIX=1 " + envPrefix
	}
	if mode == "stage" {
		envPrefix += ` SPIEGEL_TASK_ID="gemini-task"`
	}
	fmt.Fprintf(&sb, "%s sh -c 'curl -fsS -H \"Authorization: Bearer $SPIEGEL_TOKEN\" \"$SPIEGEL_URL/bootstrap.sh\" | sh'\n", envPrefix)
	sb.WriteString("spiegel info && spiegel pull\n")
	sb.WriteString("```\n")
	sb.WriteString("Credentials are saved in `~/.spiegel/session.json` — run `spiegel ...` directly in subsequent commands without re-exporting env vars.\n\n")

	// 2. Fast exploration & editing loop
	sb.WriteString("2) Explore & Work:\n")
	sb.WriteString("   spiegel info                           # server health, mode, TTL, and local sync summary\n")
	sb.WriteString("   spiegel pull                           # incremental delta pull (304 when unchanged)\n")
	sb.WriteString("   spiegel status                         # 3-way status (VM vs server)\n")
	if !spec.Compact {
		sb.WriteString("   spiegel tree -T --depth 3              # fast directory tree (no full pull needed)\n")
		sb.WriteString("   spiegel ls [prefix]                    # quick single-level listing\n")
		sb.WriteString("   spiegel recent 15                      # most recently modified files with relative age\n")
		sb.WriteString("   spiegel search \"pattern\" -C 2          # server-side text/regex search with context\n")
		sb.WriteString("   spiegel cat path/to/file --lines 1-120 # read exact line range remotely (-n for line numbers)\n")
		sb.WriteString("   spiegel nix ensure                     # ensure Nix (nix-portable) is installed & ready on VM\n")
	}
	sb.WriteString("\n")

	// 3. Syncing changes back
	if mode != "read-only" {
		sb.WriteString("3) Verify & Sync Back:\n")
		sb.WriteString("   spiegel diff --stat                    # review local VM changes vs server before syncing\n")
		sb.WriteString("   spiegel sync                           # 3-way conflict-safe bidirectional sync\n")
		if !spec.Compact {
			sb.WriteString("   spiegel push-git --dry-run && spiegel push-git   # atomic patch from git diff\n")
			sb.WriteString("   spiegel mv old/path new/path           # atomic server-side rename (zero re-upload)\n")
		}
		sb.WriteString("\n")
	}

	// 4. Guardrails & error codes
	sb.WriteString("4) Rules & Exit Codes:\n")
	sb.WriteString("   - Exit 2 (conflict): both sides changed a file. Never blindly overwrite—run `spiegel diff` or `spiegel sync --on-conflict sidecar`.\n")
	sb.WriteString("   - Exit 3 (auth/TTL expired) or Exit 4 (daemon paused): stop and ask the user for a refreshed token or resume.\n")
	sb.WriteString("   - Secrets (.env, *.key, *.pem, .git/) and symlinks are blocked; .spiegelignore and .spiegel.toml are read-only.\n")
	sb.WriteString("   - Avoid pushing compiled binaries or build artifacts unless explicitly requested.\n")
	sb.WriteString("=========================================\n")
	return sb.String()
}

func looksLikePath(arg string) bool {
	if arg == "." || arg == ".." || strings.HasPrefix(arg, "~") || strings.ContainsAny(arg, `/\`) {
		return true
	}
	if st, err := os.Stat(config.ExpandHome(arg)); err == nil && st.IsDir() {
		return true
	}
	return false
}

// spiegel add [alias] [path] [--mode direct|stage|read-only] [--writable <glob>] [--funnel-path /p/<alias>] [--respect-gitignore] [--copy]
func cmdAdd(args []string) int {
	var pos []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flagArgs = append(flagArgs, args[i:]...)
			break
		}
		pos = append(pos, args[i])
	}

	var alias, targetPath string
	switch len(pos) {
	case 0:
		targetPath = "."
	case 1:
		if looksLikePath(pos[0]) {
			targetPath = pos[0]
		} else {
			alias = strings.TrimPrefix(pos[0], "@")
			targetPath = "."
		}
	default:
		alias = strings.TrimPrefix(pos[0], "@")
		targetPath = pos[1]
	}

	absRoot, err := filepath.Abs(config.ExpandHome(targetPath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel add: %v\n", err)
		return 1
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel add: %v\n", err)
		return 1
	}
	st, err := os.Stat(realRoot)
	if err != nil || !st.IsDir() {
		fmt.Fprintf(os.Stderr, "spiegel add: %q is not a readable directory\n", realRoot)
		return 1
	}
	if alias == "" {
		alias = filepath.Base(realRoot)
	}

	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	mode := fs.String("mode", "direct", "Write policy: direct|stage|read-only")
	var writable multiStringFlag
	fs.Var(&writable, "writable", "Restrict writes to matching glob (repeatable)")
	funnelPath := fs.String("funnel-path", "/p/"+alias, "URL path prefix for multi-project hub")
	publicURL := fs.String("public-url", "", "Public base URL for prompt generation")
	respectGitignore := fs.Bool("respect-gitignore", true, "Include .gitignore rules")
	withNixFlag := fs.Bool("with-nix", false, "Auto-install Nix during VM bootstrap (SPIEGEL_ENSURE_NIX=1)")
	copyFlag := fs.Bool("copy", false, "Copy generated Gemini Task prompt to clipboard")
	if err := fs.Parse(flagArgs); err != nil {
		return 1
	}

	switch config.Mode(*mode) {
	case config.ModeDirect, config.ModeStage, config.ModeReadOnly:
	default:
		fmt.Fprintf(os.Stderr, "spiegel add: invalid --mode %q\n", *mode)
		return 1
	}

	home := config.DefaultHome()
	if err := config.EnsureHomeLayout(home); err != nil {
		fmt.Fprintf(os.Stderr, "spiegel add: %v\n", err)
		return 1
	}

	prof := config.ProjectProfile{
		Name:             alias,
		Root:             realRoot,
		FunnelPath:       *funnelPath,
		Mode:             *mode,
		Writable:         writable,
		RespectGitignore: respectGitignore,
	}
	if err := config.SaveProjectProfile(home, prof); err != nil {
		fmt.Fprintf(os.Stderr, "spiegel add: %v\n", err)
		return 1
	}

	fmt.Printf("Added project @%s -> %s (mode=%s, funnel_path=%s)\n", alias, realRoot, *mode, *funnelPath)
	fmt.Printf("Start it anytime with: spiegel @%s --funnel   (or multi-project: spiegel up)\n", alias)
	if sessions, serr := server.ListSessions(home); serr == nil && len(sessions) > 0 {
		hasHub := false
		for _, s := range sessions {
			if len(s.Projects) > 0 {
				hasHub = true
				break
			}
		}
		if !hasHub {
			fmt.Printf("Note: a single-project session is currently running; restart with 'spiegel up' to serve %s and switch projects with [ / ].\n", *funnelPath)
		}
	}
	fmt.Println()

	// Resolve real live URL & token from running daemon, Tailscale Funnel, or config/env.
	liveURL, liveTok := resolveLiveSessionPrompt(home, *funnelPath)
	promptURL := strings.TrimRight(*publicURL, "/")
	if promptURL != "" {
		promptURL = attachFunnelPath(promptURL, *funnelPath)
	} else if liveURL != "" {
		promptURL = liveURL
	} else {
		promptURL = "https://<your-funnel-host>.ts.net" + *funnelPath
	}

	promptText := BuildGeminiTaskPrompt(PromptSpec{
		ProjectName: alias,
		URL:         promptURL,
		Token:       liveTok,
		Mode:        *mode,
		Writable:    writable,
		WithNix:     *withNixFlag,
	})
	fmt.Print(promptText)
	if *copyFlag {
		if err := funnel.CopyToClipboard(promptText); err != nil {
			fmt.Fprintf(os.Stderr, "spiegel add: clipboard error: %v\n", err)
		} else {
			fmt.Fprintln(os.Stderr, "Copied Gemini Task prompt to clipboard.")
		}
	}
	return 0
}

// spiegel remove <alias>
func cmdRemove(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: spiegel remove <alias>")
		return 1
	}
	alias := strings.TrimPrefix(args[0], "@")
	if err := config.RemoveProjectProfile(config.DefaultHome(), alias); err != nil {
		fmt.Fprintf(os.Stderr, "spiegel remove: %v\n", err)
		return 1
	}
	fmt.Printf("Removed project @%s from %s/config.toml\n", alias, config.DefaultHome())
	return 0
}

// spiegel projects [--json]
func cmdProjects(args []string) int {
	fs := flag.NewFlagSet("projects", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	home := config.DefaultHome()
	rv, err := config.LoadTOML(filepath.Join(home, "config.toml"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel projects: %v\n", err)
		return 1
	}
	if *asJSON {
		if rv == nil || len(rv.Projects) == 0 {
			fmt.Println("{}")
			return 0
		}
		fmt.Println(mustJSON(rv.Projects))
		return 0
	}
	if rv == nil || len(rv.Projects) == 0 {
		fmt.Println("No configured projects. Add one with: spiegel add [alias] [path]")
		return 0
	}
	names := make([]string, 0, len(rv.Projects))
	for k := range rv.Projects {
		names = append(names, k)
	}
	slices.Sort(names)
	fmt.Printf("%-16s %-10s %-18s %s\n", "ALIAS", "MODE", "FUNNEL_PATH", "ROOT")
	for _, n := range names {
		p := rv.Projects[n]
		m := p.Mode
		if m == "" {
			m = "direct"
		}
		fmt.Printf("@%-15s %-10s %-18s %s\n", n, m, p.FunnelPath, p.Root)
	}
	return 0
}
