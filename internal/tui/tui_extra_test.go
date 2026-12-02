package tui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/server"
)

func TestTUINarrowLayoutAndNewShortcuts(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Home = home
	cfg.Root = root
	cfg.Token = "0123456789abcdef0123456789abcdef0123456789"
	cfg.TTL = 20 * time.Minute
	cfg.LogLevel = "error"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.DrainAndClose()

	// Seed activity
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	srv.ServeHTTP(httptest.NewRecorder(), req)

	m := newModel(srv, nil, nil)

	// Narrow terminal (< 84 cols) should render cleanly without panics
	next, _ := m.Update(tea.WindowSizeMsg{Width: 68, Height: 22})
	m = next.(model)
	view := m.View()
	if !strings.Contains(view, "TRAFFIC / CACHE") || !strings.Contains(view, "p95") {
		t.Fatalf("narrow view missing expected KPI or p95 header:\n%s", view)
	}
	if !strings.Contains(view, "[1/1]") {
		t.Fatalf("expected scroll position indicator [1/1] in tab bar:\n%s", view)
	}

	// [+] extends TTL by +30m
	beforeRem, _, _ := srv.TTLRemaining()
	next, _ = m.Update(keyRune('+'))
	m = next.(model)
	afterRem, _, _ := srv.TTLRemaining()
	if afterRem <= beforeRem+1500 {
		t.Fatalf("expected [+] to extend TTL by ~30m: before=%d after=%d", beforeRem, afterRem)
	}

	// Switch to 4:Info tab and verify Nix VM and Latency rows
	next, _ = m.Update(keyRune('4'))
	m = next.(model)
	infoView := m.View()
	for _, want := range []string{"Latency:", "Nix VM:", "spiegel nix ensure"} {
		if !strings.Contains(infoView, want) {
			t.Fatalf("Info tab missing %q:\n%s", want, infoView)
		}
	}

	// Latency styling thresholds
	if styleLatency(5) == "" || styleLatency(80) == "" || styleLatency(250) == "" {
		t.Fatal("styleLatency returned empty string")
	}
}

func TestTUITabAlwaysCyclesViewsEvenInMultiHub(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.stats.ProjectStats = []server.ProjectStat{
		{Name: "projA", Mode: "direct"},
		{Name: "projB", Mode: "stage"},
	}
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if m.tab != tabStaged || m.projIdx != 0 {
		t.Fatalf("expected Tab to switch to tabStaged without changing projIdx: tab=%d projIdx=%d", m.tab, m.projIdx)
	}
	next, _ = m.Update(keyRune(']'))
	m = next.(model)
	if m.projIdx != 1 {
		t.Fatalf("expected ] to switch projIdx to 1, got %d", m.projIdx)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	m = next.(model)
	if m.tab != tabActivity {
		t.Fatalf("expected Shift+Tab to return to tabActivity, got %d", m.tab)
	}
}

func TestTUISortThemesClientsTabAndNarrowLayout(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.stats = server.StatsSnapshot{
		SessionID:   "s_tui_qol",
		ProjectName: "demo",
		Mode:        "direct",
		PublicURL:   "https://demo.ts.net",
		ReqPerSec:   4.2,
		P50LatencyMs: 3,
		P95LatencyMs: 28,
		ClientStats: []server.ClientStat{
			{IP: "100.64.0.5", Requests: 42, BytesIn: 1024, BytesOut: 8192, LastSeen: "2026-12-02T10:15:00Z"},
		},
		TopEndpoints: []server.EndpointStat{
			{Method: "GET", Path: "/manifest", Count: 25, Errors: 0, AvgMs: 4, BytesOut: 4096},
		},
		Recent: []server.ActivityItem{
			{Timestamp: "2026-12-02T10:15:01Z", Method: "GET", Path: "/fast", Status: 200, Duration: 2, BytesOut: 100},
			{Timestamp: "2026-12-02T10:15:02Z", Method: "PUT", Path: "/slow", Status: 201, Duration: 250, BytesIn: 50000},
			{Timestamp: "2026-12-02T10:15:03Z", Method: "GET", Path: "/err", Status: 500, Duration: 10, BytesOut: 50},
		},
	}

	// Cycle sort mode: TIME -> LAT -> SIZE -> STATUS -> TIME
	next, _ := m.Update(keyRune('o'))
	m = next.(model)
	if m.sortMode != sortLatency {
		t.Fatalf("expected sortLatency, got %v", m.sortMode)
	}
	if got := m.filteredActivity(); len(got) != 3 || got[0].Path != "/slow" {
		t.Fatalf("expected /slow first when sorted by latency, got %+v", got)
	}
	next, _ = m.Update(keyRune('o'))
	m = next.(model)
	if m.sortMode != sortSize || m.filteredActivity()[0].Path != "/slow" {
		t.Fatalf("expected /slow first when sorted by size")
	}
	next, _ = m.Update(keyRune('o'))
	m = next.(model)
	if m.sortMode != sortStatus || m.filteredActivity()[0].Path != "/err" {
		t.Fatalf("expected /err first when sorted by status, got %+v", m.filteredActivity())
	}

	// Cycle themes with T
	next, _ = m.Update(keyRune('T'))
	m = next.(model)
	if m.themeIdx != 1 || !strings.Contains(m.statusMsg, "Emerald") {
		t.Fatalf("expected Emerald theme, got idx=%d msg=%q", m.themeIdx, m.statusMsg)
	}

	// Switch to 5:Clients tab
	next, _ = m.Update(keyRune('5'))
	m = next.(model)
	if m.tab != tabClients {
		t.Fatalf("expected tabClients, got %v", m.tab)
	}
	v := m.View()
	if !strings.Contains(v, "100.64.0.5") || !strings.Contains(v, "/manifest") {
		t.Fatalf("Clients tab missing client/endpoint data:\n%s", v)
	}

	// Narrow terminal layout renders cleanly without panic
	m.width = 52
	m.height = 18
	if narrow := m.View(); len(narrow) == 0 {
		t.Fatal("expected non-empty narrow view")
	}

	// Help overlay lists new shortcuts
	next, _ = m.Update(keyRune('?'))
	m = next.(model)
	hv := m.View()
	if !strings.Contains(hv, "[C]") || !strings.Contains(hv, "[o]") || !strings.Contains(hv, "[T]") {
		t.Fatalf("help view missing new shortcuts:\n%s", hv)
	}
}

func TestTUIBracketKeysSingleProjectAndFrozenHub(t *testing.T) {
	// Single-project mode: ] and [ stay on current tab and show spiegel up hint; arrows switch tabs
	m := newModel(nil, nil, nil)
	m.stats.ProjectStats = []server.ProjectStat{{Name: "solo", Mode: "direct"}}
	next, _ := m.Update(keyRune(']'))
	m = next.(model)
	if m.tab != tabActivity || !strings.Contains(m.statusMsg, "spiegel up") {
		t.Fatalf("expected ] in single-project mode to show spiegel up hint, got tab=%v msg=%q", m.tab, m.statusMsg)
	}
	next, _ = m.Update(keyRune('['))
	m = next.(model)
	if m.tab != tabActivity || !strings.Contains(m.statusMsg, "spiegel up") {
		t.Fatalf("expected [ in single-project mode to show spiegel up hint, got tab=%v msg=%q", m.tab, m.statusMsg)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = next.(model)
	if m.tab != tabStaged {
		t.Fatalf("expected right arrow to advance to tabStaged, got %v", m.tab)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	m = next.(model)
	if m.tab != tabActivity {
		t.Fatalf("expected left arrow to return to tabActivity, got %v", m.tab)
	}

	// Multi-project hub mode: ] and [ switch projects even while frozen
	m.frozen = true
	m.stats.ProjectStats = []server.ProjectStat{
		{Name: "alpha", Mode: "direct"},
		{Name: "beta", Mode: "stage"},
	}
	next, _ = m.Update(keyRune(']'))
	m = next.(model)
	if m.projIdx != 1 || !strings.Contains(m.statusMsg, "beta") {
		t.Fatalf("expected ] in hub mode to switch to beta, got idx=%d msg=%q", m.projIdx, m.statusMsg)
	}
	next, _ = m.Update(keyRune('['))
	m = next.(model)
	if m.projIdx != 0 || !strings.Contains(m.statusMsg, "alpha") {
		t.Fatalf("expected [ in hub mode to switch back to alpha, got idx=%d msg=%q", m.projIdx, m.statusMsg)
	}
}
