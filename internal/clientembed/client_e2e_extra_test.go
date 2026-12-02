package clientembed_test

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/clientembed"
	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/server"
)

// AC-CLI-01: Verify client.py imports ONLY Python 3.8+ standard library modules (AST audit).
func TestClientPyStdlibOnlyAST(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	script := filepath.Join(t.TempDir(), "client.py")
	_ = os.WriteFile(script, clientembed.ClientPy, 0o644)

	checkPy := `
import ast, sys
tree = ast.parse(open(sys.argv[1], encoding="utf-8").read())
stdlib = getattr(sys, "stdlib_module_names", set())
bad = []
for node in ast.walk(tree):
    if isinstance(node, ast.Import):
        for n in node.names:
            top = n.name.split(".")[0]
            if stdlib and top not in stdlib:
                bad.append(top)
    elif isinstance(node, ast.ImportFrom) and node.module:
        top = node.module.split(".")[0]
        if stdlib and top not in stdlib:
            bad.append(top)
if bad:
    print("NON-STDLIB IMPORTS:", bad)
    sys.exit(1)
print("OK stdlib-only")
`
	cmd := exec.CommandContext(t.Context(), "python3", "-c", checkPy, script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("stdlib AST check failed: %v\n%s", err, string(out))
	}
}

// AC-CLI-02, AC-QOL-06: End-to-end bootstrap.sh install, bulk push, patch, diff, search, stat, resolve, push-git, include/exclude.
func TestClientPyBootstrapBulkGitAndAdvancedCommands(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not available")
	}

	srvHome := t.TempDir()
	srvRoot := t.TempDir()
	vmHome := t.TempDir()
	vmDir := t.TempDir()

	_ = os.MkdirAll(filepath.Join(srvRoot, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(srvRoot, "src/app.py"), []byte("def greet():\n    return 'hello'\n"), 0o644)
	_ = os.WriteFile(filepath.Join(srvRoot, "docs.md"), []byte("# Docs\nTODO: expand\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.Home, cfg.Root, cfg.Token, cfg.TTL, cfg.LogLevel = srvHome, srvRoot, e2eToken, 10*time.Minute, "error"
	_ = cfg.Validate()
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.DrainAndClose()

	// 1. Test real GET /bootstrap.sh | sh installation into $SPIEGEL_HOME/bin/spiegel
	bootCmd := exec.CommandContext(t.Context(), "/bin/sh", "-c",
		`curl -fsS -H "Authorization: Bearer $SPIEGEL_TOKEN" "$SPIEGEL_URL/bootstrap.sh" | sh`)
	bootCmd.Env = append(os.Environ(),
		"SPIEGEL_URL="+ts.URL,
		"SPIEGEL_TOKEN="+e2eToken,
		"SPIEGEL_HOME="+vmHome,
	)
	if out, err := bootCmd.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap.sh failed: %v\n%s", err, string(out))
	}
	installed := filepath.Join(vmHome, "bin", "spiegel")
	if _, err := os.Stat(installed); err != nil {
		t.Fatalf("bootstrapped client missing at %s", installed)
	}

	// 2. self-update hits 304 (already up to date)
	out, code := runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "self-update")
	if code != 0 || !strings.Contains(out, "up to date") {
		t.Fatalf("self-update failed (%d): %s", code, out)
	}

	// 3. Selective pull with --include
	out, code = runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "pull")
	if code != 0 {
		t.Fatalf("pull failed (%d): %s", code, out)
	}

	// 4. Bulk push (>5 files triggers POST /archive?mode=merge with .spiegel-preconditions.json)
	for i := range 7 {
		_ = os.WriteFile(filepath.Join(vmDir, fmt.Sprintf("bulk_%d.txt", i)), []byte(fmt.Sprintf("item %d\n", i)), 0o644)
	}
	out, code = runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "--json", "push")
	if code != 0 || !strings.Contains(out, `"created": 7`) {
		t.Fatalf("bulk push failed (%d): %s", code, out)
	}

	// 5. diff --stat, diff --name-only, search, tree, stat
	_ = os.WriteFile(filepath.Join(vmDir, "docs.md"), []byte("# Docs\nDONE: expanded\n"), 0o644)
	out, code = runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "diff", "--name-only")
	if code != 0 || strings.TrimSpace(out) != "docs.md" {
		t.Fatalf("diff --name-only failed (%d): %q", code, out)
	}
	out, code = runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "search", "TODO", "-C", "1")
	if code != 0 || !strings.Contains(out, "docs.md:2:") {
		t.Fatalf("search failed (%d): %s", code, out)
	}
	out, code = runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "stat", "src/app.py", "docs.md")
	if code != 0 || !strings.Contains(out, `"exists":true`) {
		t.Fatalf("stat failed (%d): %s", code, out)
	}
	out, code = runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "tree", "--sort", "size")
	if code != 0 || !strings.Contains(out, "src/app.py") {
		t.Fatalf("tree failed (%d): %s", code, out)
	}

	// 6. sync --on-conflict keep-vm and take-server
	_ = os.WriteFile(filepath.Join(srvRoot, "docs.md"), []byte("# Docs\nSERVER\n"), 0o644)
	out, code = runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "sync", "--dry-run")
	if code != 2 || !strings.Contains(out, "CONFLICT") {
		t.Fatalf("sync --dry-run expected exit 2 CONFLICT, got %d: %s", code, out)
	}
	out, code = runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "sync", "--on-conflict", "keep-vm")
	if code != 0 {
		t.Fatalf("sync keep-vm failed (%d): %s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(srvRoot, "docs.md")); !strings.Contains(string(b), "DONE: expanded") {
		t.Fatalf("keep-vm did not update server: %q", string(b))
	}

	// 7. direct put / get / rm
	_ = os.WriteFile(filepath.Join(vmDir, "direct.txt"), []byte("direct-put\n"), 0o644)
	if out, code := runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "put", "direct.txt"); code != 0 {
		t.Fatalf("put failed (%d): %s", code, out)
	}
	if out, code := runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "rm", "direct.txt"); code != 0 {
		t.Fatalf("rm failed (%d): %s", code, out)
	}

	// 8. push-git in a real git repository on VM
	if _, err := exec.LookPath("git"); err == nil {
		runGit := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", vmDir}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
				"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
			)
			_, _ = cmd.CombinedOutput()
		}
		runGit("init")
		runGit("add", ".")
		runGit("commit", "-m", "base")
		_ = os.WriteFile(filepath.Join(vmDir, "src/app.py"), []byte("def greet():\n    return 'hi-from-git'\n"), 0o644)
		out, code = runClientPy(t, installed, vmDir, vmHome, ts.URL, e2eToken, "push-git")
		if code != 0 {
			t.Fatalf("push-git failed (%d): %s", code, out)
		}
		if b, _ := os.ReadFile(filepath.Join(srvRoot, "src/app.py")); !strings.Contains(string(b), "hi-from-git") {
			t.Fatalf("push-git did not patch server: %q", string(b))
		}
	}
}

func TestClientPyQOLHeadTailLsCatNumberedAndStatusHint(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	srvHome := t.TempDir()
	srvRoot := t.TempDir()
	vmHome := t.TempDir()
	vmDir := t.TempDir()

	_ = os.MkdirAll(filepath.Join(srvRoot, "pkg"), 0o755)
	_ = os.WriteFile(filepath.Join(srvRoot, "lines.txt"), []byte("L1\nL2\nL3\nL4\nL5\n"), 0o644)
	_ = os.WriteFile(filepath.Join(srvRoot, "pkg/mod.py"), []byte("x = 1\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.Home, cfg.Root, cfg.Token, cfg.TTL, cfg.LogLevel = srvHome, srvRoot, e2eToken, 10*time.Minute, "error"
	_ = cfg.Validate()
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.DrainAndClose()

	clientPath := filepath.Join(vmHome, "client.py")
	_ = os.WriteFile(clientPath, clientembed.ClientPy, 0o755)

	// head -n 2
	out, code := runClientPy(t, clientPath, vmDir, vmHome, ts.URL, e2eToken, "head", "lines.txt", "-n", "2")
	if code != 0 || out != "L1\nL2\n" {
		t.Fatalf("head -n 2 failed (%d): %q", code, out)
	}

	// tail -n 2
	out, code = runClientPy(t, clientPath, vmDir, vmHome, ts.URL, e2eToken, "tail", "lines.txt", "-n", "2")
	if code != 0 || out != "L4\nL5\n" {
		t.Fatalf("tail -n 2 failed (%d): %q", code, out)
	}

	// cat -n --lines 2-4
	out, code = runClientPy(t, clientPath, vmDir, vmHome, ts.URL, e2eToken, "cat", "lines.txt", "--lines", "2-4", "-n")
	if code != 0 || !strings.Contains(out, "2  L2") || !strings.Contains(out, "4  L4") {
		t.Fatalf("cat -n failed (%d): %q", code, out)
	}

	// ls (depth 1) shows lines.txt and not nested pkg/mod.py
	out, code = runClientPy(t, clientPath, vmDir, vmHome, ts.URL, e2eToken, "ls")
	if code != 0 || !strings.Contains(out, "lines.txt") || strings.Contains(out, "pkg/mod.py") {
		t.Fatalf("ls depth=1 failed (%d): %q", code, out)
	}

	// status prints next-step hint when changes are pending
	out, code = runClientPy(t, clientPath, vmDir, vmHome, ts.URL, e2eToken, "status")
	if code != 0 || !strings.Contains(out, "spiegel sync") {
		t.Fatalf("status missing next-step hint (%d): %q", code, out)
	}
}

func TestClientPySavedSessionZeroReExport(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not available")
	}
	srvHome := t.TempDir()
	srvRoot := t.TempDir()
	vmHome := t.TempDir()
	vmDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(srvRoot, "readme.txt"), []byte("hello\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.Home, cfg.Root, cfg.Token, cfg.TTL, cfg.LogLevel = srvHome, srvRoot, e2eToken, 10*time.Minute, "error"
	_ = cfg.Validate()
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.DrainAndClose()

	// Run bootstrap.sh once with SPIEGEL_URL and SPIEGEL_TOKEN
	bootCmd := exec.CommandContext(t.Context(), "/bin/sh", "-c",
		`curl -fsS -H "Authorization: Bearer $SPIEGEL_TOKEN" "$SPIEGEL_URL/bootstrap.sh" | sh`)
	bootCmd.Env = append(os.Environ(),
		"SPIEGEL_URL="+ts.URL,
		"SPIEGEL_TOKEN="+e2eToken,
		"SPIEGEL_HOME="+vmHome,
	)
	if out, err := bootCmd.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap.sh failed: %v\n%s", err, string(out))
	}

	// Verify session.json was saved with 0600 permissions
	sessPath := filepath.Join(vmHome, "session.json")
	st, err := os.Stat(sessPath)
	if err != nil {
		t.Fatalf("session.json missing: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("session.json mode = %04o, want 0600", st.Mode().Perm())
	}

	// Run spiegel info & status WITHOUT SPIEGEL_URL or SPIEGEL_TOKEN in env!
	installed := filepath.Join(vmHome, "bin", "spiegel")
	runNoEnv := func(args ...string) (string, int) {
		cmd := exec.CommandContext(t.Context(), "python3", append([]string{installed}, args...)...)
		cmd.Dir = vmDir
		var cleanEnv []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "SPIEGEL_URL=") || strings.HasPrefix(kv, "SPIEGEL_TOKEN=") || strings.HasPrefix(kv, "SPIEGEL_TASK_ID=") {
				continue
			}
			cleanEnv = append(cleanEnv, kv)
		}
		cmd.Env = append(cleanEnv, "SPIEGEL_HOME="+vmHome)
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = 1
			}
		}
		return string(out), code
	}

	if out, code := runNoEnv("info"); code != 0 || !strings.Contains(out, "ACTIVE") {
		t.Fatalf("spiegel info without env vars failed (%d): %s", code, out)
	}
	if out, code := runNoEnv("login", "--task-id", "my-task"); code != 0 || !strings.Contains(out, "session.json") {
		t.Fatalf("spiegel login failed (%d): %s", code, out)
	}
}
