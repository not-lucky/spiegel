package clientembed_test

import (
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

const e2eToken = "abcdef0123456789abcdef0123456789abcdef01234"

func runClientPy(t *testing.T, scriptPath, vmDir, vmHome, url, token string, extraArgs ...string) (string, int) {
	t.Helper()
	args := append([]string{scriptPath, "--home", vmHome, "--dir", vmDir, "--retries", "0"}, extraArgs...)
	cmd := exec.CommandContext(t.Context(), "python3", args...)
	cmd.Env = append(os.Environ(),
		"SPIEGEL_URL="+url,
		"SPIEGEL_TOKEN="+token,
		"NO_COLOR=1",
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return string(out), ee.ExitCode()
	}
	t.Fatalf("exec python3 failed: %v", err)
	return "", -1
}

// AC-CLI-01..06, AC-QOL-06: End-to-end Python client.py test against a live Go spiegel server.
func TestClientPyEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}

	srvHome := t.TempDir()
	srvRoot := t.TempDir()
	vmHome := t.TempDir()
	vmDir := t.TempDir()

	// Seed server files
	_ = os.MkdirAll(filepath.Join(srvRoot, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(srvRoot, "README.md"), []byte("# Spiegel Test\nline 2\nline 3\n"), 0o644)
	_ = os.WriteFile(filepath.Join(srvRoot, "src/run.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755)
	_ = os.WriteFile(filepath.Join(srvRoot, ".env"), []byte("TOP_SECRET=1\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.Home = srvHome
	cfg.Root = srvRoot
	cfg.Token = e2eToken
	cfg.TTL = 10 * time.Minute
	cfg.LogLevel = "error"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.DrainAndClose()

	// Write embedded client.py to temp path (verifying zero token leak)
	if strings.Contains(string(clientembed.ClientPy), e2eToken) {
		t.Fatal("client.py embedded token!")
	}
	scriptPath := filepath.Join(vmHome, "spiegel")
	if err := os.WriteFile(scriptPath, clientembed.ClientPy, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. ping & env
	out, code := runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "ping")
	if code != 0 || !strings.Contains(out, "OK") {
		t.Fatalf("ping failed (%d): %s", code, out)
	}
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "env")
	if code != 0 || strings.Contains(out, e2eToken) {
		t.Fatalf("env failed or leaked token (%d): %s", code, out)
	}

	// 2. Bootstrap pull + exec bit preservation + .env excluded
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "pull")
	if code != 0 {
		t.Fatalf("bootstrap pull failed (%d): %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(vmDir, ".env")); !os.IsNotExist(err) {
		t.Fatal(".env was synced to VM!")
	}
	st, err := os.Stat(filepath.Join(vmDir, "src/run.sh"))
	if err != nil || st.Mode().Perm()&0o100 == 0 {
		t.Fatalf("src/run.sh exec bit not preserved: %v %v", st, err)
	}

	// 3. Second pull hits 304
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "pull")
	if code != 0 || !strings.Contains(out, "304") {
		t.Fatalf("expected 304 incremental pull (%d): %s", code, out)
	}

	// 4. Edit on VM and push
	_ = os.WriteFile(filepath.Join(vmDir, "new.txt"), []byte("from-vm\n"), 0o644)
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "push")
	if code != 0 {
		t.Fatalf("push failed (%d): %s", code, out)
	}
	got, _ := os.ReadFile(filepath.Join(srvRoot, "new.txt"))
	if string(got) != "from-vm\n" {
		t.Fatalf("server missing pushed file: %q", string(got))
	}

	// 5. 3-way conflict -> exit 2 on abort, exit 0 with sidecar
	_ = os.WriteFile(filepath.Join(srvRoot, "new.txt"), []byte("server-edit\n"), 0o644)
	_ = os.WriteFile(filepath.Join(vmDir, "new.txt"), []byte("vm-edit\n"), 0o644)
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "sync")
	if code != 2 {
		t.Fatalf("expected exit code 2 on 3-way conflict, got %d: %s", code, out)
	}
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "sync", "--on-conflict", "sidecar")
	if code != 0 {
		t.Fatalf("sidecar sync failed (%d): %s", code, out)
	}
	sidecars, _ := filepath.Glob(filepath.Join(vmDir, "new.spiegel-conflict-*.txt"))
	if len(sidecars) != 1 {
		t.Fatalf("expected 1 sidecar file, got %v", sidecars)
	}

	// 6. mv, cat --lines, stat, recent, search, ignore-check
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "cat", "README.md", "--lines", "1-2")
	if code != 0 || out != "# Spiegel Test\nline 2\n" {
		t.Fatalf("cat --lines failed (%d): %q", code, out)
	}
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "mv", "new.txt", "renamed.txt")
	if code != 0 {
		t.Fatalf("mv failed (%d): %s", code, out)
	}
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "recent", "5")
	if code != 0 || !strings.Contains(out, "renamed.txt") {
		t.Fatalf("recent failed (%d): %s", code, out)
	}
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "ignore-check", ".env", "README.md")
	if code != 0 || !strings.Contains(out, "IGNORED") || !strings.Contains(out, "SYNCED") {
		t.Fatalf("ignore-check failed (%d): %s", code, out)
	}

	// 7. Exit code 4 on paused server
	srv.SetPaused(true)
	_, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "status")
	if code != 4 {
		t.Fatalf("expected exit code 4 when server paused, got %d", code)
	}
	srv.SetPaused(false)

	// 8. Exit code 3 on bad token
	_, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, "wrong-token-1234567890123456789012345678", "ping")
	if code != 3 {
		t.Fatalf("expected exit code 3 on 401, got %d", code)
	}
}
