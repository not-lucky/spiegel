package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/server"
)

func TestLocalWebUISecurityAndAPIs(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "hello.txt"), []byte("v1\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.Home = home
	cfg.Root = root
	cfg.Token = testToken
	cfg.TTL = 30 * time.Minute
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
		t.Fatalf("StartControlSocket: %v", err)
	}

	sessions, err := server.ListSessions(home)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessions expected 1 live session, got %d (err=%v)", len(sessions), err)
	}
	rec := sessions[0]

	// Generate some HTTP traffic so stats, sparkline, hash cache, and txlog are populated.
	doMainReq := func(method, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		rw := httptest.NewRecorder()
		srv.ServeHTTP(rw, req)
		return rw
	}
	if rw := doMainReq(http.MethodGet, "/manifest", nil); rw.Code != 200 {
		t.Fatalf("manifest 1 failed: %d", rw.Code)
	}
	if rw := doMainReq(http.MethodGet, "/manifest", nil); rw.Code != 200 {
		t.Fatalf("manifest 2 failed: %d", rw.Code)
	}
	if rw := doMainReq(http.MethodGet, "/files/missing.txt", nil); rw.Code != 404 {
		t.Fatalf("expected 404 for missing file, got %d", rw.Code)
	}
	if rw := doMainReq(http.MethodPut, "/files/hello.txt", []byte("v2\n")); rw.Code != 200 {
		t.Fatalf("PUT hello.txt failed: %d %s", rw.Code, rw.Body.String())
	}

	ui := server.NewLocalWebUIHandler(home, rec)
	doUI := func(method, path, host string, hdrs map[string]string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Host = host
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rw := httptest.NewRecorder()
		ui.ServeHTTP(rw, req)
		return rw
	}

	// 1. Security: reject X-Forwarded-For, Forwarded, and non-loopback Host
	if rw := doUI("GET", "/", "127.0.0.1:9999", map[string]string{"X-Forwarded-For": "1.2.3.4"}, nil); rw.Code != 403 {
		t.Fatalf("expected 403 for X-Forwarded-For, got %d", rw.Code)
	}
	if rw := doUI("GET", "/", "127.0.0.1:9999", map[string]string{"Forwarded": "for=1.2.3.4"}, nil); rw.Code != 403 {
		t.Fatalf("expected 403 for Forwarded, got %d", rw.Code)
	}
	if rw := doUI("GET", "/", "evil.example.com:80", nil, nil); rw.Code != 403 {
		t.Fatalf("expected 403 for non-loopback host, got %d", rw.Code)
	}

	// 2. HTML dashboard renders on loopback
	rw := doUI("GET", "/", "127.0.0.1:9999", nil, nil)
	if rw.Code != 200 || !strings.Contains(rw.Body.String(), "Copy Gemini Prompt") || !strings.Contains(rw.Body.String(), "sparkSvg") {
		t.Fatalf("unexpected Web UI HTML response (%d)", rw.Code)
	}

	// 3. /api/stats returns enriched telemetry (sparkline, hash cache hits, errors)
	rw = doUI("GET", "/api/stats", "localhost:9999", nil, nil)
	if rw.Code != 200 {
		t.Fatalf("/api/stats failed: %d", rw.Code)
	}
	var st server.StatsSnapshot
	if err := json.Unmarshal(rw.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if st.RequestsTotal < 4 || st.ErrorsTotal < 1 || st.HashCacheHits < 1 || len(st.ReqSparkline) != 24 {
		t.Fatalf("unexpected enriched stats: reqs=%d err=%d hcHits=%d sparkLen=%d",
			st.RequestsTotal, st.ErrorsTotal, st.HashCacheHits, len(st.ReqSparkline))
	}

	// 4. /api/prompt returns live token and URL
	rw = doUI("GET", "/api/prompt", "127.0.0.1:9999", nil, nil)
	if rw.Code != 200 || !strings.Contains(rw.Body.String(), testToken) {
		t.Fatalf("/api/prompt missing token (%d): %s", rw.Code, rw.Body.String())
	}

	// 5. /api/pause, /api/resume, /api/extend (custom 30m), /api/clear-activity, /api/rotate-token
	if rw := doUI("POST", "/api/pause", "127.0.0.1:9999", nil, nil); rw.Code != 200 || !strings.Contains(rw.Body.String(), `"paused":true`) {
		t.Fatalf("/api/pause failed: %d %s", rw.Code, rw.Body.String())
	}
	if rw := doUI("POST", "/api/resume", "127.0.0.1:9999", nil, nil); rw.Code != 200 || !strings.Contains(rw.Body.String(), `"paused":false`) {
		t.Fatalf("/api/resume failed: %d %s", rw.Code, rw.Body.String())
	}
	if rw := doUI("POST", "/api/extend", "127.0.0.1:9999", nil, []byte(`{"duration":"30m"}`)); rw.Code != 200 || !strings.Contains(rw.Body.String(), `"expires_at"`) {
		t.Fatalf("/api/extend 30m failed: %d %s", rw.Code, rw.Body.String())
	}
	if rw := doUI("POST", "/api/clear-activity", "127.0.0.1:9999", nil, nil); rw.Code != 200 {
		t.Fatalf("/api/clear-activity failed: %d", rw.Code)
	}
	if len(srv.Stats().Recent) != 0 {
		t.Fatalf("expected Recent cleared, got %d", len(srv.Stats().Recent))
	}
	if rw := doUI("POST", "/api/rotate-token", "127.0.0.1:9999", nil, nil); rw.Code != 200 || !strings.Contains(rw.Body.String(), `"token"`) {
		t.Fatalf("/api/rotate-token failed: %d %s", rw.Code, rw.Body.String())
	}

	// 6. /api/history & /api/undo rolls back hello.txt from v2 -> v1
	rw = doUI("GET", "/api/history", "127.0.0.1:9999", nil, nil)
	if rw.Code != 200 || !strings.Contains(rw.Body.String(), "hello.txt") {
		t.Fatalf("/api/history missing hello.txt (%d): %s", rw.Code, rw.Body.String())
	}
	rw = doUI("POST", "/api/undo", "127.0.0.1:9999", nil, []byte(`{}`))
	if rw.Code != 200 {
		t.Fatalf("/api/undo failed: %d %s", rw.Code, rw.Body.String())
	}
	if got, _ := os.ReadFile(filepath.Join(root, "hello.txt")); string(got) != "v1\n" {
		t.Fatalf("undo did not restore hello.txt to v1: %q", string(got))
	}
}

func TestLocalWebUIStagedWorkflow(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "app.go"), []byte("package app\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.Home = home
	cfg.Root = root
	cfg.Mode = config.ModeStage
	cfg.Token = testToken
	cfg.TTL = 10 * time.Minute
	cfg.LogLevel = "error"
	_ = cfg.Validate()

	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.DrainAndClose()
	if err := srv.StartControlSocket("127.0.0.1:8788", 8788, nil); err != nil {
		t.Fatal(err)
	}

	// Stage two tasks via HTTP PUT with X-Spiegel-Task-Id
	for _, tc := range []struct {
		id, content string
	}{
		{"task-apply", "package app\n// applied\n"},
		{"task-drop", "package app\n// discarded\n"},
	} {
		req := httptest.NewRequest(http.MethodPut, "/files/app.go", strings.NewReader(tc.content))
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("X-Spiegel-Task-Id", tc.id)
		rw := httptest.NewRecorder()
		srv.ServeHTTP(rw, req)
		if rw.Code != 200 {
			t.Fatalf("stage PUT %s failed: %d %s", tc.id, rw.Code, rw.Body.String())
		}
	}

	sessions, _ := server.ListSessions(home)
	ui := server.NewLocalWebUIHandler(home, sessions[0])
	call := func(method, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Host = "127.0.0.1:9999"
		rw := httptest.NewRecorder()
		ui.ServeHTTP(rw, req)
		return rw
	}

	// List staged tasks
	rw := call("GET", "/api/staged", nil)
	if rw.Code != 200 || !strings.Contains(rw.Body.String(), "task-apply") || !strings.Contains(rw.Body.String(), "task-drop") {
		t.Fatalf("/api/staged unexpected (%d): %s", rw.Code, rw.Body.String())
	}

	// Diff task-apply
	rw = call("GET", "/api/staged/task-apply/diff", nil)
	if rw.Code != 200 || !strings.Contains(rw.Body.String(), "+// applied") {
		t.Fatalf("/api/staged/task-apply/diff unexpected (%d): %s", rw.Code, rw.Body.String())
	}

	// Discard task-drop
	rw = call("POST", "/api/staged/task-drop/discard", nil)
	if rw.Code != 200 {
		t.Fatalf("discard failed: %d %s", rw.Code, rw.Body.String())
	}

	// Apply task-apply
	rw = call("POST", "/api/staged/task-apply/apply", []byte(`{}`))
	if rw.Code != 200 {
		t.Fatalf("apply failed: %d %s", rw.Code, rw.Body.String())
	}
	if got, _ := os.ReadFile(filepath.Join(root, "app.go")); !strings.Contains(string(got), "// applied") {
		t.Fatalf("staged apply did not write to root: %q", string(got))
	}

	// Invalid task ID rejected
	if rw := call("GET", "/api/staged/../bad/diff", nil); rw.Code != 400 {
		t.Fatalf("expected 400 for invalid task id, got %d", rw.Code)
	}
}

func TestControlSocketLongHomePathAndRichTelemetry(t *testing.T) {
	// Create a deliberately deep HomeDir (>96 bytes for socket path) to verify sun_path fallback.
	deepHome := filepath.Join(t.TempDir(), "very_long_directory_name_segment_one", "very_long_directory_name_segment_two", "spiegel_home")
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello world\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.Home = deepHome
	cfg.Root = root
	cfg.Token = "test-long-home-token-1234567890123456789012"
	cfg.TTL = 0
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.StartControlSocket("127.0.0.1:0", 0, nil); err != nil {
		t.Fatalf("StartControlSocket with deep home failed: %v", err)
	}
	sessions, err := server.ListSessions(deepHome)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessions failed: %+v err=%v", sessions, err)
	}
	sockPath := sessions[0].SocketPath
	if len(sockPath) > 96 {
		t.Fatalf("expected fallback socket path <= 96 bytes, got %d: %s", len(sockPath), sockPath)
	}

	// Fire >210 requests to verify recent ring cap (200), ClientStats, TopEndpoints, and P50/P95
	for i := range 215 {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		req.RemoteAddr = fmt.Sprintf("10.0.0.%d:12345", (i%3)+1)
		rw := httptest.NewRecorder()
		srv.ServeHTTP(rw, req)
		if rw.Code != http.StatusOK {
			t.Fatalf("health req %d failed: %d", i, rw.Code)
		}
	}

	data, code, err := server.CallControlSocket(sockPath, http.MethodGet, "/stats", nil)
	if err != nil || code != 200 {
		t.Fatalf("control socket /stats failed: code=%d err=%v", code, err)
	}
	var snap server.StatsSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if len(snap.Recent) != 200 {
		t.Fatalf("expected Recent capped at 200, got %d", len(snap.Recent))
	}
	if len(snap.ClientStats) != 3 {
		t.Fatalf("expected 3 client_stats entries, got %+v", snap.ClientStats)
	}
	if len(snap.TopEndpoints) == 0 || snap.TopEndpoints[0].Path != "/health" || snap.TopEndpoints[0].Count != 200 {
		t.Fatalf("unexpected top_endpoints: %+v", snap.TopEndpoints)
	}
	if snap.ReqPerSec <= 0 {
		t.Fatalf("expected positive req_per_sec, got %v", snap.ReqPerSec)
	}

	srv.DrainAndClose()
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected fallback socket %s to be removed on DrainAndClose", sockPath)
	}
}

func TestLocalWebUITrashAPIAndHTMLTabs(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	_ = config.EnsureHomeLayout(home)
	trashDir := filepath.Join(home, "trash", config.ProjectSlug(root))
	tsDir := filepath.Join(trashDir, "20261202T100000Z")
	_ = os.MkdirAll(filepath.Join(tsDir, "sub"), 0o700)
	_ = os.WriteFile(filepath.Join(tsDir, "sub", "deleted.txt"), []byte("restored content"), 0o644)

	rec := server.SessionRecord{
		SessionID: "s_trash_test",
		Project:   "demo",
		RootDir:   root,
		Mode:      "direct",
	}
	h := server.NewLocalWebUIHandler(home, rec)

	call := func(method, target string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewReader(body))
		req.Host = "127.0.0.1:9999"
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, req)
		return rw
	}

	// HTML contains new tabs & features
	rw := call(http.MethodGet, "/", nil)
	if rw.Code != 200 {
		t.Fatalf("GET / failed: %d", rw.Code)
	}
	htmlStr := rw.Body.String()
	for _, want := range []string{"5. Clients &amp; Endpoints", "6. Trash", "sortAct(", "toggleDensity()", "openHelpModal()"} {
		if !strings.Contains(htmlStr, want) {
			t.Fatalf("Web UI HTML missing %q", want)
		}
	}

	// GET /api/trash lists snapshot
	rw = call(http.MethodGet, "/api/trash", nil)
	if rw.Code != 200 {
		t.Fatalf("GET /api/trash failed: %d %s", rw.Code, rw.Body.String())
	}
	var items []struct {
		Timestamp string `json:"timestamp"`
		Path      string `json:"path"`
		Size      int64  `json:"size"`
	}
	if err := json.Unmarshal(rw.Body.Bytes(), &items); err != nil || len(items) != 1 || items[0].Path != "sub/deleted.txt" {
		t.Fatalf("unexpected trash list: %+v err=%v", items, err)
	}

	// POST /api/trash/restore restores file
	rw = call(http.MethodPost, "/api/trash/restore", []byte(`{"timestamp":"20261202T100000Z","path":"sub/deleted.txt"}`))
	if rw.Code != 200 {
		t.Fatalf("POST /api/trash/restore failed: %d %s", rw.Code, rw.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(root, "sub", "deleted.txt"))
	if err != nil || string(got) != "restored content" {
		t.Fatalf("restored file mismatch: %q err=%v", string(got), err)
	}

	// Reject traversal in restore
	rw = call(http.MethodPost, "/api/trash/restore", []byte(`{"timestamp":"../bad","path":"sub/deleted.txt"}`))
	if rw.Code != 400 {
		t.Fatalf("expected 400 for bad timestamp, got %d", rw.Code)
	}
}
