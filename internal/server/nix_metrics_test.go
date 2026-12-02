package server_test

import (
	"bytes"
	"encoding/json"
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

func TestServerTelemetryWritesAndP95AndWebInspectorFeatures(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644)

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

	// Issue a GET and a PUT write request
	reqGet := httptest.NewRequest(http.MethodGet, "/health", nil)
	reqGet.Header.Set("Authorization", "Bearer "+testToken)
	recGet := httptest.NewRecorder()
	srv.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /health = %d", recGet.Code)
	}
	var health map[string]any
	if err := json.Unmarshal(recGet.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if health["install_nix_sha256"] == "" {
		t.Fatal("expected install_nix_sha256 in /health")
	}

	reqPut := httptest.NewRequest(http.MethodPut, "/files/new.txt", bytes.NewBufferString("world\n"))
	reqPut.Header.Set("Authorization", "Bearer "+testToken)
	recPut := httptest.NewRecorder()
	srv.ServeHTTP(recPut, reqPut)
	if recPut.Code != http.StatusCreated && recPut.Code != http.StatusOK {
		t.Fatalf("PUT /files/new.txt = %d: %s", recPut.Code, recPut.Body.String())
	}

	st := srv.Stats()
	if st.RequestsTotal < 2 {
		t.Fatalf("expected >= 2 requests, got %d", st.RequestsTotal)
	}
	if st.WritesTotal != 1 {
		t.Fatalf("expected WritesTotal == 1, got %d", st.WritesTotal)
	}
	if st.P95LatencyMs < 0 {
		t.Fatalf("unexpected negative P95LatencyMs: %d", st.P95LatencyMs)
	}

	// Verify upgraded Web Inspector HTML features
	rec := server.SessionRecord{
		SessionID: srv.SessionID,
		Project:   "demo",
		RootDir:   root,
		Mode:      "direct",
	}
	ui := server.NewLocalWebUIHandler(home, rec)
	uiReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9999/", nil)
	uiRec := httptest.NewRecorder()
	ui.ServeHTTP(uiRec, uiReq)
	if uiRec.Code != http.StatusOK {
		t.Fatalf("Web UI status = %d", uiRec.Code)
	}
	body := uiRec.Body.String()
	for _, want := range []string{"toggleTheme()", "exportActivity('csv')", "chkWithNix", "actDrawer", "offlineBanner", "openModal("} {
		if !strings.Contains(body, want) {
			t.Fatalf("Web Inspector HTML missing %q", want)
		}
	}
}

func BenchmarkTreeWalk(b *testing.B) {
	home := b.TempDir()
	root := b.TempDir()
	for i := range 80 {
		dir := filepath.Join(root, "pkg", string(rune('a'+(i%8))))
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "file_"+string(rune('0'+(i%10)))+".go"), []byte("package p\n"), 0o644)
	}
	cfg := config.DefaultConfig()
	cfg.Home = home
	cfg.Root = root
	cfg.Token = testToken
	cfg.LogLevel = "error"
	_ = cfg.Validate()
	srv, err := server.New(cfg, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer srv.DrainAndClose()

	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/tree?sort=mtime", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}
