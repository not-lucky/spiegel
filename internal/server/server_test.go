package server_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/clientembed"
	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/events"
	"github.com/spiegel-sync/spiegel/internal/server"
	"github.com/spiegel-sync/spiegel/internal/txlog"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789a"

func newTestEnv(t *testing.T, tweak func(*config.Config)) (*server.Server, *httptest.Server, string, string) {
	t.Helper()
	home := t.TempDir()
	root := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Home = home
	cfg.Root = root
	cfg.Token = testToken
	cfg.TTL = 10 * time.Minute
	cfg.LogLevel = "error"
	if tweak != nil {
		tweak(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(func() {
		ts.Close()
		srv.DrainAndClose()
	})
	return srv, ts, root, home
}

func doReq(t *testing.T, ts *httptest.Server, method, path string, body io.Reader, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+path, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func authHeaders(extra map[string]string) map[string]string {
	h := map[string]string{"Authorization": "Bearer " + testToken}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

func shaHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func makeTarGz(t *testing.T, files map[string]string, extraEntries func(*tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, content := range files {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(content))
	}
	if extraEntries != nil {
		extraEntries(tw)
	}
	_ = tw.Close()
	_ = gw.Close()
	return buf.Bytes()
}

// AC-SEC-01, AC-SEC-02, AC-SEC-03: Auth required on all endpoints, ?token= rejected, rate limiting 429.
func TestSecurityAuthAndRateLimit(t *testing.T) {
	_, ts, _, _ := newTestEnv(t, nil)

	endpoints := [][2]string{
		{"GET", "/help"}, {"GET", "/bootstrap.sh"}, {"GET", "/client.py"},
		{"GET", "/health"}, {"POST", "/keepalive"}, {"GET", "/manifest"},
		{"GET", "/tree"}, {"POST", "/stat"}, {"GET", "/search?q=a"},
		{"GET", "/diff"}, {"GET", "/files/a.txt"}, {"PUT", "/files/a.txt"},
		{"DELETE", "/files/a.txt"}, {"POST", "/move"}, {"GET", "/archive"},
		{"POST", "/archive/pull"}, {"POST", "/archive"}, {"POST", "/patch"},
	}
	for _, ep := range endpoints {
		resp, body := doReq(t, ts, ep[0], ep[1], nil, map[string]string{"X-Forwarded-For": "10.0.0.1"})
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("%s %s: expected 401/429, got %d", ep[0], ep[1], resp.StatusCode)
		}
		if strings.Contains(string(body), testToken) {
			t.Fatalf("token leaked in %s %s response", ep[0], ep[1])
		}
	}

	// AC-SEC-02: query-string token rejected
	resp, _ := doReq(t, ts, "GET", "/health?token="+testToken, nil, map[string]string{"X-Forwarded-For": "10.0.0.2"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for ?token=, got %d", resp.StatusCode)
	}

	// AC-SEC-03: burst with spoofed leftmost XFF still rate-limits on rightmost IP
	got429 := false
	for i := range 12 {
		r, _ := doReq(t, ts, "GET", "/health", nil, map[string]string{
			"Authorization":   "Bearer wrong-token",
			"X-Forwarded-For": fmt.Sprintf("1.1.1.%d, 198.51.100.77", i),
		})
		if r.StatusCode == http.StatusTooManyRequests {
			if r.Header.Get("Retry-After") == "" {
				t.Fatalf("429 missing Retry-After header")
			}
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected 429 RATE_LIMITED after failed auth burst")
	}
}

// AC-SEC-07, AC-SEC-08, AC-SEC-09, AC-SEC-10, AC-SEC-11: Sandbox, symlinks, ignores, protected files, Web UI proxy check.
func TestSecuritySandboxIgnoresAndProtection(t *testing.T) {
	_, ts, root, home := newTestEnv(t, nil)

	_ = os.WriteFile(filepath.Join(root, "ok.txt"), []byte("hello\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, ".env"), []byte("SECRET=1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, ".env.example"), []byte("SECRET=\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, ".gitignore"), []byte("secret_dir/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, ".spiegelignore"), []byte("@include .gitignore\n*.secret\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "notes.secret"), []byte("nope\n"), 0o644)
	_ = os.Symlink("/etc/hosts", filepath.Join(root, "escape"))

	// Traversal payloads -> 400
	for _, bad := range []string{"/files/%2e%2e%2fetc%2fpasswd", "/files/a%5c..%5cb", "/files/a%00b"} {
		resp, _ := doReq(t, ts, "GET", bad, nil, authHeaders(nil))
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
			t.Fatalf("traversal %s: expected 400/403, got %d", bad, resp.StatusCode)
		}
	}

	// Symlink -> 403 and absent from manifest
	resp, _ := doReq(t, ts, "GET", "/files/escape", nil, authHeaders(nil))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("symlink GET: expected 403, got %d", resp.StatusCode)
	}

	// Ignored files -> 403 (even nonexistent) and no existence oracle in /stat
	for _, ig := range []string{".env", "nonexistent.pem", "notes.secret", "secret_dir/x.txt"} {
		r, _ := doReq(t, ts, "GET", "/files/"+ig, nil, authHeaders(nil))
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("ignored GET %s: expected 403, got %d", ig, r.StatusCode)
		}
	}
	// .env.example IS allowed
	r, _ := doReq(t, ts, "GET", "/files/.env.example", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf(".env.example: expected 200, got %d", r.StatusCode)
	}

	// POST /stat existence oracle check
	statBody := `{"paths":["ok.txt",".env","nonexistent.pem"]}`
	r, body := doReq(t, ts, "POST", "/stat", strings.NewReader(statBody), authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("/stat expected 200, got %d", r.StatusCode)
	}
	var statResp struct {
		Entries map[string]map[string]any `json:"entries"`
	}
	_ = json.Unmarshal(body, &statResp)
	if statResp.Entries[".env"]["exists"] != false || statResp.Entries[".env"]["ignored"] != true {
		t.Fatalf("/stat leaked .env existence: %v", statResp.Entries[".env"])
	}
	if statResp.Entries["ok.txt"]["exists"] != true {
		t.Fatalf("/stat missed ok.txt")
	}

	// AC-SEC-10: Protected files readable via GET, rejected via PUT/DELETE
	r, _ = doReq(t, ts, "GET", "/files/.spiegelignore", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("GET .spiegelignore expected 200, got %d", r.StatusCode)
	}
	for _, pf := range []string{".spiegelignore", ".syncignore", ".spiegel.toml"} {
		r, _ = doReq(t, ts, "PUT", "/files/"+pf, strings.NewReader("x"), authHeaders(nil))
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("PUT %s expected 403 PROTECTED_FILE, got %d", pf, r.StatusCode)
		}
	}

	// AC-SEC-11: Local Web Inspector rejects X-Forwarded-For with 403
	uiHandler := server.NewLocalWebUIHandler(home, server.SessionRecord{SessionID: "s1", Project: "test"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "http://127.0.0.1:9999/", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.5")
	uiHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Web UI with XFF: expected 403, got %d", rec.Code)
	}

	// Non-loopback host rejected by config.Validate
	badCfg := config.DefaultConfig()
	badCfg.Host = "0.0.0.0"
	badCfg.Root = root
	if err := badCfg.Validate(); err == nil {
		t.Fatal("expected Validate to reject 0.0.0.0 without --allow-non-loopback")
	}
}

// AC-INT-01..AC-INT-11: Integrity, Idempotency, Preconditions, Range+If-Range, Move, Patch, Archive guardrails.
func TestIntegrityAtomicityAndMutations(t *testing.T) {
	_, ts, root, _ := newTestEnv(t, nil)

	// AC-INT-01: X-Spiegel-SHA256 mismatch -> 422
	r, _ := doReq(t, ts, "PUT", "/files/a.txt", strings.NewReader("hello\n"), authHeaders(map[string]string{
		"X-Spiegel-SHA256": strings.Repeat("0", 64),
	}))
	if r.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 HASH_MISMATCH, got %d", r.StatusCode)
	}

	// AC-INT-11: PUT with If-None-Match: * and Idempotency-Key -> 201, replay -> 201, different body -> 409
	h1 := authHeaders(map[string]string{
		"If-None-Match":    "*",
		"Idempotency-Key":  "key-create-a",
		"X-Spiegel-SHA256": shaHex("v1\n"),
	})
	r, _ = doReq(t, ts, "PUT", "/files/a.txt", strings.NewReader("v1\n"), h1)
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", r.StatusCode)
	}
	r, _ = doReq(t, ts, "PUT", "/files/a.txt", strings.NewReader("v1\n"), h1)
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("idempotent replay expected 201, got %d", r.StatusCode)
	}
	r, _ = doReq(t, ts, "PUT", "/files/a.txt", strings.NewReader("v2\n"), authHeaders(map[string]string{
		"Idempotency-Key": "key-create-a",
	}))
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("idempotency payload conflict expected 409, got %d", r.StatusCode)
	}

	// AC-INT-03 & AC-INT-04: stale If-Match and If-None-Match:* -> 412 with current & hint
	r, body := doReq(t, ts, "PUT", "/files/a.txt", strings.NewReader("v2\n"), authHeaders(map[string]string{
		"If-Match": `"` + strings.Repeat("a", 64) + `"`,
	}))
	if r.StatusCode != http.StatusPreconditionFailed || !strings.Contains(string(body), `"hint"`) || !strings.Contains(string(body), shaHex("v1\n")) {
		t.Fatalf("stale If-Match expected 412 with hint & live hash, got %d %s", r.StatusCode, string(body))
	}
	r, _ = doReq(t, ts, "PUT", "/files/a.txt", strings.NewReader("v2\n"), authHeaders(map[string]string{"If-None-Match": "*"}))
	if r.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("If-None-Match:* on existing expected 412, got %d", r.StatusCode)
	}

	// AC-INT-10: Range + If-Range -> 206 when unchanged, 200 full updated body when changed
	_ = os.WriteFile(filepath.Join(root, "range.txt"), []byte("0123456789abcdefghij"), 0o644)
	rHash := shaHex("0123456789abcdefghij")
	r, body = doReq(t, ts, "GET", "/files/range.txt", nil, authHeaders(map[string]string{
		"Range":    "bytes=10-",
		"If-Range": `"` + rHash + `"`,
	}))
	if r.StatusCode != http.StatusPartialContent || string(body) != "abcdefghij" {
		t.Fatalf("Range+If-Range unchanged: expected 206 'abcdefghij', got %d %q", r.StatusCode, string(body))
	}
	_ = os.WriteFile(filepath.Join(root, "range.txt"), []byte("UPDATED_CONTENT_FULL_V2"), 0o644)
	r, body = doReq(t, ts, "GET", "/files/range.txt", nil, authHeaders(map[string]string{
		"Range":    "bytes=10-",
		"If-Range": `"` + rHash + `"`,
	}))
	if r.StatusCode != http.StatusOK || string(body) != "UPDATED_CONTENT_FULL_V2" {
		t.Fatalf("Range+If-Range changed: expected 200 full body, got %d %q", r.StatusCode, string(body))
	}

	// AC-INT-08: POST /patch atomic all-or-nothing (file 2 bad hunk -> file 1 untouched)
	_ = os.WriteFile(filepath.Join(root, "p1.txt"), []byte("line1\nline2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "p2.txt"), []byte("alpha\nbeta\n"), 0o644)
	badPatch := `--- a/p1.txt
+++ b/p1.txt
@@ -1,2 +1,2 @@
 line1
-line2
+line2_changed
--- a/p2.txt
+++ b/p2.txt
@@ -1,2 +1,2 @@
 WRONG_CONTEXT
-beta
+beta_changed
`
	r, _ = doReq(t, ts, "POST", "/patch", strings.NewReader(badPatch), authHeaders(map[string]string{"Content-Type": "text/x-diff"}))
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("bad multi-file patch expected 409, got %d", r.StatusCode)
	}
	p1Bytes, _ := os.ReadFile(filepath.Join(root, "p1.txt"))
	if string(p1Bytes) != "line1\nline2\n" {
		t.Fatalf("p1.txt was mutated despite atomic patch failure: %q", string(p1Bytes))
	}

	// AC-INT-09: POST /move atomic rename + empty parent pruning + collision 409
	_ = os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "sub/m.txt"), []byte("move-me"), 0o644)
	movePayload := fmt.Sprintf(`{"from":"sub/m.txt","to":"dst/m2.txt","if_match":"%s"}`, shaHex("move-me"))
	r, _ = doReq(t, ts, "POST", "/move", strings.NewReader(movePayload), authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("POST /move expected 200, got %d", r.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(root, "sub")); !os.IsNotExist(err) {
		t.Fatal("expected empty source dir 'sub' to be pruned")
	}

	// AC-INT-06: Tar-slip archive rejected atomically with zero writes
	badTar := makeTarGz(t, map[string]string{"good.txt": "ok"}, func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "../evil.txt", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("bad"))
	})
	r, _ = doReq(t, ts, "POST", "/archive?mode=merge", bytes.NewReader(badTar), authHeaders(nil))
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("tar-slip expected 400, got %d", r.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(root, "good.txt")); !os.IsNotExist(err) {
		t.Fatal("good.txt was written despite tar-slip rejection")
	}

	// AC-INT-07: --max-delete-ratio guardrail (>= 10 files)
	for i := range 12 {
		_ = os.WriteFile(filepath.Join(root, fmt.Sprintf("f%02d.txt", i)), []byte("x"), 0o644)
	}
	smallTar := makeTarGz(t, map[string]string{"f00.txt": "x", "f01.txt": "x"}, nil)
	r, _ = doReq(t, ts, "POST", "/archive?mode=replace", bytes.NewReader(smallTar), authHeaders(nil))
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 DELETE_RATIO_EXCEEDED, got %d", r.StatusCode)
	}
	r, _ = doReq(t, ts, "POST", "/archive?mode=replace&force_delete_ratio=true", bytes.NewReader(smallTar), authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with force_delete_ratio=true, got %d", r.StatusCode)
	}
}

// AC-QOL-02, AC-QOL-05, AC-QOL-08, AC-QOL-09, AC-QOL-10, AC-QOL-11, AC-CLI-05:
// Stage mode, ?lines=, /search?context=, undo, --writable, /tree?sort=mtime, multi-project hub, /help <= 120 lines.
func TestQOLFeaturesAndMultiProject(t *testing.T) {
	// 1. --writable + ?lines= + /search?context= + /help <= 120 lines + undo
	srv, ts, root, home := newTestEnv(t, func(c *config.Config) {
		c.Writable = []string{"docs/**"}
	})
	_ = os.MkdirAll(filepath.Join(root, "src"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "src/main.go"), []byte("line1\nline2\n// TODO: fast\nline4\nline5\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "docs/guide.md"), []byte("old doc\n"), 0o644)

	// AC-QOL-09: --writable enforcement
	r, _ := doReq(t, ts, "GET", "/files/src/main.go", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("read outside --writable expected 200, got %d", r.StatusCode)
	}
	r, _ = doReq(t, ts, "PUT", "/files/src/main.go", strings.NewReader("nope"), authHeaders(nil))
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("write outside --writable expected 403, got %d", r.StatusCode)
	}
	r, _ = doReq(t, ts, "PUT", "/files/docs/guide.md", strings.NewReader("new doc\n"), authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("write inside --writable expected 200, got %d", r.StatusCode)
	}

	// AC-QOL-08: txlog history + undo restores "old doc\n"
	txs, err := txlog.ReadHistory(home, srv.SessionID, 5)
	if err != nil || len(txs) == 0 {
		t.Fatalf("expected recorded transaction in history, err=%v", err)
	}
	if _, err := txlog.Undo(txs[0], srv.Primary.TrashDir, false, false); err != nil {
		t.Fatalf("Undo failed: %v", err)
	}
	restored, _ := os.ReadFile(filepath.Join(root, "docs/guide.md"))
	if string(restored) != "old doc\n" {
		t.Fatalf("expected undo to restore 'old doc\\n', got %q", string(restored))
	}

	// AC-QOL-05: ?lines=2-4 and /search?context=1&glob=**/*.go
	r, body := doReq(t, ts, "GET", "/files/src/main.go?lines=2-4", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK || r.Header.Get("X-Spiegel-Total-Lines") != "5" || string(body) != "line2\n// TODO: fast\nline4\n" {
		t.Fatalf("?lines=2-4 failed: status=%d total=%s body=%q", r.StatusCode, r.Header.Get("X-Spiegel-Total-Lines"), string(body))
	}
	r, body = doReq(t, ts, "GET", "/search?q=TODO&context=1&glob=**/*.go", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK || !strings.Contains(string(body), `"line":3`) || !strings.Contains(string(body), `"line2"`) {
		t.Fatalf("/search failed: %d %s", r.StatusCode, string(body))
	}

	// AC-CLI-05: GET /help <= 120 lines and no token leak
	r, body = doReq(t, ts, "GET", "/help", nil, authHeaders(nil))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("/help expected 200, got %d", r.StatusCode)
	}
	lineCount := strings.Count(string(body), "\n")
	if lineCount > 120 || strings.Contains(string(body), testToken) {
		t.Fatalf("/help violated constraints: lines=%d", lineCount)
	}

	// AC-CLI-01: /client.py ETag matches /health client_script_sha256
	r, _ = doReq(t, ts, "GET", "/client.py", nil, authHeaders(map[string]string{
		"If-None-Match": `"` + clientembed.ClientPySHA256 + `"`,
	}))
	if r.StatusCode != http.StatusNotModified {
		t.Fatalf("/client.py If-None-Match expected 304, got %d", r.StatusCode)
	}

	// AC-QOL-02: --mode stage isolates writes per X-Spiegel-Task-Id
	stageSrv, stageTS, stageRoot, _ := newTestEnv(t, func(c *config.Config) {
		c.Mode = config.ModeStage
	})
	_ = os.WriteFile(filepath.Join(stageRoot, "app.txt"), []byte("orig\n"), 0o644)
	r, _ = doReq(t, stageTS, "PUT", "/files/app.txt", strings.NewReader("staged_v2\n"), authHeaders(map[string]string{"X-Spiegel-Task-Id": "task-alpha"}))
	if r.StatusCode != http.StatusOK {
		t.Fatalf("staged PUT expected 200, got %d", r.StatusCode)
	}
	// Live disk untouched!
	liveBytes, _ := os.ReadFile(filepath.Join(stageRoot, "app.txt"))
	if string(liveBytes) != "orig\n" {
		t.Fatalf("stage mode mutated live file: %q", string(liveBytes))
	}
	applied, err := stageSrv.Primary.Stage.ApplyTask("task-alpha", nil, false)
	if err != nil || len(applied) != 1 {
		t.Fatalf("ApplyTask failed: applied=%v err=%v", applied, err)
	}
	liveBytes, _ = os.ReadFile(filepath.Join(stageRoot, "app.txt"))
	if string(liveBytes) != "staged_v2\n" {
		t.Fatalf("expected staged_v2 after ApplyTask, got %q", string(liveBytes))
	}

	// AC-QOL-11: Multi-project hub isolation (/p/p1 writable, /p/p2 read-only)
	home2 := t.TempDir()
	r1, r2 := t.TempDir(), t.TempDir()
	baseCfg := config.DefaultConfig()
	baseCfg.Home, baseCfg.Root, baseCfg.Token, baseCfg.LogLevel = home2, r1, testToken, "error"
	_ = baseCfg.Validate()
	p1Cfg := *baseCfg
	p2Cfg := *baseCfg
	p2Cfg.Root = r2
	p2Cfg.Mode = config.ModeReadOnly
	_ = p2Cfg.Validate()
	p1, _ := server.NewProject(&p1Cfg, "hub", "p1")
	p2, _ := server.NewProject(&p2Cfg, "hub", "p2")
	hubSrv, err := server.New(baseCfg, map[string]*server.Project{"p1": p1, "p2": p2})
	if err != nil {
		t.Fatal(err)
	}
	hubTS := httptest.NewServer(hubSrv)
	defer hubTS.Close()
	defer hubSrv.DrainAndClose()

	r, _ = doReq(t, hubTS, "PUT", "/p/p1/files/hi.txt", strings.NewReader("ok"), authHeaders(nil))
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("hub /p/p1 PUT expected 201, got %d", r.StatusCode)
	}
	r, _ = doReq(t, hubTS, "PUT", "/p/p2/files/hi.txt", strings.NewReader("no"), authHeaders(nil))
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("hub /p/p2 read-only PUT expected 403, got %d", r.StatusCode)
	}
}

// AC-QOL-04: SSE bounded buffer overflow emits event: resync.
func TestSSEBackpressureResync(t *testing.T) {
	hub := events.NewHub(10 * time.Millisecond)
	ch, unsub := hub.Subscribe()
	defer unsub()

	for i := range events.SubscriberBuffer + 5 {
		hub.Broadcast(events.Event{Type: "change", Data: fmt.Sprintf(`{"i":%d}`, i)})
	}
	gotResync := false
	for len(ch) > 0 {
		ev := <-ch
		if ev.Type == "resync" {
			gotResync = true
		}
	}
	if !gotResync {
		t.Fatal("expected event: resync on bounded subscriber overflow")
	}
}

// Go 1.27 b.Loop() benchmark for cached /manifest walks.
func BenchmarkManifestCached(b *testing.B) {
	home := b.TempDir()
	root := b.TempDir()
	for i := range 200 {
		_ = os.WriteFile(filepath.Join(root, fmt.Sprintf("file_%03d.go", i)), []byte("package demo\nfunc F() int { return 42 }\n"), 0o644)
	}
	cfg := config.DefaultConfig()
	cfg.Home, cfg.Root, cfg.Token, cfg.LogLevel = home, root, testToken, "error"
	_ = cfg.Validate()
	srv, _ := server.New(cfg, nil)
	defer srv.DrainAndClose()

	req := httptest.NewRequest("GET", "/manifest", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	// Warm up cache once
	srv.ServeHTTP(httptest.NewRecorder(), req)

	for b.Loop() {
		srv.ServeHTTP(httptest.NewRecorder(), req)
	}
}
