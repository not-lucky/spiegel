package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/server"
)

func captureStdout(t *testing.T, fn func() int) (string, int) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := fn()
	_ = w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String(), code
}

func TestCLIExtraNixPromptDoctorCompletionAndProjects(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	t.Setenv("SPIEGEL_HOME", home)

	origWD, _ := os.Getwd()
	if err := os.Chdir(work); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// 1. spiegel nix print
	out, code := captureStdout(t, func() int { return run([]string{"nix", "print"}) })
	if code != 0 || !strings.Contains(out, "_spiegel_nix_setup_main") {
		t.Fatalf("nix print failed: code=%d len=%d", code, len(out))
	}

	// 2. spiegel init --preset go --with-config
	out, code = captureStdout(t, func() int { return run([]string{"init", "--preset", "go", "--with-config"}) })
	if code != 0 || !strings.Contains(out, "Created .spiegelignore") {
		t.Fatalf("init failed: code=%d out=%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(work, ".spiegel.toml")); err != nil {
		t.Fatalf("expected .spiegel.toml: %v", err)
	}

	// 3. spiegel add --with-nix + spiegel projects --json + spiegel prompt --with-nix + --raw-env + spiegel remove
	out, code = captureStdout(t, func() int { return run([]string{"add", "myproj", work, "--with-nix"}) })
	if code != 0 || !strings.Contains(out, "SPIEGEL_ENSURE_NIX=1") || !strings.Contains(out, "spiegel nix ensure") {
		t.Fatalf("add --with-nix unexpected output (code=%d):\n%s", code, out)
	}

	out, code = captureStdout(t, func() int { return run([]string{"projects", "--json"}) })
	if code != 0 || !strings.Contains(out, `"myproj"`) {
		t.Fatalf("projects --json failed: code=%d out=%s", code, out)
	}

	out, code = captureStdout(t, func() int { return run([]string{"prompt", "@myproj", "--with-nix"}) })
	if code != 0 || !strings.Contains(out, "SPIEGEL_ENSURE_NIX=1") {
		t.Fatalf("prompt --with-nix failed: code=%d out=%s", code, out)
	}

	out, code = captureStdout(t, func() int { return run([]string{"prompt", "@myproj", "--raw-env"}) })
	if code != 0 || !strings.Contains(out, "export SPIEGEL_URL=") || !strings.Contains(out, "export SPIEGEL_TOKEN=") {
		t.Fatalf("prompt --raw-env failed: code=%d out=%s", code, out)
	}

	if code := run([]string{"remove", "myproj"}); code != 0 {
		t.Fatalf("remove myproj exited %d", code)
	}

	// 4. spiegel doctor --fix --json
	out, code = captureStdout(t, func() int { return run([]string{"doctor", "--fix", "--json"}) })
	if code != 0 {
		t.Fatalf("doctor --fix --json exited %d: %s", code, out)
	}
	var docResp struct {
		OK     bool `json:"ok"`
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"checks"`
	}
	if err := json.Unmarshal([]byte(out), &docResp); err != nil {
		t.Fatalf("parse doctor json: %v\n%s", err, out)
	}
	if !docResp.OK || len(docResp.Checks) < 7 {
		t.Fatalf("unexpected doctor json: %+v", docResp)
	}

	// 5. spiegel completion bash/zsh/fish includes nix and --with-nix
	for _, sh := range []string{"bash", "zsh", "fish"} {
		out, code = captureStdout(t, func() int { return run([]string{"completion", sh}) })
		if code != 0 || !strings.Contains(out, "nix") || !strings.Contains(out, "with-nix") {
			t.Fatalf("completion %s failed: code=%d out=%s", sh, code, out)
		}
	}
}

func TestCLIExtraQOLTopLogsIgnoreCheckJSONAndFishShortFlag(t *testing.T) {
	home := t.TempDir()
	projDir := t.TempDir()
	t.Setenv("SPIEGEL_HOME", home)
	if err := config.EnsureHomeLayout(home); err != nil {
		t.Fatal(err)
	}
	origWD, _ := os.Getwd()
	_ = os.Chdir(projDir)
	defer func() { _ = os.Chdir(origWD) }()

	// 1. ignore-check --json
	out, code := captureStdout(t, func() int { return run([]string{"ignore-check", "--json", ".env", "main.go", ".spiegelignore"}) })
	if code != 0 {
		t.Fatalf("ignore-check --json failed: %d %s", code, out)
	}
	var ic []struct {
		Path      string `json:"path"`
		Ignored   bool   `json:"ignored"`
		Protected bool   `json:"protected"`
	}
	if err := json.Unmarshal([]byte(out), &ic); err != nil || len(ic) != 3 || !ic[0].Ignored || ic[1].Ignored || !ic[2].Protected {
		t.Fatalf("unexpected ignore-check --json: %+v err=%v", ic, err)
	}

	// 2. logs --method and --path filters
	logPath := filepath.Join(home, "logs", "s_filter_test.jsonl")
	logLines := strings.Join([]string{
		`{"time":"2026-12-02T10:00:01Z","level":"INFO","msg":"http_request","method":"GET","path":"/health","status":200,"duration_ms":1}`,
		`{"time":"2026-12-02T10:00:02Z","level":"INFO","msg":"http_request","method":"PUT","path":"/files/src/app.go","status":200,"duration_ms":5}`,
		`{"time":"2026-12-02T10:00:03Z","level":"INFO","msg":"http_request","method":"PUT","path":"/files/README.md","status":200,"duration_ms":2}`,
	}, "\n") + "\n"
	_ = os.WriteFile(logPath, []byte(logLines), 0o600)
	out, code = captureStdout(t, func() int { return run([]string{"logs", "--method", "PUT", "--path", "src/app.go", "s_filter_test"}) })
	if code != 0 || !strings.Contains(out, "/files/src/app.go") || strings.Contains(out, "README.md") || strings.Contains(out, "/health") {
		t.Fatalf("logs filter mismatch: code=%d out=%q", code, out)
	}

	// 3. completion fish emits -s q (not -l -q) and includes top/open
	out, code = captureStdout(t, func() int { return run([]string{"completion", "fish"}) })
	if code != 0 || strings.Contains(out, "-l -q") || !strings.Contains(out, "-s q") || !strings.Contains(out, "top") || !strings.Contains(out, "open") {
		t.Fatalf("fish completion mismatch: code=%d out=%s", code, out)
	}

	// 4. spiegel top --json against a live session
	cfg := config.DefaultConfig()
	cfg.Home = home
	cfg.Root = projDir
	cfg.Token = "test-cli-top-token-123456789012345678901234"
	cfg.TTL = 0
	_ = cfg.Validate()
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.StartControlSocket("127.0.0.1:0", 0, nil); err != nil {
		t.Fatal(err)
	}
	defer srv.DrainAndClose()

	out, code = captureStdout(t, func() int { return run([]string{"top", "--json"}) })
	if code != 0 || !strings.Contains(out, "req_per_sec") || !strings.Contains(out, "p50_latency_ms") {
		t.Fatalf("spiegel top --json failed: code=%d out=%s", code, out)
	}
}
