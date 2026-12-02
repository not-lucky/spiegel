package tui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/server"
	"github.com/spiegel-sync/spiegel/internal/stage"
	"github.com/spiegel-sync/spiegel/internal/txlog"
)

func keyRune(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}

func TestFormatHelpersAndSparkline(t *testing.T) {
	if got := formatBytes(0); got != "0B" {
		t.Fatalf("formatBytes(0) = %q", got)
	}
	if got := formatBytes(1536); got != "1.5KB" {
		t.Fatalf("formatBytes(1536) = %q", got)
	}
	if got := formatBytes(4518628); got != "4.3MB" {
		t.Fatalf("formatBytes(4518628) = %q", got)
	}
	if got := formatDuration(45); got != "45s" {
		t.Fatalf("formatDuration(45) = %q", got)
	}
	if got := formatDuration(125); got != "2m05s" {
		t.Fatalf("formatDuration(125) = %q", got)
	}
	if got := formatDuration(28791); got != "7h59m" {
		t.Fatalf("formatDuration(28791) = %q", got)
	}
	if got := trunc("abcdef", 4); got != "abc…" {
		t.Fatalf("trunc = %q", got)
	}

	// Sparkline rendering
	if got := renderSparkline(nil, 6); got != "▁▁▁▁▁▁" {
		t.Fatalf("empty sparkline = %q", got)
	}
	sp := renderSparkline([]int{0, 1, 5, 10}, 4)
	if len([]rune(sp)) != 4 || !strings.HasSuffix(sp, "█") || !strings.HasPrefix(sp, "▁") {
		t.Fatalf("unexpected sparkline: %q", sp)
	}

	// Visible window clamping
	s, e := visibleWindow(0, 20, 5)
	if s != 0 || e != 5 {
		t.Fatalf("visibleWindow(0,20,5) = (%d,%d)", s, e)
	}
	s, e = visibleWindow(19, 20, 5)
	if s != 15 || e != 20 {
		t.Fatalf("visibleWindow(19,20,5) = (%d,%d)", s, e)
	}

	// Diff line styling
	for _, line := range []string{"+++ b/a.go", "--- a/a.go", "@@ -1 +1 @@", "+added", "-removed", " context"} {
		if styleDiffLine(line) == "" {
			t.Fatalf("styleDiffLine returned empty for %q", line)
		}
	}
}

func TestRenderTTLBarDynamicScale(t *testing.T) {
	bar := renderTTLBar(14400, 28800)
	if !strings.Contains(bar, "4h00m") {
		t.Fatalf("expected 4h00m in bar: %q", bar)
	}
	if got := strings.Count(bar, "█"); got != 8 {
		t.Fatalf("expected 8 filled blocks for 50%% TTL, got %d in %q", got, bar)
	}
	if unlim := renderTTLBar(0, 0); !strings.Contains(unlim, "unlimited") {
		t.Fatalf("expected unlimited bar, got %q", unlim)
	}
}

func TestBubbleTeaModelViewsSearchInspectAndFreeze(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.width = 110
	m.height = 28
	m.stats = server.StatsSnapshot{
		SessionID:        "s_test_1234",
		ProjectName:      "spiegel",
		RootDir:          "/tmp/spiegel",
		Mode:             "direct",
		PublicURL:        "https://demo.ts.net",
		UptimeSeconds:    95,
		TTLRemaining:     3600,
		TTLTotal:         7200,
		RequestsTotal:    3,
		Cache304:         1,
		ErrorsTotal:      1,
		AvgLatencyMs:     6,
		HashCacheHits:    9,
		HashCacheMisses:  1,
		HashCacheEntries: 10,
		BytesIn:          2048,
		BytesOut:         1048576,
		ActiveClients:    []string{"100.64.0.1"},
		ReqSparkline:     []int{0, 1, 2, 3},
		Recent: []server.ActivityItem{
			{Timestamp: "2026-12-02T09:00:01Z", Method: "GET", Path: "/manifest", Status: 304, Duration: 4, ClientIP: "100.64.0.1"},
			{Timestamp: "2026-12-02T09:00:02Z", Method: "PUT", Path: "/files/main.go", Status: 200, Duration: 12, BytesIn: 2048, TxID: "tx_abc", ClientIP: "100.64.0.1"},
			{Timestamp: "2026-12-02T09:00:03Z", Method: "GET", Path: "/files/missing", Status: 404, Duration: 2, ClientIP: "100.64.0.1"},
		},
	}
	m.staged = []stage.TaskMeta{
		{TaskID: "feat-1", Operations: map[string]stage.StagedOp{"a.go": {Op: "put"}}, UpdatedAt: "2026-12-02T09:00:00Z"},
	}
	m.history = []txlog.Transaction{
		{TxID: "tx_abc", Timestamp: "2026-12-02T09:00:02Z", Method: "PUT", Ops: []txlog.OpRecord{{Op: "put", Path: "main.go"}}},
	}

	view := m.View()
	for _, want := range []string{"spiegel", "https://demo.ts.net", "ACTIVE", "1.0MB", "/files/main.go", "/manifest", "90%"} {
		if !strings.Contains(view, want) {
			t.Fatalf("activity view missing %q", want)
		}
	}

	// Live search mode: press '/', type "main", press Enter
	var cur tea.Model = m
	cur, _ = cur.(model).Update(keyRune('/'))
	for _, r := range "main" {
		cur, _ = cur.(model).Update(keyRune(r))
	}
	cur, _ = cur.(model).Update(tea.KeyMsg{Type: tea.KeyEnter})
	sView := cur.(model).View()
	if !strings.Contains(sView, "/files/main.go") || strings.Contains(sView, "/files/missing") {
		t.Fatalf("live search did not isolate main.go")
	}
	// Clear search with Esc
	cur, _ = cur.(model).Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cur.(model).searchQuery != "" {
		t.Fatalf("expected Esc to clear search query")
	}

	// Toggle detail inspector drawer with Enter
	cur, _ = cur.(model).Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(cur.(model).View(), "Detail:") {
		t.Fatalf("Enter did not open activity detail drawer")
	}
	cur, _ = cur.(model).Update(tea.KeyMsg{Type: tea.KeyEsc})

	// Freeze feed with Space
	cur, _ = cur.(model).Update(keyRune(' '))
	if !strings.Contains(cur.(model).View(), "FROZEN") {
		t.Fatalf("Space did not show FROZEN badge")
	}
	cur, _ = cur.(model).Update(keyRune(' '))

	// Cycle filter: ALL -> WRITES -> ERRORS -> 304
	cur, _ = cur.(model).Update(keyRune('f'))
	cur, _ = cur.(model).Update(keyRune('f'))
	errView := cur.(model).View()
	if !strings.Contains(errView, "/files/missing") || strings.Contains(errView, "/files/main.go") {
		t.Fatalf("errors filter did not isolate 404 request")
	}
	cur, _ = cur.(model).Update(keyRune('f'))
	if !strings.Contains(cur.(model).View(), "/manifest") {
		t.Fatalf("304 filter did not isolate /manifest")
	}

	// Tab 2: Staged
	cur, _ = cur.(model).Update(keyRune('2'))
	if !strings.Contains(cur.(model).View(), "feat-1") {
		t.Fatalf("staged tab missing feat-1")
	}

	// Tab 3: History + detail drawer
	cur, _ = cur.(model).Update(keyRune('3'))
	if !strings.Contains(cur.(model).View(), "tx_abc") {
		t.Fatalf("history tab missing tx_abc")
	}
	cur, _ = cur.(model).Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(cur.(model).View(), "put:main.go") {
		t.Fatalf("history detail drawer missing op")
	}

	// Tab 4: Info
	cur, _ = cur.(model).Update(keyRune('4'))
	infoView := cur.(model).View()
	if !strings.Contains(infoView, "100.64.0.1") || !strings.Contains(infoView, "s_test_1234") || !strings.Contains(infoView, "Hash Cache:") {
		t.Fatalf("info tab missing client IP, session ID, or hash cache")
	}

	// Narrow terminal responsive rendering
	cur, _ = cur.(model).Update(tea.WindowSizeMsg{Width: 54, Height: 18})
	if cur.(model).View() == "" {
		t.Fatal("narrow view returned empty")
	}

	// Help overlay
	cur, _ = cur.(model).Update(keyRune('?'))
	if !strings.Contains(cur.(model).View(), "Keyboard Shortcuts") {
		t.Fatalf("help overlay missing title")
	}
}

func TestTUIWithLiveServerStageDiffApplyAndPause(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "demo.txt"), []byte("before\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.Home = home
	cfg.Root = root
	cfg.Mode = config.ModeStage
	cfg.Token = "0123456789abcdef0123456789abcdef0123456789ab"
	cfg.TTL = time.Hour
	cfg.LogLevel = "error"
	_ = cfg.Validate()

	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.DrainAndClose()

	// Stage a write via real HTTP PUT with X-Spiegel-Task-Id
	req := httptest.NewRequest(http.MethodPut, "/files/demo.txt", strings.NewReader("after\n"))
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("X-Spiegel-Task-Id", "tui-task")
	rw := httptest.NewRecorder()
	srv.ServeHTTP(rw, req)
	if rw.Code != 200 {
		t.Fatalf("stage PUT failed: %d %s", rw.Code, rw.Body.String())
	}

	m := newModel(srv, nil, nil)
	var cur tea.Model = m

	// Pause & Resume via 'p'
	cur, _ = cur.(model).Update(keyRune('p'))
	if !cur.(model).stats.Paused {
		t.Fatal("expected 'p' to pause server")
	}
	cur, _ = cur.(model).Update(keyRune('p'))
	if cur.(model).stats.Paused {
		t.Fatal("expected second 'p' to resume server")
	}

	// Extend TTL +4h via 'E'
	cur, _ = cur.(model).Update(keyRune('E'))
	if !strings.Contains(cur.(model).statusMsg, "+4h") {
		t.Fatalf("expected +4h status toast, got %q", cur.(model).statusMsg)
	}

	// Switch to Staged tab, inspect diff via Enter, apply via 'a' + 'y'
	cur, _ = cur.(model).Update(keyRune('2'))
	cur, _ = cur.(model).Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(cur.(model).View(), "+after") {
		t.Fatalf("expected staged diff preview with +after")
	}
	cur, _ = cur.(model).Update(keyRune('a'))
	cur, _ = cur.(model).Update(keyRune('y'))
	if got, _ := os.ReadFile(filepath.Join(root, "demo.txt")); string(got) != "after\n" {
		t.Fatalf("TUI staged apply did not write demo.txt: %q", string(got))
	}
}
