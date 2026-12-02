package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/server"
)

func TestDaemonCLISubcommands(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	t.Setenv("SPIEGEL_HOME", home)

	origWD, _ := os.Getwd()
	if err := os.Chdir(work); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// version & help
	if code := run([]string{"version"}); code != 0 {
		t.Fatalf("version exited %d", code)
	}
	if code := run([]string{"help"}); code != 0 {
		t.Fatalf("help exited %d", code)
	}

	// init --preset go --from-gitignore --with-config
	_ = os.WriteFile(filepath.Join(work, ".gitignore"), []byte("*.tmp\n"), 0o644)
	if code := run([]string{"init", "--preset", "go", "--from-gitignore", "--with-config"}); code != 0 {
		t.Fatalf("init exited %d", code)
	}
	if _, err := os.Stat(filepath.Join(work, ".spiegelignore")); err != nil {
		t.Fatalf(".spiegelignore not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(work, ".spiegel.toml")); err != nil {
		t.Fatalf(".spiegel.toml not created: %v", err)
	}

	// Auto-detect presets
	for file, want := range map[string]string{
		"go.mod":         "go",
		"Cargo.toml":     "rust",
		"pyproject.toml": "python",
		"package.json":   "node",
		"pom.xml":        "java",
	} {
		d := t.TempDir()
		_ = os.WriteFile(filepath.Join(d, file), []byte(""), 0o644)
		if got := detectPreset(d); got != want {
			t.Fatalf("detectPreset(%s) = %q, want %q", file, got, want)
		}
	}

	// config path & show
	if code := run([]string{"config", "path"}); code != 0 {
		t.Fatalf("config path exited %d", code)
	}
	if code := run([]string{"config", "show"}); code != 0 {
		t.Fatalf("config show exited %d", code)
	}
	if code := run([]string{"config", "invalid"}); code == 0 {
		t.Fatal("expected non-zero exit for invalid config subcommand")
	}

	// ignore-check
	if code := run([]string{"ignore-check", ".env", "main.go", ".spiegelignore"}); code != 0 {
		t.Fatalf("ignore-check exited %d", code)
	}

	// doctor --fix repairs non-0700 home permissions & prunes stale session
	_ = config.EnsureHomeLayout(home)
	_ = os.Chmod(home, 0o755)
	_ = os.WriteFile(filepath.Join(home, "sessions", "stale.json"), []byte(`{"session_id":"stale","pid":999999}`), 0o600)
	if code := run([]string{"doctor", "--fix"}); code != 0 {
		t.Fatalf("doctor --fix exited %d", code)
	}
	st, _ := os.Stat(home)
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("doctor --fix did not restore 0700 on home: %04o", st.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(home, "sessions", "stale.json")); !os.IsNotExist(err) {
		t.Fatal("doctor --fix did not prune stale session JSON")
	}

	// completion bash/zsh/fish + unknown shell error
	for _, sh := range []string{"bash", "zsh", "fish"} {
		if code := run([]string{"completion", sh}); code != 0 {
			t.Fatalf("completion %s exited %d", sh, code)
		}
	}
	if code := run([]string{"completion", "powershell"}); code == 0 {
		t.Fatal("expected non-zero exit for unknown completion shell")
	}

	// ps (--json, -q), history, trash list/gc, stage list/gc (empty states)
	if code := run([]string{"ps", "--json"}); code != 0 {
		t.Fatalf("ps --json exited %d", code)
	}
	if code := run([]string{"ps", "-q"}); code != 0 {
		t.Fatalf("ps -q exited %d", code)
	}
	if code := run([]string{"history", "--json"}); code != 0 {
		t.Fatalf("history --json exited %d", code)
	}
	if code := run([]string{"trash", "list"}); code != 0 {
		t.Fatalf("trash list exited %d", code)
	}
	if code := run([]string{"trash", "gc", "--dry-run"}); code != 0 {
		t.Fatalf("trash gc --dry-run exited %d", code)
	}
	if code := run([]string{"stage", "list"}); code != 0 {
		t.Fatalf("stage list exited %d", code)
	}
	if code := run([]string{"stage", "gc"}); code != 0 {
		t.Fatalf("stage gc exited %d", code)
	}
}

func TestAddProjectGeminiPromptAndRemove(t *testing.T) {
	home := t.TempDir()
	projDir := t.TempDir()
	t.Setenv("SPIEGEL_HOME", home)

	if code := run([]string{"add", "myapp", projDir, "--mode", "stage", "--writable", "src/**"}); code != 0 {
		t.Fatalf("spiegel add exited %d", code)
	}
	if code := run([]string{"projects"}); code != 0 {
		t.Fatalf("spiegel projects exited %d", code)
	}
	if code := run([]string{"projects", "--json"}); code != 0 {
		t.Fatalf("spiegel projects --json exited %d", code)
	}
	if code := run([]string{"prompt", "@myapp"}); code != 0 {
		t.Fatalf("spiegel prompt @myapp exited %d", code)
	}
	if code := run([]string{"prompt", "@myapp", "--format", "compact"}); code != 0 {
		t.Fatalf("spiegel prompt --format compact exited %d", code)
	}

	p := BuildGeminiTaskPrompt(PromptSpec{
		ProjectName: "myapp",
		URL:         "https://devbox.ts.net/p/myapp",
		Mode:        "stage",
		Writable:    []string{"src/**"},
	})
	for _, want := range []string{"GEMINI TASK PROMPT", "bootstrap.sh", "spiegel pull", "spiegel sync", "SPIEGEL_TASK_ID", "src/**"} {
		if !containsStr(p, want) {
			t.Fatalf("Gemini Task prompt missing %q:\n%s", want, p)
		}
	}

	// Multi-hub prompt format
	multi := BuildGeminiTaskPrompt(PromptSpec{
		MultiHub: map[string]string{
			"api": "https://devbox.ts.net/p/api",
			"web": "https://devbox.ts.net/p/web",
		},
		Compact: true,
	})
	if !containsStr(multi, "api: https://devbox.ts.net/p/api") || !containsStr(multi, "web: https://devbox.ts.net/p/web") {
		t.Fatalf("multi-hub prompt missing aliases:\n%s", multi)
	}

	if code := run([]string{"remove", "myapp"}); code != 0 {
		t.Fatalf("spiegel remove exited %d", code)
	}
}

func TestFormattersAndLogLevelRank(t *testing.T) {
	if got := fmtBytes(512); got != "512B" {
		t.Fatalf("fmtBytes(512) = %q", got)
	}
	if got := fmtBytes(2048); got != "2.0KB" {
		t.Fatalf("fmtBytes(2048) = %q", got)
	}
	if got := fmtDuration(3665); got != "1h01m" {
		t.Fatalf("fmtDuration(3665) = %q", got)
	}
	if logLevelRank("DEBUG") >= logLevelRank("INFO") || logLevelRank("INFO") >= logLevelRank("WARN") || logLevelRank("WARN") >= logLevelRank("ERROR") {
		t.Fatal("logLevelRank ordering broken")
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestAddAutoAliasAndLiveSessionPrompt(t *testing.T) {
	home := t.TempDir()
	baseDir := t.TempDir()
	aptusDir := filepath.Join(baseDir, "aptus")
	if err := os.MkdirAll(aptusDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPIEGEL_HOME", home)

	// Start a live daemon with control socket so `spiegel add` resolves live URL & token.
	cfg := config.DefaultConfig()
	cfg.Home = home
	cfg.Root = baseDir
	cfg.PublicURL = "https://devbox.ts.net"
	cfg.Token = "0123456789abcdef0123456789abcdef0123456789ab"
	cfg.TTL = time.Hour
	cfg.LogLevel = "error"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.DrainAndClose()
	if err := srv.StartControlSocket("127.0.0.1:8787", 8787, nil); err != nil {
		t.Fatal(err)
	}

	// Pass only path (no alias) -> alias inferred as "aptus"
	if code := run([]string{"add", aptusDir}); code != 0 {
		t.Fatalf("spiegel add <path> exited %d", code)
	}
	rv, err := config.LoadTOML(filepath.Join(home, "config.toml"))
	if err != nil || rv == nil {
		t.Fatalf("LoadTOML failed: %v", err)
	}
	if _, ok := rv.Projects["aptus"]; !ok {
		t.Fatalf("expected auto-inferred @aptus project in config.toml, got %+v", rv.Projects)
	}

	// Verify live session prompt resolver returns real URL and token (no placeholders)
	gotURL, gotTok := resolveLiveSessionPrompt(home, "/p/aptus")
	if gotURL != "https://devbox.ts.net/p/aptus" {
		t.Fatalf("resolveLiveSessionPrompt URL = %q, want https://devbox.ts.net/p/aptus", gotURL)
	}
	if gotTok != cfg.Token {
		t.Fatalf("resolveLiveSessionPrompt token = %q, want live token", gotTok)
	}
}
