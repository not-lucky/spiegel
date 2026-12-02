// Package tui implements the interactive Bubble Tea + Lip Gloss terminal dashboard (--tui)
// with alt-screen rendering, responsive layout, mouse/keyboard navigation, live search,
// sparkline telemetry, inline detail/diff inspection, and single-keystroke session controls.
package tui

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/funnel"
	"github.com/spiegel-sync/spiegel/internal/server"
	"github.com/spiegel-sync/spiegel/internal/stage"
	"github.com/spiegel-sync/spiegel/internal/txlog"
)

// PromptBuilder builds a full AI agent bootstrap prompt for the active project.
type PromptBuilder func(projectName, pubURL, token, mode string, writable []string) string

type viewTab int

const (
	tabActivity viewTab = iota
	tabStaged
	tabHistory
	tabInfo
	tabClients
)

type activitySort int

const (
	sortTime activitySort = iota
	sortLatency
	sortSize
	sortStatus
)

func (s activitySort) label() string {
	switch s {
	case sortLatency:
		return "LAT"
	case sortSize:
		return "SIZE"
	case sortStatus:
		return "STATUS"
	default:
		return "TIME"
	}
}

type themePalette struct {
	name   string
	accent lipgloss.Color
	blue   lipgloss.Color
	green  lipgloss.Color
	amber  lipgloss.Color
	red    lipgloss.Color
	purple lipgloss.Color
}

var themes = []themePalette{
	{name: "Cyber", accent: lipgloss.Color("86"), blue: lipgloss.Color("75"), green: lipgloss.Color("42"), amber: lipgloss.Color("214"), red: lipgloss.Color("203"), purple: lipgloss.Color("141")},
	{name: "Emerald", accent: lipgloss.Color("48"), blue: lipgloss.Color("79"), green: lipgloss.Color("82"), amber: lipgloss.Color("220"), red: lipgloss.Color("204"), purple: lipgloss.Color("114")},
	{name: "Mono", accent: lipgloss.Color("255"), blue: lipgloss.Color("250"), green: lipgloss.Color("252"), amber: lipgloss.Color("248"), red: lipgloss.Color("255"), purple: lipgloss.Color("246")},
}

type activityFilter int

const (
	filterAll activityFilter = iota
	filterWrites
	filterErrors
	filterCached
)

func (f activityFilter) label() string {
	switch f {
	case filterWrites:
		return "WRITES"
	case filterErrors:
		return "ERRORS"
	case filterCached:
		return "304"
	default:
		return "ALL"
	}
}

func (f activityFilter) match(item server.ActivityItem) bool {
	switch f {
	case filterWrites:
		return item.Method == "PUT" || item.Method == "DELETE" ||
			(item.Method == "POST" && item.Path != "/stat" && item.Path != "/archive/pull" && item.Path != "/keepalive")
	case filterErrors:
		return item.Status >= 400
	case filterCached:
		return item.Status == 304
	default:
		return true
	}
}

type confirmAction int

const (
	confirmNone confirmAction = iota
	confirmUndo
	confirmApplyStage
	confirmDiscardStage
)

type tickMsg time.Time

type model struct {
	srv      *server.Server
	cancel   context.CancelFunc
	promptFn PromptBuilder

	width  int
	height int

	tab       viewTab
	filter    activityFilter
	sortMode  activitySort
	themeIdx  int
	cursor    int
	scroll    int
	projIdx   int
	showHelp  bool
	frozen    bool
	inspect   bool
	diffText  string
	diffTask  string

	searching   bool
	searchQuery string

	confirm       confirmAction
	confirmTarget string

	statusMsg  string
	statusKind string // "info" | "ok" | "warn" | "err"

	stats   server.StatsSnapshot
	staged  []stage.TaskMeta
	history []txlog.Transaction
}

// Styles (Lip Gloss)
var (
	colCyan    = lipgloss.Color("86")
	colBlue    = lipgloss.Color("75")
	colGreen   = lipgloss.Color("42")
	colAmber   = lipgloss.Color("214")
	colRed     = lipgloss.Color("203")
	colPurple  = lipgloss.Color("141")
	colMuted   = lipgloss.Color("244")
	colDim     = lipgloss.Color("239")
	colText    = lipgloss.Color("252")
	colDarkBg  = lipgloss.Color("236")
	colSelBg   = lipgloss.Color("238")

	brandStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("16")).Background(colCyan).Padding(0, 1)
	pillStyle  = lipgloss.NewStyle().Bold(true).Padding(0, 1)
	mutedStyle = lipgloss.NewStyle().Foreground(colMuted)
	boldStyle  = lipgloss.NewStyle().Bold(true).Foreground(colText)
	urlStyle   = lipgloss.NewStyle().Foreground(colBlue).Underline(true)

	kpiBoxStyle = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colDim).
			Padding(0, 1)

	panelStyle = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colDim).
			Padding(0, 1)

	activeTabStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("16")).
			Background(colCyan).
			Padding(0, 1)

	inactiveTabStyle = lipgloss.NewStyle().
				Foreground(colMuted).
				Background(colDarkBg).
				Padding(0, 1)

	selectedRowStyle = lipgloss.NewStyle().
				Background(colSelBg).
				Bold(true)
)

// Run launches the interactive Bubble Tea dashboard until ctx is canceled or the user quits.
func Run(ctx context.Context, srv *server.Server, cancel context.CancelFunc, promptFn PromptBuilder) {
	m := newModel(srv, cancel, promptFn)
	p := tea.NewProgram(
		m,
		tea.WithContext(ctx),
		tea.WithOutput(os.Stderr),
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
	)
	_, _ = p.Run()
}

func newModel(srv *server.Server, cancel context.CancelFunc, promptFn PromptBuilder) model {
	m := model{
		srv:        srv,
		cancel:     cancel,
		promptFn:   promptFn,
		width:      104,
		height:     28,
		statusMsg:  "Ready — [c] copy Gemini prompt, [/] search, [Enter] inspect, [?] hotkeys.",
		statusKind: "info",
	}
	if srv != nil {
		m.refreshData()
	}
	return m
}

func (m *model) refreshData() {
	if m.srv == nil || m.frozen {
		return
	}
	m.stats = m.srv.Stats()
	proj, _ := m.activeProject()
	if proj != nil {
		m.staged, _ = proj.Stage.ListTasks()
	}
	m.history, _ = txlog.ReadHistory(m.srv.HomeDir, m.srv.SessionID, 50)
}

func (m *model) refreshProjectStaged() {
	if m.srv == nil {
		return
	}
	if !m.frozen {
		m.stats = m.srv.Stats()
		m.history, _ = txlog.ReadHistory(m.srv.HomeDir, m.srv.SessionID, 50)
	}
	proj, _ := m.activeProject()
	if proj != nil {
		m.staged, _ = proj.Stage.ListTasks()
	}
}

func (m model) activeProject() (*server.Project, server.ProjectStat) {
	st := m.stats
	if len(st.ProjectStats) == 0 {
		var p *server.Project
		if m.srv != nil {
			p = m.srv.Primary
		}
		return p, server.ProjectStat{
			Name:        st.ProjectName,
			Mode:        st.Mode,
			RootDir:     st.RootDir,
			PublicURL:   st.PublicURL,
			StagedTasks: st.StagedTasks,
			Writable:    st.Writable,
		}
	}
	ps := st.ProjectStats[m.projIdx%len(st.ProjectStats)]
	if m.srv != nil {
		if p, ok := m.srv.Projects[ps.Name]; ok {
			return p, ps
		}
		return m.srv.Primary, ps
	}
	return nil, ps
}

func tickCmd() tea.Cmd {
	return tea.Tick(500*time.Millisecond, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func (m model) Init() tea.Cmd {
	return tickCmd()
}

func (m model) filteredActivity() []server.ActivityItem {
	q := strings.ToLower(strings.TrimSpace(m.searchQuery))
	var out []server.ActivityItem
	for i := len(m.stats.Recent) - 1; i >= 0; i-- {
		it := m.stats.Recent[i]
		if !m.filter.match(it) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(fmt.Sprintf("%s %s %d %s %s", it.Method, it.Path, it.Status, it.ClientIP, it.TxID))
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, it)
	}
	switch m.sortMode {
	case sortLatency:
		slices.SortStableFunc(out, func(a, b server.ActivityItem) int {
			if b.Duration != a.Duration {
				if b.Duration > a.Duration {
					return 1
				}
				return -1
			}
			return 0
		})
	case sortSize:
		slices.SortStableFunc(out, func(a, b server.ActivityItem) int {
			sa, sb := max(a.BytesOut, a.BytesIn), max(b.BytesOut, b.BytesIn)
			if sb != sa {
				if sb > sa {
					return 1
				}
				return -1
			}
			return 0
		})
	case sortStatus:
		slices.SortStableFunc(out, func(a, b server.ActivityItem) int {
			if b.Status != a.Status {
				if b.Status > a.Status {
					return 1
				}
				return -1
			}
			return 0
		})
	}
	return out
}

func (m model) filteredStaged() []stage.TaskMeta {
	q := strings.ToLower(strings.TrimSpace(m.searchQuery))
	if q == "" {
		return m.staged
	}
	var out []stage.TaskMeta
	for _, t := range m.staged {
		if strings.Contains(strings.ToLower(t.TaskID), q) {
			out = append(out, t)
		}
	}
	return out
}

func (m model) filteredHistory() []txlog.Transaction {
	q := strings.ToLower(strings.TrimSpace(m.searchQuery))
	if q == "" {
		return m.history
	}
	var out []txlog.Transaction
	for _, tx := range m.history {
		var sb strings.Builder
		sb.WriteString(tx.TxID)
		sb.WriteByte(' ')
		sb.WriteString(tx.Method)
		for _, op := range tx.Ops {
			sb.WriteByte(' ')
			sb.WriteString(op.Path)
		}
		if strings.Contains(strings.ToLower(sb.String()), q) {
			out = append(out, tx)
		}
	}
	return out
}

func (m model) currentListLen() int {
	switch m.tab {
	case tabActivity:
		return len(m.filteredActivity())
	case tabStaged:
		return len(m.filteredStaged())
	case tabHistory:
		return len(m.filteredHistory())
	case tabClients:
		return len(m.stats.ClientStats) + len(m.stats.TopEndpoints)
	default:
		return 0
	}
}

func (m *model) clampCursor() {
	n := m.currentListLen()
	if n == 0 {
		m.cursor = 0
		m.scroll = 0
		return
	}
	if m.cursor >= n {
		m.cursor = n - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = max(48, msg.Width)
		m.height = max(16, msg.Height)
		return m, nil

	case tickMsg:
		m.refreshData()
		m.clampCursor()
		return m, tickCmd()

	case tea.MouseMsg:
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			m.cursor = max(0, m.cursor-2)
			m.scroll = max(0, m.scroll-2)
		case tea.MouseButtonWheelDown:
			m.cursor += 2
			m.clampCursor()
		}
		return m, nil

	case tea.KeyMsg:
		key := msg.String()

		// Live search input mode
		if m.searching {
			switch key {
			case "esc":
				m.searching = false
				m.searchQuery = ""
				m.cursor = 0
				m.scroll = 0
				m.setStatus("Search cleared.", "info")
			case "enter":
				m.searching = false
				m.cursor = 0
				m.scroll = 0
				if m.searchQuery == "" {
					m.setStatus("Search cleared.", "info")
				} else {
					m.setStatus("Filter locked: "+m.searchQuery+" (press [/] to edit, [Esc] to clear)", "info")
				}
			case "backspace", "ctrl+h":
				if len(m.searchQuery) > 0 {
					runes := []rune(m.searchQuery)
					m.searchQuery = string(runes[:len(runes)-1])
					m.cursor = 0
					m.scroll = 0
				}
			case "ctrl+u":
				m.searchQuery = ""
				m.cursor = 0
				m.scroll = 0
			default:
				if len(msg.Runes) > 0 {
					m.searchQuery += string(msg.Runes)
					m.cursor = 0
					m.scroll = 0
				}
			}
			return m, nil
		}

		// 2-step confirmation gate (Undo / Apply Staged / Discard Staged)
		if m.confirm != confirmNone {
			act := m.confirm
			target := m.confirmTarget
			m.confirm = confirmNone
			m.confirmTarget = ""
			if key == "y" || key == "Y" {
				proj, _ := m.activeProject()
				switch act {
				case confirmUndo:
					var tx *txlog.Transaction
					for i := range m.history {
						if m.history[i].TxID == target {
							tx = &m.history[i]
							break
						}
					}
					if tx == nil && len(m.history) > 0 {
						tx = &m.history[0]
					}
					if tx == nil || proj == nil {
						m.setStatus("No recent transactions to undo.", "warn")
					} else {
						res, err := txlog.Undo(*tx, proj.TrashDir, false, false)
						if err != nil {
							m.setStatus("Undo failed: "+err.Error(), "err")
						} else {
							m.setStatus(fmt.Sprintf("Undid %s (%d op(s)).", res.TxID, len(res.Actions)), "ok")
							m.frozen = false
							m.refreshData()
						}
					}
				case confirmApplyStage:
					if proj == nil {
						m.setStatus("No active project.", "err")
					} else if applied, err := proj.Stage.ApplyTask(target, nil, false); err != nil {
						m.setStatus("Apply failed: "+err.Error(), "err")
					} else {
						m.inspect = false
						m.diffText = ""
						m.setStatus(fmt.Sprintf("Applied staged task %s (%d file(s)).", target, len(applied)), "ok")
						m.frozen = false
						m.refreshData()
					}
				case confirmDiscardStage:
					if proj == nil {
						m.setStatus("No active project.", "err")
					} else if err := proj.Stage.DiscardTask(target); err != nil {
						m.setStatus("Discard failed: "+err.Error(), "err")
					} else {
						m.inspect = false
						m.diffText = ""
						m.setStatus("Discarded staged task "+target+".", "ok")
						m.frozen = false
						m.refreshData()
					}
				}
			} else {
				m.setStatus("Action canceled.", "info")
			}
			return m, nil
		}

		switch key {
		case "q", "ctrl+c":
			if m.cancel != nil {
				m.cancel()
			}
			return m, tea.Quit

		case "?", "h":
			m.showHelp = !m.showHelp
			if m.showHelp {
				m.setStatus("Hotkey reference open — press [?] or [Esc] to return.", "info")
			} else {
				m.setStatus("Closed help.", "info")
			}

		case "esc":
			if m.showHelp {
				m.showHelp = false
			} else if m.inspect {
				m.inspect = false
				m.diffText = ""
				m.scroll = 0
			} else if m.searchQuery != "" {
				m.searchQuery = ""
				m.cursor = 0
				m.scroll = 0
				m.setStatus("Cleared search filter.", "info")
			} else {
				m.cursor = 0
				m.scroll = 0
			}

		case "/":
			m.searching = true
			m.showHelp = false
			m.setStatus("Type to filter — [Enter] to lock, [Esc] to clear.", "info")

		case " ":
			m.frozen = !m.frozen
			if m.frozen {
				m.setStatus("Feed FROZEN — press [Space] to resume live updates.", "warn")
			} else {
				m.refreshData()
				m.setStatus("Live feed resumed.", "ok")
			}

		case "enter", "d":
			if m.showHelp {
				m.showHelp = false
				break
			}
			if m.tab == tabStaged {
				tasks := m.filteredStaged()
				if len(tasks) > 0 && m.cursor < len(tasks) {
					task := tasks[m.cursor]
					if m.inspect && m.diffTask == task.TaskID {
						m.inspect = false
						m.diffText = ""
					} else {
						proj, _ := m.activeProject()
						if proj != nil {
							dt, _, err := proj.Stage.DiffTask(task.TaskID)
							if err != nil {
								m.setStatus("Diff error: "+err.Error(), "err")
							} else {
								m.inspect = true
								m.diffTask = task.TaskID
								m.diffText = dt
								m.scroll = 0
								m.setStatus("Inspecting diff for "+task.TaskID+" — [a] apply, [D] discard, [Esc] back.", "info")
							}
						}
					}
				}
			} else if m.tab == tabActivity || m.tab == tabHistory {
				m.inspect = !m.inspect
			}

		case "a":
			if m.tab == tabStaged {
				tasks := m.filteredStaged()
				if len(tasks) > 0 && m.cursor < len(tasks) {
					tid := tasks[m.cursor].TaskID
					m.confirm = confirmApplyStage
					m.confirmTarget = tid
					m.setStatus(fmt.Sprintf("Apply staged task %q? Press [y] to confirm, any other key to cancel.", tid), "warn")
				}
			}

		case "D":
			if m.tab == tabStaged {
				tasks := m.filteredStaged()
				if len(tasks) > 0 && m.cursor < len(tasks) {
					tid := tasks[m.cursor].TaskID
					m.confirm = confirmDiscardStage
					m.confirmTarget = tid
					m.setStatus(fmt.Sprintf("Permanently discard staged task %q? Press [y] to confirm.", tid), "warn")
				}
			}

		case "1":
			m.switchTab(tabActivity)
		case "2", "s":
			m.switchTab(tabStaged)
		case "3":
			m.switchTab(tabHistory)
		case "4", "i":
			m.switchTab(tabInfo)
		case "5":
			m.switchTab(tabClients)

		case "tab", "right":
			m.switchTab((m.tab + 1) % 5)
		case "shift+tab", "left":
			m.switchTab((m.tab + 4) % 5)
		case "]":
			if len(m.stats.ProjectStats) > 1 {
				m.projIdx = (m.projIdx + 1) % len(m.stats.ProjectStats)
				m.cursor = 0
				m.scroll = 0
				m.inspect = false
				m.diffText = ""
				m.refreshProjectStaged()
				m.setStatus(fmt.Sprintf("Switched project to %s [%d/%d]", m.stats.ProjectStats[m.projIdx].Name, m.projIdx+1, len(m.stats.ProjectStats)), "info")
			} else {
				m.setStatus("Single-project mode — start with 'spiegel up' to switch projects with [ / ].", "info")
			}
		case "[":
			if len(m.stats.ProjectStats) > 1 {
				m.projIdx = (m.projIdx - 1 + len(m.stats.ProjectStats)) % len(m.stats.ProjectStats)
				m.cursor = 0
				m.scroll = 0
				m.inspect = false
				m.diffText = ""
				m.refreshProjectStaged()
				m.setStatus(fmt.Sprintf("Switched project to %s [%d/%d]", m.stats.ProjectStats[m.projIdx].Name, m.projIdx+1, len(m.stats.ProjectStats)), "info")
			} else {
				m.setStatus("Single-project mode — start with 'spiegel up' to switch projects with [ / ].", "info")
			}

		case "f":
			m.filter = (m.filter + 1) % 4
			m.cursor = 0
			m.scroll = 0
			m.setStatus("Activity filter: "+m.filter.label(), "info")

		case "o":
			m.sortMode = (m.sortMode + 1) % 4
			m.cursor = 0
			m.scroll = 0
			m.setStatus("Activity sort: "+m.sortMode.label(), "info")

		case "T":
			m.themeIdx = (m.themeIdx + 1) % len(themes)
			m.setStatus("Theme: "+themes[m.themeIdx].name, "info")

		case "U":
			_, ps := m.activeProject()
			if ps.PublicURL != "" {
				if err := funnel.CopyToClipboard(ps.PublicURL); err != nil {
					m.setStatus("Clipboard error: "+err.Error(), "err")
				} else {
					m.setStatus("Copied URL: "+ps.PublicURL, "ok")
				}
			}

		case "C":
			if m.tab == tabActivity {
				filtered := m.filteredActivity()
				if len(filtered) > 0 && m.cursor < len(filtered) {
					sel := filtered[m.cursor]
					_, ps := m.activeProject()
					curlCmd := fmt.Sprintf(`curl -fsS -X %s -H "Authorization: Bearer $SPIEGEL_TOKEN" %q`, sel.Method, strings.TrimRight(ps.PublicURL, "/")+sel.Path)
					if err := funnel.CopyToClipboard(curlCmd); err != nil {
						m.setStatus("Clipboard error: "+err.Error(), "err")
					} else {
						m.setStatus("Copied curl command for "+sel.Method+" "+sel.Path, "ok")
					}
				}
			}

		case "x":
			if m.srv != nil {
				m.srv.ClearActivity()
				m.frozen = false
				m.refreshData()
			} else {
				m.stats.Recent = nil
			}
			m.cursor = 0
			m.scroll = 0
			m.setStatus("Cleared activity feed.", "info")

		case "up", "k":
			if m.tab == tabStaged && m.inspect {
				m.scroll = max(0, m.scroll-1)
			} else {
				m.cursor = max(0, m.cursor-1)
			}
		case "down", "j":
			if m.tab == tabStaged && m.inspect {
				m.scroll++
			} else {
				m.cursor++
				m.clampCursor()
			}
		case "pgup":
			if m.tab == tabStaged && m.inspect {
				m.scroll = max(0, m.scroll-10)
			} else {
				m.cursor = max(0, m.cursor-10)
			}
		case "pgdown":
			if m.tab == tabStaged && m.inspect {
				m.scroll += 10
			} else {
				m.cursor += 10
				m.clampCursor()
			}
		case "g", "home":
			m.cursor = 0
			m.scroll = 0
		case "G", "end":
			if m.tab == tabStaged && m.inspect {
				m.scroll = 999999
			} else {
				m.cursor = max(0, m.currentListLen()-1)
			}

		case "c":
			if m.srv != nil {
				_, ps := m.activeProject()
				tok := m.srv.ActiveToken()
				var text string
				if m.promptFn != nil {
					text = m.promptFn(ps.Name, ps.PublicURL, tok, ps.Mode, ps.Writable)
				} else {
					text = fmt.Sprintf("export SPIEGEL_URL=%q\nexport SPIEGEL_TOKEN=%q\n", ps.PublicURL, tok)
				}
				if err := funnel.CopyToClipboard(text); err != nil {
					m.setStatus("Clipboard error: "+err.Error(), "err")
				} else {
					m.setStatus("Copied full Gemini Task prompt (live URL + token) to clipboard.", "ok")
				}
			}

		case "t":
			if m.srv != nil {
				_, ps := m.activeProject()
				snippet := fmt.Sprintf("export SPIEGEL_URL=%q\nexport SPIEGEL_TOKEN=%q\n", ps.PublicURL, m.srv.ActiveToken())
				if err := funnel.CopyToClipboard(snippet); err != nil {
					m.setStatus("Clipboard error: "+err.Error(), "err")
				} else {
					m.setStatus("Copied SPIEGEL_URL & SPIEGEL_TOKEN exports to clipboard.", "ok")
				}
			}

		case "+":
			if m.srv != nil {
				nd := m.srv.ExtendTTL(30 * time.Minute)
				m.refreshData()
				m.setStatus("Extended TTL +30m (expires "+nd.Local().Format("15:04:05")+").", "ok")
			}

		case "y":
			if m.tab == tabActivity {
				filtered := m.filteredActivity()
				if len(filtered) > 0 && m.cursor < len(filtered) {
					path := filtered[m.cursor].Path
					if err := funnel.CopyToClipboard(path); err != nil {
						m.setStatus("Clipboard error: "+err.Error(), "err")
					} else {
						m.setStatus("Copied path to clipboard: "+path, "ok")
					}
				}
			}

		case "e":
			if m.srv != nil {
				nd := m.srv.ExtendTTL(time.Hour)
				m.refreshData()
				m.setStatus("Extended TTL +1h (expires "+nd.Local().Format("15:04:05")+").", "ok")
			}

		case "E":
			if m.srv != nil {
				nd := m.srv.ExtendTTL(4 * time.Hour)
				m.refreshData()
				m.setStatus("Extended TTL +4h (expires "+nd.Local().Format("15:04:05")+").", "ok")
			}

		case "p":
			if m.srv != nil {
				next := !m.stats.Paused
				m.srv.SetPaused(next)
				m.refreshData()
				if next {
					m.setStatus("Session PAUSED — remote clients receive 503 SERVICE_PAUSED.", "warn")
				} else {
					m.setStatus("Session RESUMED.", "ok")
				}
			}

		case "r":
			if m.srv != nil {
				tok, err := m.srv.RotateToken(30 * time.Second)
				if err != nil {
					m.setStatus("Rotate error: "+err.Error(), "err")
				} else {
					clipNote := ""
					if funnel.CopyToClipboard(fmt.Sprintf("export SPIEGEL_TOKEN=%q\n", tok)) == nil {
						clipNote = " (copied)"
					}
					m.setStatus("Rotated token (30s grace)"+clipNote+": export SPIEGEL_TOKEN="+tok, "ok")
				}
			}

		case "u":
			m.refreshData()
			var target txlog.Transaction
			if m.tab == tabHistory {
				hist := m.filteredHistory()
				if len(hist) > 0 && m.cursor < len(hist) {
					target = hist[m.cursor]
				}
			}
			if target.TxID == "" && len(m.history) > 0 {
				target = m.history[0]
			}
			if target.TxID == "" {
				m.setStatus("No recent committed transactions to undo.", "warn")
			} else {
				m.confirm = confirmUndo
				m.confirmTarget = target.TxID
				m.setStatus(fmt.Sprintf("Undo %s (%d op(s))? Press [y] to confirm, any other key to cancel.", target.TxID, len(target.Ops)), "warn")
			}
		}
	}
	return m, nil
}

func (m *model) switchTab(t viewTab) {
	m.tab = t
	m.showHelp = false
	m.inspect = false
	m.diffText = ""
	m.cursor = 0
	m.scroll = 0
}

func (m *model) setStatus(msg, kind string) {
	m.statusMsg = msg
	m.statusKind = kind
}

func (m model) View() string {
	w := max(48, m.width)
	h := max(16, m.height)
	_, ps := m.activeProject()

	// --- 1. Header Bar ---
	projCounter := ""
	if len(m.stats.ProjectStats) > 1 {
		projCounter = fmt.Sprintf(" [%d/%d]", (m.projIdx%len(m.stats.ProjectStats))+1, len(m.stats.ProjectStats))
	}
	modeBg := colAmber
	switch ps.Mode {
	case "stage":
		modeBg = colBlue
	case "read-only":
		modeBg = colGreen
	}
	modePill := pillStyle.Foreground(lipgloss.Color("16")).Background(modeBg).Render(ps.Mode)
	statusPill := pillStyle.Foreground(lipgloss.Color("16")).Background(colGreen).Render("● ACTIVE")
	if m.stats.Paused {
		statusPill = pillStyle.Foreground(lipgloss.Color("255")).Background(colRed).Render("⏸ PAUSED")
	}
	headerParts := []string{
		brandStyle.Background(themes[m.themeIdx%len(themes)].accent).Render("spiegel v" + config.Version),
		boldStyle.Render(trunc(ps.Name, 24)) + mutedStyle.Render(projCounter),
		modePill,
		statusPill,
	}
	if m.frozen {
		headerParts = append(headerParts, pillStyle.Foreground(lipgloss.Color("16")).Background(colPurple).Render("❄ FROZEN"))
	}
	headerLeft := strings.Join(headerParts, "  ")
	headerRight := mutedStyle.Render(fmt.Sprintf("up %s · %.1f/s · p50 %dms · p95 %dms", formatDuration(m.stats.UptimeSeconds), m.stats.ReqPerSec, m.stats.P50LatencyMs, m.stats.P95LatencyMs))
	gap := max(1, w-lipgloss.Width(headerLeft)-lipgloss.Width(headerRight))
	headerLine := headerLeft + strings.Repeat(" ", gap) + headerRight

	// --- 2. URL + TTL Line ---
	ttlWidget := renderTTLBar(m.stats.TTLRemaining, m.stats.TTLTotal)
	urlMax := max(16, w-lipgloss.Width(ttlWidget)-14)
	urlLine := mutedStyle.Render("URL ") + urlStyle.Render(trunc(ps.PublicURL, urlMax)) +
		"   " + mutedStyle.Render("TTL ") + ttlWidget

	// --- 3. KPI Cards Row ---
	hitRate := 0.0
	if m.stats.RequestsTotal > 0 {
		hitRate = float64(m.stats.Cache304) * 100 / float64(m.stats.RequestsTotal)
	}
	hashHitStr := "—"
	if hcTot := m.stats.HashCacheHits + m.stats.HashCacheMisses; hcTot > 0 {
		hashHitStr = fmt.Sprintf("%.0f%%", float64(m.stats.HashCacheHits)*100/float64(hcTot))
	}
	spark := renderSparkline(m.stats.ReqSparkline, 12)
	conflictStyle := boldStyle
	if m.stats.Conflicts > 0 {
		conflictStyle = lipgloss.NewStyle().Bold(true).Foreground(colAmber)
	}
	var kpiRow string
	if w < 84 {
		halfW := max(18, (w-4)/2)
		k1 := kpiBoxStyle.Width(halfW).Render(
			mutedStyle.Render("REQS ") + lipgloss.NewStyle().Foreground(colCyan).Render(renderSparkline(m.stats.ReqSparkline, 8)) + "\n" +
				boldStyle.Render(fmt.Sprintf("%d", m.stats.RequestsTotal)) +
				mutedStyle.Render(fmt.Sprintf(" w:%d err:%d", m.stats.WritesTotal, m.stats.ErrorsTotal)),
		)
		k2 := kpiBoxStyle.Width(max(18, w-halfW-4)).Render(
			mutedStyle.Render("TRAFFIC / CACHE") + "\n" +
				boldStyle.Render("↓"+formatBytes(m.stats.BytesIn)) + " " +
				lipgloss.NewStyle().Bold(true).Foreground(colCyan).Render("↑"+formatBytes(m.stats.BytesOut)) +
				mutedStyle.Render(" · "+hashHitStr),
		)
		kpiRow = lipgloss.JoinHorizontal(lipgloss.Top, k1, k2)
	} else {
		cardW := max(14, (w-6)/4)
		kpi1 := kpiBoxStyle.Width(cardW).Render(
			mutedStyle.Render("REQUESTS ") + lipgloss.NewStyle().Foreground(colCyan).Render(spark) + "\n" +
				boldStyle.Render(fmt.Sprintf("%d", m.stats.RequestsTotal)) +
				mutedStyle.Render(fmt.Sprintf(" (304:%.0f%% w:%d err:%d)", hitRate, m.stats.WritesTotal, m.stats.ErrorsTotal)),
		)
		kpi2 := kpiBoxStyle.Width(cardW).Render(
			mutedStyle.Render("TRAFFIC") + "\n" +
				boldStyle.Render("↓"+formatBytes(m.stats.BytesIn)) + " " +
				lipgloss.NewStyle().Bold(true).Foreground(colCyan).Render("↑"+formatBytes(m.stats.BytesOut)),
		)
		kpi3 := kpiBoxStyle.Width(cardW).Render(
			mutedStyle.Render("CONFLICTS / STAGED") + "\n" +
				conflictStyle.Render(fmt.Sprintf("%d", m.stats.Conflicts)) +
				mutedStyle.Render(" / ") +
				boldStyle.Render(fmt.Sprintf("%d", ps.StagedTasks)),
		)
		kpi4 := kpiBoxStyle.Width(max(14, w-3*(cardW+2)-2)).Render(
			mutedStyle.Render("CLIENTS / CACHE") + "\n" +
				boldStyle.Render(fmt.Sprintf("%d", len(m.stats.ActiveClients))) +
				mutedStyle.Render(" · hash ") +
				lipgloss.NewStyle().Bold(true).Foreground(colGreen).Render(hashHitStr),
		)
		kpiRow = lipgloss.JoinHorizontal(lipgloss.Top, kpi1, kpi2, kpi3, kpi4)
	}

	// --- 4. Tab Strip + Search Indicator ---
	accent := themes[m.themeIdx%len(themes)].accent
	renderTab := func(t viewTab, label string) string {
		if m.tab == t && !m.showHelp {
			return activeTabStyle.Background(accent).Render(label)
		}
		return inactiveTabStyle.Render(label)
	}
	tabs := strings.Join([]string{
		renderTab(tabActivity, "1:Activity"),
		renderTab(tabStaged, fmt.Sprintf("2:Staged (%d)", ps.StagedTasks)),
		renderTab(tabHistory, fmt.Sprintf("3:History (%d)", len(m.history))),
		renderTab(tabInfo, "4:Info"),
		renderTab(tabClients, fmt.Sprintf("5:Clients (%d)", len(m.stats.ClientStats))),
	}, " ")
	if m.tab == tabActivity && !m.showHelp {
		tabs += "  " + mutedStyle.Render("[f]:") + lipgloss.NewStyle().Bold(true).Foreground(colPurple).Render(m.filter.label()) +
			" " + mutedStyle.Render("[o]:") + lipgloss.NewStyle().Bold(true).Foreground(accent).Render(m.sortMode.label())
	}
	if m.searching {
		tabs += "  " + lipgloss.NewStyle().Bold(true).Foreground(colAmber).Render("/"+m.searchQuery+"▌")
	} else if m.searchQuery != "" {
		tabs += "  " + lipgloss.NewStyle().Foreground(colCyan).Render("search:"+m.searchQuery)
	}
	if total := m.currentListLen(); total > 0 && !m.showHelp {
		tabs += "  " + mutedStyle.Render(fmt.Sprintf("[%d/%d]", min(m.cursor+1, total), total))
	}

	// --- 5. Main Content Panel ---
	bodyH := max(4, h-11)
	innerW := max(36, w-4)
	bodyContent := m.renderBody(ps, innerW, bodyH)
	mainPanel := panelStyle.Width(w - 2).Height(bodyH).Render(bodyContent)

	// --- 6. Status Toast + Hotkey Footer ---
	toastColor := colCyan
	switch m.statusKind {
	case "ok":
		toastColor = colGreen
	case "warn":
		toastColor = colAmber
	case "err":
		toastColor = colRed
	}
	toastLine := lipgloss.NewStyle().Foreground(toastColor).Bold(m.statusKind == "err" || m.confirm != confirmNone).Render("▸ " + trunc(m.statusMsg, max(20, w-3)))
	footer := mutedStyle.Render(trunc("[c]prompt [C]curl [U]url [f]ilter [o]sort [T]theme [+/e/E]TTL [p]ause [r]otate [u]ndo [/]search [?]help [q]uit", w))

	return lipgloss.JoinVertical(
		lipgloss.Left,
		headerLine,
		urlLine,
		kpiRow,
		tabs,
		mainPanel,
		toastLine,
		footer,
	)
}

func (m model) renderBody(ps server.ProjectStat, innerW, bodyH int) string {
	if m.showHelp {
		kStyle := lipgloss.NewStyle().Bold(true).Foreground(colCyan)
		lines := []string{
			boldStyle.Render("Keyboard Shortcuts"),
			"",
			mutedStyle.Render("Session Controls"),
			fmt.Sprintf("  %s Copy full Gemini Task prompt   %s Copy URL & Token exports", kStyle.Render("[c]    "), kStyle.Render("[t]    ")),
			fmt.Sprintf("  %s Copy selected curl command     %s Copy public URL only", kStyle.Render("[C]    "), kStyle.Render("[U]    ")),
			fmt.Sprintf("  %s Extend TTL +30m / +1h / +4h    %s Pause / Resume (503)", kStyle.Render("[+/e/E]"), kStyle.Render("[p]    ")),
			fmt.Sprintf("  %s Copy selected activity path    %s Clear activity feed", kStyle.Render("[y]    "), kStyle.Render("[x]    ")),
			fmt.Sprintf("  %s Rotate token (30s grace)       %s Undo selected/latest tx", kStyle.Render("[r]    "), kStyle.Render("[u]    ")),
			"",
			mutedStyle.Render("Navigation & Display"),
			fmt.Sprintf("  %s Switch views (incl. Clients)   %s Live substring search", kStyle.Render("[1-5]  "), kStyle.Render("[/]    ")),
			fmt.Sprintf("  %s Move cursor / scroll           %s Inspect details or diff", kStyle.Render("[↑↓ jk]"), kStyle.Render("[Enter]")),
			fmt.Sprintf("  %s Cycle filter (ALL/WRITES/ERR)  %s Cycle sort (TIME/LAT/SIZE)", kStyle.Render("[f]    "), kStyle.Render("[o]    ")),
			fmt.Sprintf("  %s Cycle color theme              %s Freeze/unfreeze feed", kStyle.Render("[T]    "), kStyle.Render("[Space]")),
			fmt.Sprintf("  %s Next / prev view tab           %s Apply / Discard staged", kStyle.Render("[Tab←→]"), kStyle.Render("[a/D]  ")),
			fmt.Sprintf("  %s Switch project (spiegel up)    %s Quit", kStyle.Render("[ / ]  "), kStyle.Render("[q]    ")),
		}
		if len(lines) > bodyH {
			lines = lines[:bodyH]
		}
		return strings.Join(lines, "\n")
	}

	switch m.tab {
	case tabActivity:
		filtered := m.filteredActivity()
		if len(filtered) == 0 {
			if len(m.stats.Recent) == 0 {
				return mutedStyle.Render("Waiting for remote requests...\nPress [c] to copy the Gemini Task prompt and connect a remote VM.")
			}
			return mutedStyle.Render("No requests match current filter/search. Press [f] to cycle or [Esc] to clear.")
		}
		listH := bodyH
		var detailBlock string
		if m.inspect && bodyH >= 7 {
			listH = bodyH - 3
			sel := filtered[min(m.cursor, len(filtered)-1)]
			detailBlock = "\n" + lipgloss.NewStyle().Foreground(colCyan).Render(strings.Repeat("─", min(innerW, 60))) + "\n" +
				boldStyle.Render("Detail: ") + fmt.Sprintf("%s %s  status=%d  in=%s  out=%s  dur=%dms  ip=%s  tx=%s",
				sel.Method, sel.Path, sel.Status, formatBytes(sel.BytesIn), formatBytes(sel.BytesOut), sel.Duration, sel.ClientIP, sel.TxID)
		}
		start, end := visibleWindow(m.cursor, len(filtered), listH)
		var rows []string
		for i := start; i < end; i++ {
			item := filtered[i]
			ts := item.Timestamp
			if len(ts) >= 19 {
				ts = ts[11:19]
			}
			sz := max(item.BytesOut, item.BytesIn)
			tx := ""
			txExtra := 0
			if item.TxID != "" && innerW >= 72 {
				tx = " " + mutedStyle.Render(trunc(item.TxID, 10))
				txExtra = 11
			}
			pathW := max(12, innerW-46-txExtra)
			prefix := "  "
			if i == m.cursor {
				prefix = "▸ "
			}
			row := fmt.Sprintf("%s%s  %s  %-*s  %s  %7s  %s%s",
				prefix,
				mutedStyle.Render(ts),
				styleMethod(item.Method),
				pathW, trunc(item.Path, pathW),
				styleStatus(item.Status),
				formatBytes(sz),
				styleLatency(item.Duration),
				tx,
			)
			if i == m.cursor {
				row = selectedRowStyle.Render(row)
			}
			rows = append(rows, row)
		}
		return strings.Join(rows, "\n") + detailBlock

	case tabStaged:
		if m.inspect && m.diffText != "" {
			rawLines := strings.Split(m.diffText, "\n")
			maxScroll := max(0, len(rawLines)-bodyH)
			scroll := min(m.scroll, maxScroll)
			end := min(len(rawLines), scroll+bodyH)
			var styled []string
			for _, l := range rawLines[scroll:end] {
				styled = append(styled, styleDiffLine(trunc(l, innerW)))
			}
			return strings.Join(styled, "\n")
		}
		tasks := m.filteredStaged()
		if len(tasks) == 0 {
			return mutedStyle.Render("No staged tasks for this project.\nStart with --mode stage to isolate remote writes for local review.")
		}
		start, end := visibleWindow(m.cursor, len(tasks), max(1, bodyH-2))
		var rows []string
		for i := start; i < end; i++ {
			t := tasks[i]
			prefix := "  "
			if i == m.cursor {
				prefix = "▸ "
			}
			row := fmt.Sprintf("%s%s  ops=%s  updated=%s",
				prefix,
				lipgloss.NewStyle().Bold(true).Foreground(colCyan).Render(fmt.Sprintf("%-22s", trunc(t.TaskID, 22))),
				boldStyle.Render(fmt.Sprintf("%-3d", len(t.Operations))),
				mutedStyle.Render(t.UpdatedAt),
			)
			if i == m.cursor {
				row = selectedRowStyle.Render(row)
			}
			rows = append(rows, row)
		}
		if len(rows) < bodyH {
			rows = append(rows, "", mutedStyle.Render("Press [Enter]/[d] to inspect diff, [a] to apply, [D] to discard."))
		}
		return strings.Join(rows, "\n")

	case tabHistory:
		hist := m.filteredHistory()
		if len(hist) == 0 {
			return mutedStyle.Render("No committed remote transactions yet.")
		}
		listH := bodyH
		var detailBlock string
		if m.inspect && bodyH >= 7 {
			listH = bodyH - 3
			sel := hist[min(m.cursor, len(hist)-1)]
			var opList []string
			for _, op := range sel.Ops {
				opList = append(opList, op.Op+":"+op.Path)
			}
			detailBlock = "\n" + lipgloss.NewStyle().Foreground(colCyan).Render(strings.Repeat("─", min(innerW, 60))) + "\n" +
				boldStyle.Render(sel.TxID+": ") + trunc(strings.Join(opList, ", "), max(20, innerW-20))
		}
		start, end := visibleWindow(m.cursor, len(hist), listH)
		opsW := max(16, innerW-38)
		var rows []string
		for i := start; i < end; i++ {
			tx := hist[i]
			ts := tx.Timestamp
			if len(ts) >= 19 {
				ts = ts[11:19]
			}
			var ops []string
			for _, op := range tx.Ops {
				ops = append(ops, op.Op+":"+op.Path)
			}
			prefix := "  "
			if i == m.cursor {
				prefix = "▸ "
			}
			row := fmt.Sprintf("%s%s  %s  %-6s  %s",
				prefix,
				lipgloss.NewStyle().Foreground(colCyan).Render(trunc(tx.TxID, 14)),
				mutedStyle.Render(ts),
				tx.Method,
				trunc(strings.Join(ops, ", "), opsW),
			)
			if i == m.cursor {
				row = selectedRowStyle.Render(row)
			}
			rows = append(rows, row)
		}
		return strings.Join(rows, "\n") + detailBlock

	case tabInfo:
		writableStr := "all non-ignored files"
		if len(ps.Writable) > 0 {
			writableStr = strings.Join(ps.Writable, ", ")
		}
		clientsStr := "none"
		if len(m.stats.ActiveClients) > 0 {
			clientsStr = strings.Join(m.stats.ActiveClients, ", ")
		}
		lines := []string{
			fmt.Sprintf("%s  %s", mutedStyle.Render("Session ID:"), boldStyle.Render(m.stats.SessionID)),
			fmt.Sprintf("%s    %s", mutedStyle.Render("Root Dir:"), trunc(ps.RootDir, max(20, innerW-14))),
			fmt.Sprintf("%s    %s", mutedStyle.Render("Writable:"), trunc(writableStr, max(20, innerW-14))),
			fmt.Sprintf("%s     %s", mutedStyle.Render("Clients:"), trunc(clientsStr, max(20, innerW-14))),
			fmt.Sprintf("%s  %d entries (%d hits / %d misses)", mutedStyle.Render("Hash Cache:"), m.stats.HashCacheEntries, m.stats.HashCacheHits, m.stats.HashCacheMisses),
			fmt.Sprintf("%s     avg %dms · p95 %dms · writes %d", mutedStyle.Render("Latency:"), m.stats.AvgLatencyMs, m.stats.P95LatencyMs, m.stats.WritesTotal),
			fmt.Sprintf("%s      GET /install-nix.sh (VM: %s)", mutedStyle.Render("Nix VM:"), boldStyle.Render("spiegel nix ensure")),
			fmt.Sprintf("%s      %s", mutedStyle.Render("Web UI:"), "run "+boldStyle.Render("spiegel ui --open")+" in another terminal for the browser inspector"),
			fmt.Sprintf("%s       %s (press [T] to cycle)", mutedStyle.Render("Theme:"), boldStyle.Render(themes[m.themeIdx%len(themes)].name)),
		}
		return strings.Join(lines, "\n")

	case tabClients:
		var lines []string
		lines = append(lines, boldStyle.Render("Active Clients (15m)"))
		if len(m.stats.ClientStats) == 0 {
			lines = append(lines, mutedStyle.Render("  No active clients yet."))
		} else {
			lines = append(lines, mutedStyle.Render(fmt.Sprintf("  %-18s  %6s  %10s  %10s  %s", "CLIENT IP", "REQS", "IN", "OUT", "LAST SEEN")))
			for _, c := range m.stats.ClientStats {
				ts := c.LastSeen
				if len(ts) >= 19 {
					ts = ts[11:19]
				}
				lines = append(lines, fmt.Sprintf("  %-18s  %6d  %10s  %10s  %s",
					trunc(c.IP, 18), c.Requests, formatBytes(c.BytesIn), formatBytes(c.BytesOut), mutedStyle.Render(ts)))
			}
		}
		lines = append(lines, "", boldStyle.Render("Hot Endpoints (Recent Window)"))
		if len(m.stats.TopEndpoints) == 0 {
			lines = append(lines, mutedStyle.Render("  No endpoint traffic yet."))
		} else {
			pathW := max(14, innerW-40)
			lines = append(lines, mutedStyle.Render(fmt.Sprintf("  %-6s  %-*s  %5s  %4s  %6s  %7s", "METHOD", pathW, "PATH", "HITS", "ERR", "AVG", "OUT")))
			for _, ep := range m.stats.TopEndpoints {
				lines = append(lines, fmt.Sprintf("  %s  %-*s  %5d  %4d  %s  %7s",
					styleMethod(ep.Method), pathW, trunc(ep.Path, pathW), ep.Count, ep.Errors, styleLatency(ep.AvgMs), formatBytes(ep.BytesOut)))
			}
		}
		if len(lines) > bodyH {
			lines = lines[:bodyH]
		}
		return strings.Join(lines, "\n")
	}
	return ""
}

func visibleWindow(cursor, total, height int) (int, int) {
	if total <= 0 || height <= 0 {
		return 0, 0
	}
	if total <= height {
		return 0, total
	}
	start := max(0, cursor-height/2)
	if start+height > total {
		start = total - height
	}
	return start, start + height
}

func styleDiffLine(line string) string {
	switch {
	case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
		return boldStyle.Render(line)
	case strings.HasPrefix(line, "@@"):
		return lipgloss.NewStyle().Foreground(colCyan).Bold(true).Render(line)
	case strings.HasPrefix(line, "+"):
		return lipgloss.NewStyle().Foreground(colGreen).Render(line)
	case strings.HasPrefix(line, "-"):
		return lipgloss.NewStyle().Foreground(colRed).Render(line)
	default:
		return mutedStyle.Render(line)
	}
}

func renderSparkline(buckets []int, width int) string {
	if width <= 0 {
		return ""
	}
	blocks := []rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}
	if len(buckets) == 0 {
		return strings.Repeat("▁", width)
	}
	if len(buckets) > width {
		buckets = buckets[len(buckets)-width:]
	}
	mx := 0
	for _, v := range buckets {
		if v > mx {
			mx = v
		}
	}
	var sb strings.Builder
	for i := 0; i < width-len(buckets); i++ {
		sb.WriteRune('▁')
	}
	for _, v := range buckets {
		if mx == 0 || v <= 0 {
			sb.WriteRune('▁')
			continue
		}
		idx := (v * (len(blocks) - 1)) / mx
		if idx < 1 {
			idx = 1
		}
		sb.WriteRune(blocks[min(idx, len(blocks)-1)])
	}
	return sb.String()
}

func renderTTLBar(remSec, totalSec int64) string {
	if remSec <= 0 {
		return lipgloss.NewStyle().Foreground(colGreen).Bold(true).Render("[unlimited]")
	}
	denom := max(totalSec, remSec)
	if denom <= 0 {
		denom = 7200
	}
	pct := min(100, max(0, int(remSec*100/denom)))
	const barWidth = 16
	filled := (pct * barWidth) / 100
	barCol := colGreen
	if pct <= 10 {
		barCol = colRed
	} else if pct <= 30 {
		barCol = colAmber
	}
	bar := lipgloss.NewStyle().Foreground(barCol).Render(strings.Repeat("█", filled)) +
		mutedStyle.Render(strings.Repeat("░", barWidth-filled))
	return fmt.Sprintf("[%s] %s", bar, boldStyle.Render(formatDuration(remSec)))
}

func styleMethod(method string) string {
	padded := fmt.Sprintf("%-6s", method)
	switch method {
	case "GET", "HEAD":
		return lipgloss.NewStyle().Foreground(colCyan).Render(padded)
	case "PUT", "POST":
		return lipgloss.NewStyle().Foreground(colAmber).Bold(true).Render(padded)
	case "DELETE":
		return lipgloss.NewStyle().Foreground(colRed).Bold(true).Render(padded)
	default:
		return padded
	}
}

func styleLatency(ms int64) string {
	s := fmt.Sprintf("%4dms", ms)
	switch {
	case ms >= 150:
		return lipgloss.NewStyle().Foreground(colRed).Bold(true).Render(s)
	case ms >= 25:
		return lipgloss.NewStyle().Foreground(colAmber).Render(s)
	default:
		return lipgloss.NewStyle().Foreground(colGreen).Render(s)
	}
}

func styleStatus(code int) string {
	s := fmt.Sprintf("%3d", code)
	switch {
	case code >= 500:
		return lipgloss.NewStyle().Foreground(colRed).Bold(true).Render(s)
	case code >= 400:
		return lipgloss.NewStyle().Foreground(colAmber).Bold(true).Render(s)
	case code == 304:
		return lipgloss.NewStyle().Foreground(colBlue).Render(s)
	default:
		return lipgloss.NewStyle().Foreground(colGreen).Render(s)
	}
}

func formatBytes(b int64) string {
	if b < 1024 {
		return fmt.Sprintf("%dB", b)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	val := float64(b) / 1024
	for _, u := range units {
		if val < 1024 || u == "TB" {
			if val < 10 {
				return fmt.Sprintf("%.1f%s", val, u)
			}
			return fmt.Sprintf("%.0f%s", val, u)
		}
		val /= 1024
	}
	return fmt.Sprintf("%dB", b)
}

func formatDuration(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	if m > 0 {
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func trunc(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	if maxLen <= 1 {
		return s[:maxLen]
	}
	return s[:maxLen-1] + "…"
}
