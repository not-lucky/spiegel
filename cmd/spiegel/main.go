package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/funnel"
	"github.com/spiegel-sync/spiegel/internal/server"
	"github.com/spiegel-sync/spiegel/internal/tui"
)

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, ",") }
func (m *multiStringFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		return cmdServe(nil)
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "serve":
		return cmdServe(rest)
	case "up":
		return cmdUp(rest)
	case "add":
		return cmdAdd(rest)
	case "remove", "rm":
		return cmdRemove(rest)
	case "projects":
		return cmdProjects(rest)
	case "init":
		return cmdInit(rest)
	case "config":
		return cmdConfig(rest)
	case "ps":
		return cmdPS(rest)
	case "stats":
		return cmdStats(rest)
	case "top":
		return cmdTop(rest)
	case "open":
		return cmdUI(append([]string{"--open"}, rest...))
	case "history":
		return cmdHistory(rest)
	case "undo":
		return cmdUndo(rest)
	case "prompt":
		return cmdPrompt(rest)
	case "ui":
		return cmdUI(rest)
	case "pause":
		return cmdPauseResume(rest, true)
	case "resume":
		return cmdPauseResume(rest, false)
	case "extend":
		return cmdExtend(rest)
	case "rotate-token":
		return cmdRotateToken(rest)
	case "stop":
		return cmdStop(rest)
	case "review":
		return cmdStage(append([]string{"diff"}, rest...))
	case "stage":
		return cmdStage(rest)
	case "logs":
		return cmdLogs(rest)
	case "trash":
		return cmdTrash(rest)
	case "ignore-check":
		return cmdIgnoreCheck(rest)
	case "nix":
		return cmdNix(rest)
	case "doctor":
		return cmdDoctor(rest)
	case "completion":
		return cmdCompletion(rest)
	case "version", "--version", "-v":
		fmt.Printf("spiegel %s (protocol %s)\n", config.Version, config.ProtocolVersion)
		return 0
	case "help", "--help", "-h":
		printUsage()
		return 0
	default:
		// Default to `serve` when first arg is a path, @alias, or flag.
		return cmdServe(args)
	}
}

func printUsage() {
	fmt.Print(`spiegel — stateless, SHA-256 content-addressed HTTP file-sync daemon

Usage:
  spiegel [serve] [path|@alias] [flags]
  spiegel up [@alias...] [flags]
  spiegel <subcommand> [args]

Subcommands:
  serve          Start single-project sync daemon (default)
  up             Start multi-project hub behind one port (/p/<alias>)
  add            Register a project @alias and print a Gemini Task prompt
  remove         Remove a registered project @alias
  projects       List registered @alias projects
  init           Scaffold .spiegelignore and .spiegel.toml
  config         show | path | edit effective configuration
  ps             List active spiegel sessions
  stats          Display live telemetry for an active session
  top            Show active clients and hot endpoints for an active session
  open           Launch and open the local Web Inspector in your browser
  history        List recent committed remote transactions
  undo           Roll back a committed remote transaction safely
  prompt         Print/copy AI agent bootstrap prompt
  ui             Launch loopback-only local Web Inspector
  pause / resume Temporarily pause/resume remote access (503)
  extend         Extend an active session's TTL (+1h, 30m)
  rotate-token   Rotate bearer token live (optional --grace)
  stop           Gracefully stop an active session (or --all)
  review / stage list | diff | apply | export | discard | gc
  logs           View or tail structured session logs
  trash          list | diff | restore | gc soft-deleted snapshots
  ignore-check   Explain ignore & --writable rules for paths
  nix            status | install | print embedded Nix VM installer
  doctor         Run pre-flight diagnostics (--fix repairs perms/sockets, --json)
  completion     Print shell completion (bash | zsh | fish)
  version        Print version and protocol info
`)
}

// resolveServeConfig parses CLI flags, env vars, ~/.spiegel/config.toml, @alias profile, and .spiegel.toml.
func resolveServeConfig(args []string) (*config.Config, string, error) {
	// Extract optional leading positional [path|@alias] before flags.
	var positional string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if i == 0 && !strings.HasPrefix(args[i], "-") {
			positional = args[i]
			continue
		}
		flagArgs = append(flagArgs, args[i])
	}

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	var (
		homeFlag           string
		rootFlag           string
		modeFlag           string
		readOnlyFlag       bool
		writableFlags      multiStringFlag
		requireCleanGit    bool
		gitCheckpoint      bool
		hostFlag           string
		allowNonLoopback   bool
		portFlag           int
		funnelFlag         bool
		funnelPathFlag     string
		publicURLFlag      string
		tokenFlag          string
		tokenFileFlag      string
		tokenNameFlag      string
		ttlFlag            string
		ttlActionFlag      string
		idleTimeoutFlag    string
		ignoreFlags        multiStringFlag
		respectGitignore   bool
		noDefaultIgnores   bool
		unsafeAllowSecrets bool
		trashDirFlag       string
		trashRetentionFlag string
		hardDeleteFlag     bool
		maxFileSizeFlag    string
		maxArchiveSizeFlag string
		maxArchiveFiles    int
		maxDeleteRatio     float64
		bandwidthLimitFlag string
		tuiFlag            bool
		copyFlag           bool
		qrFlag             bool
		notifyFlag         bool
		logLevelFlag       string
	)

	fs.StringVar(&homeFlag, "home", "", "Root directory for spiegel state/config")
	fs.StringVar(&rootFlag, "root", "", "Target project directory")
	fs.StringVar(&modeFlag, "mode", "", "Write policy: direct|stage|read-only")
	fs.BoolVar(&readOnlyFlag, "read-only", false, "Shorthand for --mode read-only")
	fs.Var(&writableFlags, "writable", "Restrict writes to matching glob (repeatable)")
	fs.BoolVar(&requireCleanGit, "require-clean-git", false, "Refuse direct mode if git tree is dirty")
	fs.BoolVar(&gitCheckpoint, "git-checkpoint", false, "Create git stash create ref before archive/patch")
	fs.StringVar(&hostFlag, "host", "", "Bind IP address")
	fs.BoolVar(&allowNonLoopback, "allow-non-loopback", false, "Allow non-loopback bind address")
	fs.IntVar(&portFlag, "port", -1, "Local TCP port")
	fs.BoolVar(&funnelFlag, "funnel", false, "Auto-manage tailscale funnel")
	fs.StringVar(&funnelPathFlag, "funnel-path", "", "URL path prefix for Funnel")
	fs.StringVar(&publicURLFlag, "public-url", "", "External HTTPS URL")
	fs.StringVar(&tokenFlag, "token", "", "Bearer token (>=32 chars)")
	fs.StringVar(&tokenFileFlag, "token-file", "", "Read bearer token from file")
	fs.StringVar(&tokenNameFlag, "token-name", "", "Load/create named token in ~/.spiegel/tokens/")
	fs.StringVar(&ttlFlag, "ttl", "", "Session TTL duration or 0/none")
	fs.StringVar(&ttlActionFlag, "ttl-action", "", "Expiry action: shutdown|reject")
	fs.StringVar(&idleTimeoutFlag, "idle-timeout", "", "Sliding inactivity timeout")
	fs.Var(&ignoreFlags, "ignore", "Additional gitignore pattern (repeatable)")
	fs.BoolVar(&respectGitignore, "respect-gitignore", true, "Include <ROOT_DIR>/.gitignore")
	fs.BoolVar(&noDefaultIgnores, "no-default-ignores", false, "Disable non-security default ignores")
	fs.BoolVar(&unsafeAllowSecrets, "unsafe-allow-secrets", false, "Disable built-in VCS & secret ignores")
	fs.StringVar(&trashDirFlag, "trash-dir", "", "Soft-delete trash directory")
	fs.StringVar(&trashRetentionFlag, "trash-retention", "", "Auto-prune trash older than duration")
	fs.BoolVar(&hardDeleteFlag, "hard-delete", false, "Permanently unlink deleted files")
	fs.StringVar(&maxFileSizeFlag, "max-file-size", "", "Max single file size (e.g., 50MB)")
	fs.StringVar(&maxArchiveSizeFlag, "max-archive-size", "", "Max archive size (e.g., 250MB)")
	fs.IntVar(&maxArchiveFiles, "max-archive-files", -1, "Max files per archive")
	fs.Float64Var(&maxDeleteRatio, "max-delete-ratio", -1, "Bulk replace max delete ratio (0.0-1.0)")
	fs.StringVar(&bandwidthLimitFlag, "bandwidth-limit", "", "Aggregate transfer rate cap (e.g., 10MB/s)")
	fs.BoolVar(&tuiFlag, "tui", false, "Interactive terminal dashboard")
	fs.BoolVar(&copyFlag, "copy", false, "Copy bootstrap snippet to clipboard")
	fs.BoolVar(&qrFlag, "qr", false, "Render ANSI QR code in startup banner")
	fs.BoolVar(&notifyFlag, "notify", false, "Send OS desktop notifications")
	fs.StringVar(&logLevelFlag, "log-level", "", "Log level: debug|info|warn|error")

	if err := fs.Parse(flagArgs); err != nil {
		return nil, "", err
	}
	if positional == "" && fs.NArg() > 0 {
		positional = fs.Arg(0)
	}

	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	cliRV := &config.RawValues{}
	if setFlags["home"] {
		cliRV.Home = &homeFlag
	}
	if setFlags["root"] {
		cliRV.Root = &rootFlag
	} else if positional != "" && !strings.HasPrefix(positional, "@") {
		cliRV.Root = &positional
	}
	if setFlags["mode"] {
		cliRV.Mode = &modeFlag
	}
	if setFlags["read-only"] {
		cliRV.ReadOnly = &readOnlyFlag
	}
	if setFlags["writable"] {
		cliRV.Writable = writableFlags
		cliRV.WritableSet = true
	}
	if setFlags["require-clean-git"] {
		cliRV.RequireCleanGit = &requireCleanGit
	}
	if setFlags["git-checkpoint"] {
		cliRV.GitCheckpoint = &gitCheckpoint
	}
	if setFlags["host"] {
		cliRV.Host = &hostFlag
	}
	if setFlags["allow-non-loopback"] {
		cliRV.AllowNonLoopback = &allowNonLoopback
	}
	if setFlags["port"] {
		cliRV.Port = &portFlag
	}
	if setFlags["funnel"] {
		cliRV.Funnel = &funnelFlag
	}
	if setFlags["funnel-path"] {
		cliRV.FunnelPath = &funnelPathFlag
	}
	if setFlags["public-url"] {
		cliRV.PublicURL = &publicURLFlag
	}
	if setFlags["token"] {
		cliRV.Token = &tokenFlag
	}
	if setFlags["token-file"] {
		cliRV.TokenFile = &tokenFileFlag
	}
	if setFlags["token-name"] {
		cliRV.TokenName = &tokenNameFlag
	}
	if setFlags["ttl"] {
		cliRV.TTL = &ttlFlag
	}
	if setFlags["ttl-action"] {
		cliRV.TTLAction = &ttlActionFlag
	}
	if setFlags["idle-timeout"] {
		cliRV.IdleTimeout = &idleTimeoutFlag
	}
	if setFlags["ignore"] {
		cliRV.Ignore = ignoreFlags
		cliRV.IgnoreSet = true
	}
	if setFlags["respect-gitignore"] {
		cliRV.RespectGitignore = &respectGitignore
	}
	if setFlags["no-default-ignores"] {
		cliRV.NoDefaultIgnores = &noDefaultIgnores
	}
	if setFlags["unsafe-allow-secrets"] {
		cliRV.UnsafeAllowSecrets = &unsafeAllowSecrets
	}
	if setFlags["trash-dir"] {
		cliRV.TrashDir = &trashDirFlag
	}
	if setFlags["trash-retention"] {
		cliRV.TrashRetention = &trashRetentionFlag
	}
	if setFlags["hard-delete"] {
		cliRV.HardDelete = &hardDeleteFlag
	}
	if setFlags["max-file-size"] {
		cliRV.MaxFileSize = &maxFileSizeFlag
	}
	if setFlags["max-archive-size"] {
		cliRV.MaxArchiveSize = &maxArchiveSizeFlag
	}
	if setFlags["max-archive-files"] {
		cliRV.MaxArchiveFiles = &maxArchiveFiles
	}
	if setFlags["max-delete-ratio"] {
		cliRV.MaxDeleteRatio = &maxDeleteRatio
	}
	if setFlags["bandwidth-limit"] {
		cliRV.BandwidthLimit = &bandwidthLimitFlag
	}
	if setFlags["tui"] {
		cliRV.TUI = &tuiFlag
	}
	if setFlags["copy"] {
		cliRV.Copy = &copyFlag
	}
	if setFlags["qr"] {
		cliRV.QR = &qrFlag
	}
	if setFlags["notify"] {
		cliRV.Notify = &notifyFlag
	}
	if setFlags["log-level"] {
		cliRV.LogLevel = &logLevelFlag
	}

	// Build precedence stack: 6 Defaults -> 5 Global Config -> 4 @alias Profile -> 3 .spiegel.toml -> 2 Env -> 1 CLI
	cfg := config.DefaultConfig()
	if cliRV.Home != nil {
		cfg.Home = config.ExpandHome(*cliRV.Home)
	}
	globalRV, err := config.LoadTOML(filepath.Join(cfg.Home, "config.toml"))
	if err != nil {
		return nil, "", fmt.Errorf("parse %s/config.toml: %w", cfg.Home, err)
	}
	if err := cfg.ApplyLayer(globalRV, "global-config", false); err != nil {
		return nil, "", err
	}

	var alias string
	if strings.HasPrefix(positional, "@") {
		alias = strings.TrimPrefix(positional, "@")
		prof, ok := cfg.Projects[alias]
		if !ok {
			return nil, "", fmt.Errorf("unknown project alias @%s in %s/config.toml", alias, cfg.Home)
		}
		if err := cfg.ApplyProfile(prof); err != nil {
			return nil, "", err
		}
		cfg.ProjectName = alias
	}

	// Determine tentative root to load <ROOT_DIR>/.spiegel.toml
	tentativeRoot := cfg.Root
	envRV, err := config.LoadEnv()
	if err != nil {
		return nil, "", err
	}
	if envRV.Root != nil {
		tentativeRoot = config.ExpandHome(*envRV.Root)
	}
	if cliRV.Root != nil {
		tentativeRoot = config.ExpandHome(*cliRV.Root)
	}
	localRV, err := config.LoadTOML(filepath.Join(tentativeRoot, ".spiegel.toml"))
	if err != nil {
		return nil, "", fmt.Errorf("parse .spiegel.toml: %w", err)
	}
	if err := cfg.ApplyLayer(localRV, "project-config", true); err != nil {
		return nil, "", err
	}
	if err := cfg.ApplyLayer(envRV, "env", false); err != nil {
		return nil, "", err
	}
	if err := cfg.ApplyLayer(cliRV, "cli", false); err != nil {
		return nil, "", err
	}

	return cfg, alias, nil
}

func cmdServe(args []string) int {
	cfg, _, err := resolveServeConfig(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel: %v\n", err)
		return 1
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "spiegel: %v\n", err)
		return 1
	}
	if err := cfg.ResolveToken(); err != nil {
		fmt.Fprintf(os.Stderr, "spiegel: %v\n", err)
		return 1
	}
	srv, err := server.New(cfg, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel: %v\n", err)
		return 1
	}
	return runDaemon(cfg, srv)
}

func cmdUp(args []string) int {
	var aliases []string
	var flagArgs []string
	for _, a := range args {
		if strings.HasPrefix(a, "@") {
			aliases = append(aliases, strings.TrimPrefix(a, "@"))
		} else {
			flagArgs = append(flagArgs, a)
		}
	}

	cfg, _, err := resolveServeConfig(flagArgs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel up: %v\n", err)
		return 1
	}
	if len(aliases) == 0 {
		for name := range cfg.Projects {
			aliases = append(aliases, name)
		}
		slices.Sort(aliases)
	}
	if len(aliases) == 0 {
		fmt.Fprintln(os.Stderr, "spiegel up: no [projects.<name>] configured in ~/.spiegel/config.toml")
		return 1
	}
	if err := cfg.ResolveToken(); err != nil {
		fmt.Fprintf(os.Stderr, "spiegel up: %v\n", err)
		return 1
	}

	projs := make(map[string]*server.Project, len(aliases))
	for _, alias := range aliases {
		prof, ok := cfg.Projects[alias]
		if !ok {
			fmt.Fprintf(os.Stderr, "spiegel up: unknown project @%s\n", alias)
			return 1
		}
		pcfg := *cfg
		pcfg.Sources = make(map[string]string)
		if err := pcfg.ApplyProfile(prof); err != nil {
			fmt.Fprintf(os.Stderr, "spiegel up (@%s): %v\n", alias, err)
			return 1
		}
		pcfg.ProjectName = alias
		if err := pcfg.Validate(); err != nil {
			fmt.Fprintf(os.Stderr, "spiegel up (@%s): %v\n", alias, err)
			return 1
		}
		p, err := server.NewProject(&pcfg, "hub", alias)
		if err != nil {
			fmt.Fprintf(os.Stderr, "spiegel up (@%s): %v\n", alias, err)
			return 1
		}
		projs[alias] = p
	}

	srv, err := server.New(cfg, projs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel up: %v\n", err)
		return 1
	}
	return runDaemon(cfg, srv)
}

func runDaemon(cfg *config.Config, srv *server.Server) int {
	// Bind TCP listener with auto-port fallback (8787..8797) if default port is occupied.
	ln, actualPort, err := bindListener(cfg.Host, cfg.Port, cfg.PortExplicit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "spiegel: failed to bind %s:%d: %v\n", cfg.Host, cfg.Port, err)
		return 1
	}
	boundAddr := net.JoinHostPort(cfg.Host, strconv.Itoa(actualPort))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Optional Tailscale Funnel
	funnelStarted := false
	if cfg.Funnel {
		pubURL, ferr := funnel.Start(ctx, actualPort, cfg.FunnelPath)
		if ferr != nil {
			fmt.Fprintf(os.Stderr, "spiegel: %v\n", ferr)
			_ = ln.Close()
			return 1
		}
		funnelStarted = true
		if cfg.PublicURL == "" && pubURL != "" {
			srv.SetPublicURL(pubURL)
		}
	}

	httpSrv := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	shutdownOnce := func() {
		cancel()
		shutCtx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()
		_ = httpSrv.Shutdown(shutCtx)
	}
	srv.OnExpire = shutdownOnce

	if err := srv.StartControlSocket(boundAddr, actualPort, shutdownOnce); err != nil {
		fmt.Fprintf(os.Stderr, "spiegel: %v\n", err)
		_ = ln.Close()
		return 1
	}
	srv.StartBackground(ctx)

	if cfg.AllowNonLoopback {
		srv.Logger.Warn("non_loopback_bind", "event", "security_warning", "host", cfg.Host)
	}
	if cfg.UnsafeAllowSecrets {
		srv.Logger.Warn("unsafe_allow_secrets_enabled", "event", "security_warning")
	}

	pubURL := srv.PublicURL(nil)
	if pubURL == "" {
		pubURL = "http://" + boundAddr
	}
	multiMap := map[string]string{}
	if srv.MultiHub {
		for alias := range srv.Projects {
			multiMap[alias] = strings.TrimRight(pubURL, "/") + "/p/" + alias
		}
	}
	copiedPrompt := false
	if cfg.Copy {
		promptText := BuildGeminiTaskPrompt(PromptSpec{
			ProjectName: srv.Primary.Name,
			URL:         pubURL,
			Token:       cfg.Token,
			Mode:        string(srv.Primary.Mode),
			Writable:    cfg.Writable,
			MultiHub:    multiMap,
		})
		if err := funnel.CopyToClipboard(promptText); err != nil {
			fmt.Fprintf(os.Stderr, "spiegel: clipboard copy failed: %v\n", err)
		} else {
			copiedPrompt = true
		}
	}
	if cfg.Notify {
		funnel.Notify("spiegel started", fmt.Sprintf("%s (%s) on %s", srv.Primary.Name, srv.Primary.Mode, pubURL))
	}

	var tuiDone chan struct{}
	if !cfg.TUI {
		printStartupBanner(cfg, srv, boundAddr, pubURL, copiedPrompt)
	} else {
		tuiDone = make(chan struct{})
		promptFn := func(projectName, pURL, tok, mode string, writable []string) string {
			return BuildGeminiTaskPrompt(PromptSpec{
				ProjectName: projectName,
				URL:         pURL,
				Token:       tok,
				Mode:        mode,
				Writable:    writable,
			})
		}
		go func() {
			defer close(tuiDone)
			tui.Run(ctx, srv, shutdownOnce, promptFn)
		}()
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case <-sigCh:
			shutdownOnce()
		case <-ctx.Done():
		}
	}()

	err = httpSrv.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "spiegel: server error: %v\n", err)
	}
	cancel()
	if tuiDone != nil {
		<-tuiDone
	}

	if funnelStarted {
		funnel.Stop(actualPort, cfg.FunnelPath)
	}
	srv.DrainAndClose()
	return 0
}

func bindListener(host string, port int, explicit bool) (net.Listener, int, error) {
	tryBind := func(p int) (net.Listener, int, error) {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p)))
		if err != nil {
			return nil, 0, err
		}
		actual := ln.Addr().(*net.TCPAddr).Port
		return ln, actual, nil
	}
	ln, actual, err := tryBind(port)
	if err == nil || explicit || port != 8787 {
		return ln, actual, err
	}
	for p := 8788; p <= 8797; p++ {
		if ln, actual, err = tryBind(p); err == nil {
			fmt.Fprintf(os.Stderr, "spiegel: port 8787 in use; bound to %s:%d\n", host, actual)
			return ln, actual, nil
		}
	}
	return nil, 0, err
}

func printStartupBanner(cfg *config.Config, srv *server.Server, boundAddr, pubURL string, copiedPrompt bool) {
	rem, finite, _ := srv.TTLRemaining()
	ttlLine := "never (persistent session)"
	if finite {
		exp := time.Now().Local().Add(time.Duration(rem) * time.Second).Format("15:04:05 MST")
		ttlLine = fmt.Sprintf("%s (in %s)", exp, fmtDuration(rem))
	}
	fmt.Fprintf(os.Stderr, "\nspiegel v%s listening on http://%s\n", config.Version, boundAddr)
	if pubURL != "http://"+boundAddr {
		fmt.Fprintf(os.Stderr, "  Public URL : %s\n", pubURL)
	} else {
		fmt.Fprintln(os.Stderr, "  Public URL : loopback only (pass --funnel to expose via Tailscale Funnel)")
	}
	if copiedPrompt {
		fmt.Fprintln(os.Stderr, "  Clipboard  : Gemini Task prompt copied (--copy)")
	}
	fmt.Fprintf(os.Stderr, "  Session ID : %s\n", srv.SessionID)
	fmt.Fprintf(os.Stderr, "  Root Dir   : %s\n", srv.Primary.RootDir)
	fmt.Fprintf(os.Stderr, "  Mode       : %s", srv.Primary.Mode)
	if len(cfg.Writable) > 0 {
		fmt.Fprintf(os.Stderr, " (writable: %s)", strings.Join(cfg.Writable, ", "))
	}
	fmt.Fprintln(os.Stderr)
	if cfg.HardDelete {
		fmt.Fprintln(os.Stderr, "  Trash      : disabled (--hard-delete)")
	} else {
		fmt.Fprintf(os.Stderr, "  Trash      : %s\n", srv.Primary.TrashDir)
	}
	fmt.Fprintf(os.Stderr, "  Expires    : %s\n", ttlLine)
	tokForPrompt := ""
	if cfg.TokenAutoGenerated {
		tokForPrompt = cfg.Token
	}
	multiMap := map[string]string{}
	if srv.MultiHub {
		for alias := range srv.Projects {
			multiMap[alias] = strings.TrimRight(pubURL, "/") + "/p/" + alias
		}
	}
	fmt.Fprintln(os.Stderr)
	fmt.Fprint(os.Stderr, BuildGeminiTaskPrompt(PromptSpec{
		ProjectName: srv.Primary.Name,
		URL:         pubURL,
		Token:       tokForPrompt,
		Mode:        string(srv.Primary.Mode),
		Writable:    cfg.Writable,
		MultiHub:    multiMap,
	}))
	if cfg.QR {
		fmt.Fprintln(os.Stderr, "\nPairing matrix:")
		fmt.Fprint(os.Stderr, funnel.RenderCompactMatrix(pubURL))
	}
	fmt.Fprintln(os.Stderr)
}

func mustJSON(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}
