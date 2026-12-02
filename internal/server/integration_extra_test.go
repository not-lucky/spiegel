package server_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/server"
	"github.com/spiegel-sync/spiegel/internal/txlog"
)

// AC-SEC-04, AC-SEC-05, AC-SEC-06: TTL expiry (shutdown/reject), idle-timeout + keepalive, and live token rotation --grace.
func TestTTLExpiryKeepaliveAndTokenRotation(t *testing.T) {
	// 1. --ttl-action reject returns 401 TOKEN_EXPIRED after TTL elapses
	_, ts, _, _ := newTestEnv(t, func(c *config.Config) {
		c.TTL = 120 * time.Millisecond
		c.TTLAction = config.TTLActionReject
	})
	r, _ := doReq(t, ts, "GET", "/health", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK || r.Header.Get("X-Spiegel-TTL-Remaining") == "" {
		t.Fatalf("expected 200 with X-Spiegel-TTL-Remaining, got %d", r.StatusCode)
	}
	time.Sleep(160 * time.Millisecond)
	r, body := doReq(t, ts, "GET", "/health", nil, authHeaders(nil))
	if r.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "TOKEN_EXPIRED") {
		t.Fatalf("expected 401 TOKEN_EXPIRED, got %d %s", r.StatusCode, string(body))
	}

	// 2. --ttl-action shutdown invokes OnExpire callback
	var expiredCalled atomic.Bool
	srv2, _, _, _ := newTestEnv(t, func(c *config.Config) {
		c.TTL = 80 * time.Millisecond
		c.TTLAction = config.TTLActionShutdown
	})
	srv2.OnExpire = func() { expiredCalled.Store(true) }
	srv2.StartBackground(t.Context())
	deadline := time.Now().Add(2 * time.Second)
	for !expiredCalled.Load() && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if !expiredCalled.Load() {
		t.Fatal("expected OnExpire callback to fire for --ttl-action shutdown")
	}

	// 3. --idle-timeout reset by POST /keepalive, then expires when idle
	_, tsIdle, _, _ := newTestEnv(t, func(c *config.Config) {
		c.TTL = 10 * time.Second
		c.IdleTimeout = 150 * time.Millisecond
		c.TTLAction = config.TTLActionReject
	})
	time.Sleep(90 * time.Millisecond)
	r, _ = doReq(t, tsIdle, "POST", "/keepalive", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("POST /keepalive expected 200, got %d", r.StatusCode)
	}
	time.Sleep(90 * time.Millisecond)
	// Still alive because keepalive reset idle timer!
	r, _ = doReq(t, tsIdle, "GET", "/health", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected alive after keepalive reset, got %d", r.StatusCode)
	}
	time.Sleep(180 * time.Millisecond)
	r, _ = doReq(t, tsIdle, "GET", "/health", nil, authHeaders(nil))
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected idle expiry 401, got %d", r.StatusCode)
	}

	// 4. Live token rotation with grace period
	srvRot, tsRot, _, _ := newTestEnv(t, nil)
	newTok, err := srvRot.RotateToken(120 * time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	// Both old and new tokens accepted during grace window
	r, _ = doReq(t, tsRot, "GET", "/health", nil, map[string]string{"Authorization": "Bearer " + testToken})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("old token should work during grace window, got %d", r.StatusCode)
	}
	r, _ = doReq(t, tsRot, "GET", "/health", nil, map[string]string{"Authorization": "Bearer " + newTok})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("new token should work immediately, got %d", r.StatusCode)
	}
	time.Sleep(150 * time.Millisecond)
	// Old token rejected after grace window, new token still works
	r, _ = doReq(t, tsRot, "GET", "/health", nil, map[string]string{"Authorization": "Bearer " + testToken})
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old token should fail after grace window, got %d", r.StatusCode)
	}
	r, _ = doReq(t, tsRot, "GET", "/health", nil, map[string]string{"Authorization": "Bearer " + newTok})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("new token should remain valid, got %d", r.StatusCode)
	}
}

// AC-SYN-03, AC-SYN-04, AC-INT-06, AC-CLI-06, AC-CLI-07:
// Archive pull (json/tar.gz/globs/ignore_missing), preconditions, dry_run, gzip bomb 413, read-only mode, gzip encoding.
func TestArchivePullPreconditionsGzipBombAndReadOnly(t *testing.T) {
	_, ts, root, _ := newTestEnv(t, func(c *config.Config) {
		c.MaxArchiveSize = 4096 // small cap to test gzip bomb deterministically
	})
	_ = os.MkdirAll(filepath.Join(root, "pkg"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "pkg/a.go"), []byte("package pkg\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "pkg/b.go"), []byte("package pkg // b\n"), 0o644)

	// POST /archive/pull?format=json&ignore_missing=true with globs + missing path
	pullBody := `{"paths":["pkg/a.go","missing.go"],"globs":["pkg/*.go"]}`
	r, body := doReq(t, ts, "POST", "/archive/pull?format=json&ignore_missing=true", strings.NewReader(pullBody), authHeaders(nil))
	if r.StatusCode != http.StatusOK || r.Header.Get("X-Spiegel-Missing-Count") != "1" {
		t.Fatalf("archive/pull json failed: status=%d missing=%s body=%s", r.StatusCode, r.Header.Get("X-Spiegel-Missing-Count"), string(body))
	}
	if !strings.Contains(string(body), "package pkg // b") {
		t.Fatalf("archive/pull json missing glob match: %s", string(body))
	}

	// POST /archive/pull with text/plain body
	r, _ = doReq(t, ts, "POST", "/archive/pull", strings.NewReader("pkg/a.go\npkg/b.go\n"), authHeaders(map[string]string{"Content-Type": "text/plain"}))
	if r.StatusCode != http.StatusOK || r.Header.Get("X-Spiegel-File-Count") != "2" {
		t.Fatalf("archive/pull text/plain failed: status=%d count=%s", r.StatusCode, r.Header.Get("X-Spiegel-File-Count"))
	}

	// POST /archive with .spiegel-preconditions.json failing -> 412 with conflicts array
	badPre := makeTarGz(t, map[string]string{
		".spiegel-preconditions.json": `{"pkg/a.go":"` + strings.Repeat("f", 64) + `"}`,
		"pkg/a.go":                    "updated\n",
	}, nil)
	r, body = doReq(t, ts, "POST", "/archive?mode=merge", bytes.NewReader(badPre), authHeaders(nil))
	if r.StatusCode != http.StatusPreconditionFailed || !strings.Contains(string(body), `"conflicts"`) {
		t.Fatalf("expected 412 with conflicts array, got %d %s", r.StatusCode, string(body))
	}

	// POST /archive?dry_run=true predicts changes without mutating disk
	dryTar := makeTarGz(t, map[string]string{"pkg/new.go": "package pkg\n"}, nil)
	r, body = doReq(t, ts, "POST", "/archive?mode=merge&dry_run=true", bytes.NewReader(dryTar), authHeaders(nil))
	if r.StatusCode != http.StatusOK || !strings.Contains(string(body), `"applied":false`) {
		t.Fatalf("dry_run failed: %d %s", r.StatusCode, string(body))
	}
	if _, err := os.Stat(filepath.Join(root, "pkg/new.go")); !os.IsNotExist(err) {
		t.Fatal("dry_run wrote pkg/new.go to disk!")
	}

	// Gzip bomb (highly compressible zeros > MaxArchiveSize=4096) -> 413 PAYLOAD_TOO_LARGE
	bombTar := makeTarGz(t, map[string]string{"zeros.bin": strings.Repeat("\x00", 16384)}, nil)
	r, _ = doReq(t, ts, "POST", "/archive?mode=merge", bytes.NewReader(bombTar), authHeaders(nil))
	if r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("gzip bomb expected 413, got %d", r.StatusCode)
	}

	// GET /manifest?format=sha256 + Accept-Encoding: gzip + If-None-Match 304
	r, body = doReq(t, ts, "GET", "/manifest?format=sha256", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK || !strings.Contains(string(body), "  pkg/a.go\n") {
		t.Fatalf("manifest sha256 format failed: %d %s", r.StatusCode, string(body))
	}
	etag := r.Header.Get("ETag")
	r, _ = doReq(t, ts, "GET", "/manifest?format=sha256", nil, authHeaders(map[string]string{"If-None-Match": etag}))
	if r.StatusCode != http.StatusNotModified {
		t.Fatalf("manifest If-None-Match expected 304, got %d", r.StatusCode)
	}

	// Verify gzip response compression when Accept-Encoding: gzip is sent on /help
	req, _ := http.NewRequestWithContext(t.Context(), "GET", ts.URL+"/help", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Accept-Encoding", "gzip")
	rawClient := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected Content-Encoding: gzip on /help, got %q", resp.Header.Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	gunzipped, _ := io.ReadAll(gr)
	_ = gr.Close()
	if !strings.Contains(string(gunzipped), "spiegel") {
		t.Fatal("decompressed /help missing spiegel banner")
	}

	// AC-CLI-07: --mode read-only allows reads and rejects all writes with 403 READ_ONLY
	_, roTS, roRoot, _ := newTestEnv(t, func(c *config.Config) {
		c.Mode = config.ModeReadOnly
	})
	_ = os.WriteFile(filepath.Join(roRoot, "r.txt"), []byte("read"), 0o644)
	r, _ = doReq(t, roTS, "GET", "/files/r.txt", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("read-only GET expected 200, got %d", r.StatusCode)
	}
	for _, mut := range [][2]string{
		{"PUT", "/files/r.txt"}, {"DELETE", "/files/r.txt"},
		{"POST", "/move"}, {"POST", "/archive"}, {"POST", "/patch"},
	} {
		r, _ = doReq(t, roTS, mut[0], mut[1], strings.NewReader(`{"from":"r.txt","to":"x.txt"}`), authHeaders(nil))
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("read-only %s %s expected 403, got %d", mut[0], mut[1], r.StatusCode)
		}
	}
}

// AC-QOL-12 & GET /diff: Git integration (--require-clean-git, --git-checkpoint, ignored-filtered /diff).
func TestGitDiffRequireCleanAndCheckpoint(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	home := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init")
	_ = os.WriteFile(filepath.Join(root, "app.go"), []byte("package main\nfunc main() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, ".env"), []byte("SECRET=1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".env\n"), 0o644)
	runGit("add", "app.go", ".gitignore")
	runGit("commit", "-m", "init")

	// Dirty tracked file blocks startup when --require-clean-git is enabled
	_ = os.WriteFile(filepath.Join(root, "app.go"), []byte("package main\n// dirty\n"), 0o644)
	badCfg := config.DefaultConfig()
	badCfg.Home, badCfg.Root, badCfg.Token, badCfg.RequireCleanGit, badCfg.LogLevel = home, root, testToken, true, "error"
	_ = badCfg.Validate()
	if _, err := server.New(badCfg, nil); err == nil {
		t.Fatal("expected --require-clean-git to reject dirty git tree in direct mode")
	}

	// Clean tree starts with --git-checkpoint; GET /diff hides .env
	runGit("checkout", "--", "app.go")
	srv, ts, _, _ := newTestEnv(t, func(c *config.Config) {
		c.Root = root
		c.GitCheckpoint = true
		c.RequireCleanGit = true
	})

	// Modify app.go via POST /patch -> triggers git checkpoint recorded in txlog
	p := "--- a/app.go\n+++ b/app.go\n@@ -1,2 +1,2 @@\n package main\n-func main() {}\n+func main() { println(\"hi\") }\n"
	r, _ := doReq(t, ts, "POST", "/patch", strings.NewReader(p), authHeaders(map[string]string{"Content-Type": "text/x-diff"}))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("POST /patch failed: %d", r.StatusCode)
	}

	// GET /diff shows app.go change and never leaks .env
	r, body := doReq(t, ts, "GET", "/diff", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK || !strings.Contains(string(body), "println") || strings.Contains(string(body), "SECRET=1") {
		t.Fatalf("GET /diff unexpected: %d %s", r.StatusCode, string(body))
	}

	// Verify txlog recorded transaction
	txs, _ := txlog.ReadHistory(srv.HomeDir, srv.SessionID, 5)
	if len(txs) == 0 {
		t.Fatal("expected patch transaction in txlog")
	}
}

// AC-QOL-01, AC-QOL-04, AC-QOL-10: Control socket, ListSessions, live HTTP SSE /events, /tree?sort=mtime&limit=.
func TestControlSocketLiveSSEAndTreeSort(t *testing.T) {
	shortHome, err := os.MkdirTemp("/tmp", "spg-*")
	if err != nil { t.Fatal(err) }
	t.Cleanup(func() { _ = os.RemoveAll(shortHome) })
	srv, ts, root, _ := newTestEnv(t, func(c *config.Config) { c.Home = shortHome })

	// Start control socket
	var stopped atomic.Bool
	if err := srv.StartControlSocket("127.0.0.1:0", 0, func() { stopped.Store(true) }); err != nil {
		t.Fatal(err)
	}
	sessions, err := server.ListSessions(srv.HomeDir)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessions expected 1 active session, got %d err=%v", len(sessions), err)
	}
	sock := sessions[0].SocketPath

	// Control socket: pause -> HTTP 503, resume -> HTTP 200, extend, stats, stop
	if _, code, err := server.CallControlSocket(sock, "POST", "/pause", nil); err != nil || code != 200 {
		t.Fatalf("control /pause failed: %d %v", code, err)
	}
	r, _ := doReq(t, ts, "GET", "/manifest", nil, authHeaders(nil))
	if r.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("paused /manifest expected 503, got %d", r.StatusCode)
	}
	r, _ = doReq(t, ts, "GET", "/health", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("paused /health should still return 200, got %d", r.StatusCode)
	}
	if _, code, err := server.CallControlSocket(sock, "POST", "/resume", nil); err != nil || code != 200 {
		t.Fatalf("control /resume failed: %d %v", code, err)
	}
	if _, code, err := server.CallControlSocket(sock, "POST", "/extend", []byte(`{"duration":"+1h"}`)); err != nil || code != 200 {
		t.Fatalf("control /extend failed: %d %v", code, err)
	}
	statsBytes, code, err := server.CallControlSocket(sock, "GET", "/stats", nil)
	if err != nil || code != 200 || !strings.Contains(string(statsBytes), srv.SessionID) {
		t.Fatalf("control /stats failed: %d %s %v", code, string(statsBytes), err)
	}

	// AC-QOL-10: /tree?sort=mtime&limit=2 returns 2 newest files in descending mtime order
	now := time.Now()
	for i := range 4 {
		fp := filepath.Join(root, fmt.Sprintf("t%d.txt", i))
		_ = os.WriteFile(fp, []byte("x"), 0o644)
		mt := now.Add(time.Duration(i-4) * time.Minute)
		_ = os.Chtimes(fp, mt, mt)
	}
	r, body := doReq(t, ts, "GET", "/tree?sort=mtime&limit=2", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("/tree failed: %d", r.StatusCode)
	}
	var tr struct {
		Entries []struct{ Path string } `json:"entries"`
	}
	_ = json.Unmarshal(body, &tr)
	if len(tr.Entries) != 2 || tr.Entries[0].Path != "t3.txt" || tr.Entries[1].Path != "t2.txt" {
		t.Fatalf("/tree?sort=mtime&limit=2 wrong order: %+v", tr.Entries)
	}

	// Live HTTP SSE /events stream receives change frame when PUT commits
	sseReq, _ := http.NewRequestWithContext(t.Context(), "GET", ts.URL+"/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+testToken)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	// Trigger a PUT while SSE is connected
	_, _ = doReq(t, ts, "PUT", "/files/live.txt", strings.NewReader("sse"), authHeaders(nil))

	lineCh := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			lineCh <- sc.Text()
		}
	}()
	sawChange := false
	timeout := time.After(2 * time.Second)
	for !sawChange {
		select {
		case line := <-lineCh:
			if strings.Contains(line, "live.txt") {
				sawChange = true
			}
		case <-timeout:
			t.Fatal("timed out waiting for SSE live.txt change event")
		}
	}

	// Control /stop invokes onStop
	_, _, _ = server.CallControlSocket(sock, "POST", "/stop", nil)
	time.Sleep(100 * time.Millisecond)
	if !stopped.Load() {
		t.Fatal("expected control /stop to trigger onStop")
	}
}
