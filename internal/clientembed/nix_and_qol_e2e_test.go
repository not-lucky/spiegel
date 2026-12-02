package clientembed_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spiegel-sync/spiegel/internal/clientembed"
	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/server"
)

func TestInstallNixScriptValidAndCheck(t *testing.T) {
	if len(clientembed.InstallNixSh) == 0 {
		t.Fatal("InstallNixSh is empty")
	}
	if len(clientembed.InstallNixShSHA256) != 64 {
		t.Fatalf("unexpected InstallNixShSHA256 length: %d", len(clientembed.InstallNixShSHA256))
	}
	scriptPath := filepath.Join(t.TempDir(), "install_nix.sh")
	if err := os.WriteFile(scriptPath, clientembed.InstallNixSh, 0o755); err != nil {
		t.Fatal(err)
	}

	// Syntax check via bash -n
	cmd := exec.CommandContext(t.Context(), "bash", "-n", scriptPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n failed: %v\n%s", err, string(out))
	}

	// --help exits 0 and documents flags
	cmd = exec.CommandContext(t.Context(), "bash", scriptPath, "--help")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("--help failed: %v\n%s", err, string(out))
	}
	for _, want := range []string{"--check", "--force", "--quiet", "--with-example"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("--help output missing %q:\n%s", want, string(out))
		}
	}

	// Unknown flag fails cleanly
	cmd = exec.CommandContext(t.Context(), "bash", scriptPath, "--no-such-flag")
	if err := cmd.Run(); err == nil {
		t.Fatal("expected non-zero exit for unknown flag")
	}
}

func TestInstallNixEndpointAndClientQOLCommands(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}

	home := t.TempDir()
	root := t.TempDir()
	vmDir := t.TempDir()
	vmHome := t.TempDir()

	_ = os.MkdirAll(filepath.Join(root, "src"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "README.md"), []byte("# spiegel\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "src", "main.go"), []byte("package main\nfunc main(){}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "docs", "guide.md"), []byte(strings.Repeat("a", 2048)), 0o644)

	cfg := config.DefaultConfig()
	cfg.Home = home
	cfg.Root = root
	cfg.Token = e2eToken
	cfg.LogLevel = "error"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.DrainAndClose()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Verify GET /install-nix.sh returns script + ETag + 304 on If-None-Match
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/install-nix.sh", nil)
	req.Header.Set("Authorization", "Bearer "+e2eToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /install-nix.sh status = %d", resp.StatusCode)
	}
	etag := resp.Header.Get("ETag")
	if etag != `"`+clientembed.InstallNixShSHA256+`"` {
		t.Fatalf("unexpected ETag: %q", etag)
	}

	req304, _ := http.NewRequest(http.MethodGet, ts.URL+"/install-nix.sh", nil)
	req304.Header.Set("Authorization", "Bearer "+e2eToken)
	req304.Header.Set("If-None-Match", etag)
	resp304, err := http.DefaultClient.Do(req304)
	if err != nil {
		t.Fatal(err)
	}
	resp304.Body.Close()
	if resp304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", resp304.StatusCode)
	}

	// Write embedded client.py to temp path for E2E CLI checks
	scriptPath := filepath.Join(t.TempDir(), "spiegel")
	if err := os.WriteFile(scriptPath, clientembed.ClientPy, 0o755); err != nil {
		t.Fatal(err)
	}

	// 2. spiegel find "*.md" -H
	out, code := runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "find", "*.md", "-H")
	if code != 0 {
		t.Fatalf("find failed (%d): %s", code, out)
	}
	if !strings.Contains(out, "README.md") || !strings.Contains(out, "docs/guide.md") {
		t.Fatalf("unexpected find output:\n%s", out)
	}

	// 3. spiegel du --json
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "--json", "du")
	if code != 0 {
		t.Fatalf("du --json failed (%d): %s", code, out)
	}
	var duResp struct {
		TotalBytes  int64 `json:"total_bytes"`
		FileCount   int   `json:"file_count"`
		Directories []struct {
			Path  string `json:"path"`
			Bytes int64  `json:"bytes"`
			Files int    `json:"files"`
		} `json:"directories"`
	}
	if err := json.Unmarshal([]byte(out), &duResp); err != nil {
		t.Fatalf("parse du json: %v\n%s", err, out)
	}
	if duResp.FileCount != 3 || duResp.TotalBytes < 2048 || len(duResp.Directories) < 2 {
		t.Fatalf("unexpected du response: %+v", duResp)
	}

	// 4. spiegel doctor --json
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "--json", "doctor")
	if code != 0 {
		t.Fatalf("doctor --json failed (%d): %s", code, out)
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
	if !docResp.OK || len(docResp.Checks) < 4 {
		t.Fatalf("unexpected doctor response: %+v", docResp)
	}

	// 5. spiegel nix status --json (returns valid JSON whether nix is installed or not)
	out, _ = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "--json", "nix", "status")
	var nixResp map[string]any
	if err := json.Unmarshal([]byte(out), &nixResp); err != nil {
		t.Fatalf("parse nix status json: %v\n%s", err, out)
	}
	if _, ok := nixResp["installed"]; !ok {
		t.Fatalf("nix status missing 'installed' key: %+v", nixResp)
	}

	// 6. spiegel login + spiegel logout
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "login", "--url", ts.URL, "--token", e2eToken)
	if code != 0 {
		t.Fatalf("login failed (%d): %s", code, out)
	}
	sessFile := filepath.Join(vmHome, "session.json")
	if _, err := os.Stat(sessFile); err != nil {
		t.Fatalf("expected session.json after login: %v", err)
	}
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "logout")
	if code != 0 {
		t.Fatalf("logout failed (%d): %s", code, out)
	}
	if _, err := os.Stat(sessFile); !os.IsNotExist(err) {
		t.Fatalf("expected session.json removed after logout")
	}
}

func TestClientPyNewQOLCommandsAndLocalHashCache(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	root := t.TempDir()
	home := t.TempDir()
	vmDir := t.TempDir()
	vmHome := t.TempDir()

	_ = os.WriteFile(filepath.Join(root, "alpha.txt"), []byte("hello world\nsecond line\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "scripts"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "scripts", "run.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755)

	cfg := config.DefaultConfig()
	cfg.Home = home
	cfg.Root = root
	cfg.Token = e2eToken
	cfg.TTL = 0
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.DrainAndClose()
	ts := httptest.NewServer(srv)
	defer ts.Close()

	scriptPath := filepath.Join(t.TempDir(), "spiegel.py")
	if err := os.WriteFile(scriptPath, clientembed.ClientPy, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Pull and verify clean (exit 0)
	if out, code := runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "pull"); code != 0 {
		t.Fatalf("pull failed (%d): %s", code, out)
	}
	out, code := runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "--json", "verify")
	if code != 0 {
		t.Fatalf("verify expected exit 0 when clean, got %d: %s", code, out)
	}
	var vr struct {
		Clean    bool     `json:"clean"`
		Matched  int      `json:"matched"`
		Modified []string `json:"modified"`
	}
	if err := json.Unmarshal([]byte(out), &vr); err != nil || !vr.Clean || vr.Matched != 2 {
		t.Fatalf("unexpected verify json: %+v err=%v", vr, err)
	}

	// Verify local stat-keyed hash cache file was created under vmHome/cache
	cacheMatches, _ := filepath.Glob(filepath.Join(vmHome, "cache", "*.hashes.json"))
	if len(cacheMatches) != 1 {
		t.Fatalf("expected 1 local hash cache file, got %v", cacheMatches)
	}

	// Modify local file -> verify/check returns exit 1 and invalidates cache
	_ = os.WriteFile(filepath.Join(vmDir, "alpha.txt"), []byte("modified locally\n"), 0o644)
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "--json", "check")
	if code != 1 {
		t.Fatalf("check expected exit 1 on drift, got %d: %s", code, out)
	}
	if err := json.Unmarshal([]byte(out), &vr); err != nil || vr.Clean || len(vr.Modified) != 1 || vr.Modified[0] != "alpha.txt" {
		t.Fatalf("unexpected check drift json: %+v err=%v", vr, err)
	}

	// 2. spiegel wc --json
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "--json", "wc", "alpha.txt")
	if code != 0 {
		t.Fatalf("wc failed (%d): %s", code, out)
	}
	var wcResp struct {
		Lines int `json:"lines"`
		Words int `json:"words"`
		Bytes int `json:"bytes"`
	}
	if err := json.Unmarshal([]byte(out), &wcResp); err != nil || wcResp.Lines != 2 || wcResp.Words != 4 || wcResp.Bytes != 24 {
		t.Fatalf("unexpected wc json: %+v err=%v", wcResp, err)
	}

	// 3. spiegel grep (alias for search)
	out, code = runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "grep", "second")
	if code != 0 || !strings.Contains(out, "alpha.txt") {
		t.Fatalf("grep failed (%d): %s", code, out)
	}

	// 4. spiegel touch (create, no-clobber, --force)
	if out, code := runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "touch", "new_empty.txt"); code != 0 {
		t.Fatalf("touch failed (%d): %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(root, "new_empty.txt")); err != nil {
		t.Fatalf("expected new_empty.txt on server: %v", err)
	}
	if _, code := runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "touch", "new_empty.txt"); code == 0 {
		t.Fatal("expected second touch without --force to fail with precondition error")
	}
	if out, code := runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "touch", "--force", "new_empty.txt"); code != 0 {
		t.Fatalf("touch --force failed (%d): %s", code, out)
	}

	// 5. spiegel cp (preserves executable mode, rejects overwrite unless --overwrite)
	if out, code := runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "cp", "scripts/run.sh", "scripts/run_copy.sh"); code != 0 {
		t.Fatalf("cp failed (%d): %s", code, out)
	}
	st, err := os.Stat(filepath.Join(root, "scripts", "run_copy.sh"))
	if err != nil || st.Mode()&0o100 == 0 {
		t.Fatalf("expected copied script with exec bit, got err=%v mode=%v", err, st)
	}
	if _, code := runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "cp", "scripts/run.sh", "scripts/run_copy.sh"); code == 0 {
		t.Fatal("expected cp without --overwrite to fail when destination exists")
	}
	if out, code := runClientPy(t, scriptPath, vmDir, vmHome, ts.URL, e2eToken, "cp", "--overwrite", "scripts/run.sh", "scripts/run_copy.sh"); code != 0 {
		t.Fatalf("cp --overwrite failed (%d): %s", code, out)
	}
}
