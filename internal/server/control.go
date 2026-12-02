package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/sandbox"
	"github.com/spiegel-sync/spiegel/internal/stage"
	"github.com/spiegel-sync/spiegel/internal/txlog"
)

// SessionRecord is persisted to ~/.spiegel/sessions/<session-id>.json (NEVER stores bearer token!).
type SessionRecord struct {
	SessionID  string   `json:"session_id"`
	PID        int      `json:"pid"`
	Project    string   `json:"project"`
	Projects   []string `json:"projects,omitempty"`
	RootDir    string   `json:"root_dir"`
	BindAddr   string   `json:"bind_addr"`
	Port       int      `json:"port"`
	PublicURL  string   `json:"public_url"`
	Mode       string   `json:"mode"`
	Paused     bool     `json:"paused"`
	StartedAt  string   `json:"started_at"`
	ExpiresAt  string   `json:"expires_at"`
	SocketPath string   `json:"socket_path"`
}

// StartControlSocket binds ~/.spiegel/sessions/<session-id>.sock and writes session metadata.
func (s *Server) StartControlSocket(boundAddr string, port int, onStop func()) error {
	s.boundAddr = boundAddr
	sockPath := filepath.Join(s.HomeDir, "sessions", s.SessionID+".sock")
	// Linux/BSD sun_path is capped at 104-108 bytes; fall back to a short temp socket path when HomeDir is deep.
	if len(sockPath) > 96 {
		dir := os.TempDir()
		cand := filepath.Join(dir, "sp-"+s.SessionID+".sock")
		if len(cand) > 96 {
			cand = filepath.Join("/tmp", "sp-"+s.SessionID+".sock")
		}
		sockPath = cand
	}
	_ = os.Remove(sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen control socket: %w", err)
	}
	_ = os.Chmod(sockPath, 0o600)
	s.ctrlSocket = ln
	s.ctrlSocketPath = sockPath

	if err := s.writeSessionRecord(boundAddr, port, sockPath); err != nil {
		_ = ln.Close()
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(s.Stats())
	})
	mux.HandleFunc("POST /clear-activity", func(w http.ResponseWriter, r *http.Request) {
		s.ClearActivity()
		_ = json.NewEncoder(w).Encode(map[string]any{"cleared": true})
	})
	mux.HandleFunc("GET /prompt", func(w http.ResponseWriter, r *http.Request) {
		pubURL := s.PublicURL(nil)
		if pubURL == "" && boundAddr != "" {
			pubURL = "http://" + boundAddr
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"project":  s.Primary.Name,
			"url":      pubURL,
			"token":    s.ActiveToken(),
			"mode":     string(s.Primary.Mode),
			"writable": s.Primary.Ignore.WritableGlobs(),
		})
	})
	mux.HandleFunc("POST /pause", func(w http.ResponseWriter, r *http.Request) {
		s.SetPaused(true)
		_ = s.writeSessionRecord(boundAddr, port, sockPath)
		_ = json.NewEncoder(w).Encode(map[string]any{"paused": true})
	})
	mux.HandleFunc("POST /resume", func(w http.ResponseWriter, r *http.Request) {
		s.SetPaused(false)
		_ = s.writeSessionRecord(boundAddr, port, sockPath)
		_ = json.NewEncoder(w).Encode(map[string]any{"paused": false})
	})
	mux.HandleFunc("POST /extend", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Duration string `json:"duration"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		d, disabled, err := config.ParseDuration(strings.TrimPrefix(body.Duration, "+"))
		if err != nil || disabled {
			http.Error(w, "invalid duration", http.StatusBadRequest)
			return
		}
		newDeadline := s.ExtendTTL(d)
		_ = s.writeSessionRecord(boundAddr, port, sockPath)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"expires_at": newDeadline.UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("POST /rotate-token", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Grace string `json:"grace"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		var grace time.Duration
		if body.Grace != "" {
			if d, _, err := config.ParseDuration(body.Grace); err == nil {
				grace = d
			}
		}
		tok, err := s.RotateToken(grace)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "grace_seconds": int(grace.Seconds())})
	})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"stopping": true})
		if onStop != nil {
			go func() {
				time.Sleep(50 * time.Millisecond)
				onStop()
			}()
		}
	})

	ctrlSrv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		_ = ctrlSrv.Serve(ln)
	}()
	return nil
}

func (s *Server) writeSessionRecord(boundAddr string, port int, sockPath string) error {
	rem, finite, _ := s.TTLRemaining()
	expiresAt := ""
	if finite {
		expiresAt = time.Now().UTC().Add(time.Duration(rem) * time.Second).Format(time.RFC3339)
	}
	var projAliases []string
	for alias := range s.Projects {
		projAliases = append(projAliases, alias)
	}
	rec := SessionRecord{
		SessionID:  s.SessionID,
		PID:        os.Getpid(),
		Project:    s.Primary.Name,
		Projects:   projAliases,
		RootDir:    s.Primary.RootDir,
		BindAddr:   boundAddr,
		Port:       port,
		PublicURL:  s.PublicURL(nil),
		Mode:       string(s.Primary.Mode),
		Paused:     s.paused.Load(),
		StartedAt:  s.startedAt.UTC().Format(time.RFC3339),
		ExpiresAt:  expiresAt,
		SocketPath: sockPath,
	}
	data, _ := json.MarshalIndent(rec, "", "  ")
	recPath := filepath.Join(s.HomeDir, "sessions", s.SessionID+".json")
	return os.WriteFile(recPath, data, 0o600)
}

func (s *Server) cleanupSessionFiles() {
	if s.ctrlSocket != nil {
		_ = s.ctrlSocket.Close()
	}
	if s.ctrlSocketPath != "" {
		_ = os.Remove(s.ctrlSocketPath)
	}
	_ = os.Remove(filepath.Join(s.HomeDir, "sessions", s.SessionID+".sock"))
	_ = os.Remove(filepath.Join(s.HomeDir, "sessions", s.SessionID+".json"))
}

// ListSessions returns all live sessions in ~/.spiegel/sessions/, automatically pruning stale ones.
func ListSessions(homeDir string) ([]SessionRecord, error) {
	sessDir := filepath.Join(homeDir, "sessions")
	entries, err := os.ReadDir(sessDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var live []SessionRecord
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		full := filepath.Join(sessDir, e.Name())
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		var rec SessionRecord
		if json.Unmarshal(data, &rec) != nil {
			continue
		}
		if !pidAlive(rec.PID) {
			_ = os.Remove(full)
			if rec.SocketPath != "" {
				_ = os.Remove(rec.SocketPath)
			}
			continue
		}
		live = append(live, rec)
	}
	return live, nil
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// CallControlSocket sends an HTTP request to a running daemon's local Unix control socket.
func CallControlSocket(socketPath, method, endpoint string, body []byte) ([]byte, int, error) {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socketPath)
			},
		},
	}
	var bodyReader *strings.Reader
	if len(body) > 0 {
		bodyReader = strings.NewReader(string(body))
	} else {
		bodyReader = strings.NewReader("")
	}
	req, err := http.NewRequest(method, "http://unix"+endpoint, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	buf, err := readAllLimit(resp.Body, 4<<20)
	return buf, resp.StatusCode, err
}

func readAllLimit(r io.Reader, limit int64) ([]byte, error) {
	var out []byte
	buf := make([]byte, 4096)
	for int64(len(out)) < limit {
		n, err := r.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return out, err
		}
	}
	return out, nil
}

// NewLocalWebUIHandler creates the loopback-only local Web Inspector handler (AC-SEC-11).
// Strictly rejects any request with X-Forwarded-For or non-loopback Host header with 403.
func NewLocalWebUIHandler(homeDir string, rec SessionRecord) http.Handler {
	trashDir := filepath.Join(homeDir, "trash", config.ProjectSlug(rec.RootDir))
	stageStore := stage.NewStore(homeDir, rec.RootDir, rec.Project, trashDir)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Security Invariant 3 & AC-SEC-11: reject proxied or non-loopback Host requests.
		if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != "" {
			http.Error(w, "Forbidden: local inspector cannot be accessed through a proxy", http.StatusForbidden)
			return
		}
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !config.IsLoopbackHost(host) {
			http.Error(w, "Forbidden: non-loopback Host header", http.StatusForbidden)
			return
		}

		writeJSONResp := func(status int, v any) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			if status != http.StatusOK {
				w.WriteHeader(status)
			}
			_ = json.NewEncoder(w).Encode(v)
		}

		proxyCtrl := func(method, ep string, body []byte) {
			data, code, err := CallControlSocket(rec.SocketPath, method, ep, body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			if code >= 400 {
				w.WriteHeader(code)
			}
			_, _ = w.Write(data)
		}

		switch {
		case r.URL.Path == "/api/stats" && r.Method == http.MethodGet:
			proxyCtrl(http.MethodGet, "/stats", nil)
			return
		case r.URL.Path == "/api/prompt" && r.Method == http.MethodGet:
			proxyCtrl(http.MethodGet, "/prompt", nil)
			return
		case r.URL.Path == "/api/clear-activity" && r.Method == http.MethodPost:
			proxyCtrl(http.MethodPost, "/clear-activity", nil)
			return
		case r.URL.Path == "/api/history" && r.Method == http.MethodGet:
			txs, _ := txlog.ReadHistory(homeDir, rec.SessionID, 50)
			if txs == nil {
				txs = []txlog.Transaction{}
			}
			writeJSONResp(http.StatusOK, txs)
			return
		case r.URL.Path == "/api/undo" && r.Method == http.MethodPost:
			var body struct {
				TxID  string `json:"tx_id"`
				Force bool   `json:"force"`
			}
			_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
			txs, err := txlog.ReadHistory(homeDir, rec.SessionID, 100)
			if err != nil || len(txs) == 0 {
				writeJSONResp(http.StatusNotFound, map[string]any{"error": "no committed transactions to undo"})
				return
			}
			target := txs[0]
			if body.TxID != "" {
				found := false
				for _, tx := range txs {
					if tx.TxID == body.TxID {
						target = tx
						found = true
						break
					}
				}
				if !found {
					writeJSONResp(http.StatusNotFound, map[string]any{"error": "transaction not found"})
					return
				}
			}
			res, err := txlog.Undo(target, trashDir, false, body.Force)
			if err != nil {
				writeJSONResp(http.StatusConflict, map[string]any{"error": err.Error()})
				return
			}
			writeJSONResp(http.StatusOK, map[string]any{"tx_id": res.TxID, "actions": res.Actions})
			return
		case r.URL.Path == "/api/staged" && r.Method == http.MethodGet:
			tasks, err := stageStore.ListTasks()
			if err != nil {
				writeJSONResp(http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			if tasks == nil {
				tasks = []stage.TaskMeta{}
			}
			writeJSONResp(http.StatusOK, tasks)
			return
		case strings.HasPrefix(r.URL.Path, "/api/staged/"):
			rest := strings.TrimPrefix(r.URL.Path, "/api/staged/")
			taskID, action, ok := strings.Cut(rest, "/")
			if !ok || taskID == "" || !isValidTaskID(taskID) {
				writeJSONResp(http.StatusBadRequest, map[string]any{"error": "invalid task id"})
				return
			}
			switch {
			case action == "diff" && r.Method == http.MethodGet:
				diffText, meta, err := stageStore.DiffTask(taskID)
				if err != nil {
					writeJSONResp(http.StatusNotFound, map[string]any{"error": err.Error()})
					return
				}
				writeJSONResp(http.StatusOK, map[string]any{"task_id": taskID, "meta": meta, "diff": diffText})
				return
			case action == "apply" && r.Method == http.MethodPost:
				var body struct {
					Force bool `json:"force"`
				}
				_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
				applied, err := stageStore.ApplyTask(taskID, nil, body.Force)
				if err != nil {
					writeJSONResp(http.StatusConflict, map[string]any{"error": err.Error()})
					return
				}
				writeJSONResp(http.StatusOK, map[string]any{"task_id": taskID, "applied": applied})
				return
			case action == "discard" && r.Method == http.MethodPost:
				if err := stageStore.DiscardTask(taskID); err != nil {
					writeJSONResp(http.StatusInternalServerError, map[string]any{"error": err.Error()})
					return
				}
				writeJSONResp(http.StatusOK, map[string]any{"task_id": taskID, "discarded": true})
				return
			}
		case r.URL.Path == "/api/pause" && r.Method == http.MethodPost:
			proxyCtrl(http.MethodPost, "/pause", nil)
			return
		case r.URL.Path == "/api/resume" && r.Method == http.MethodPost:
			proxyCtrl(http.MethodPost, "/resume", nil)
			return
		case r.URL.Path == "/api/extend" && r.Method == http.MethodPost:
			var body struct {
				Duration string `json:"duration"`
			}
			_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
			dur := strings.TrimSpace(body.Duration)
			if dur == "" {
				dur = "1h"
			}
			payload, _ := json.Marshal(map[string]string{"duration": dur})
			proxyCtrl(http.MethodPost, "/extend", payload)
			return
		case r.URL.Path == "/api/rotate-token" && r.Method == http.MethodPost:
			proxyCtrl(http.MethodPost, "/rotate-token", []byte(`{"grace":"30s"}`))
			return
		case r.URL.Path == "/api/trash" && r.Method == http.MethodGet:
			type trashItem struct {
				Timestamp string `json:"timestamp"`
				Path      string `json:"path"`
				Size      int64  `json:"size"`
			}
			items := make([]trashItem, 0)
			if entries, err := os.ReadDir(trashDir); err == nil {
				for _, tsDir := range entries {
					if !tsDir.IsDir() {
						continue
					}
					tsName := tsDir.Name()
					base := filepath.Join(trashDir, tsName)
					_ = filepath.WalkDir(base, func(p string, d os.DirEntry, werr error) error {
						if werr != nil || d.IsDir() {
							return nil
						}
						rel, rerr := filepath.Rel(base, p)
						if rerr != nil {
							return nil
						}
						var sz int64
						if info, ierr := d.Info(); ierr == nil {
							sz = info.Size()
						}
						items = append(items, trashItem{
							Timestamp: tsName,
							Path:      filepath.ToSlash(rel),
							Size:      sz,
						})
						return nil
					})
				}
			}
			slices.SortFunc(items, func(a, b trashItem) int {
				if a.Timestamp != b.Timestamp {
					return strings.Compare(b.Timestamp, a.Timestamp)
				}
				return strings.Compare(a.Path, b.Path)
			})
			writeJSONResp(http.StatusOK, items)
			return
		case r.URL.Path == "/api/trash/restore" && r.Method == http.MethodPost:
			var body struct {
				Timestamp string `json:"timestamp"`
				Path      string `json:"path"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
				writeJSONResp(http.StatusBadRequest, map[string]any{"error": "invalid request body"})
				return
			}
			if !isValidTaskID(body.Timestamp) {
				writeJSONResp(http.StatusBadRequest, map[string]any{"error": "invalid timestamp"})
				return
			}
			rel, err := sandbox.ValidateRelPath(body.Path, false)
			if err != nil {
				writeJSONResp(http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			snapAbs := filepath.Join(trashDir, body.Timestamp, filepath.FromSlash(rel))
			liveAbs := filepath.Join(rec.RootDir, filepath.FromSlash(rel))
			if _, err := os.Stat(snapAbs); err != nil {
				writeJSONResp(http.StatusNotFound, map[string]any{"error": "trash snapshot not found"})
				return
			}
			if err := sandbox.CopyToTrash(snapAbs, liveAbs); err != nil {
				writeJSONResp(http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			writeJSONResp(http.StatusOK, map[string]any{"restored": true, "path": rel, "timestamp": body.Timestamp})
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, webInspectorHTML,
			html.EscapeString(rec.Project),
			html.EscapeString(config.Version),
			html.EscapeString(rec.Project),
			html.EscapeString(rec.Mode),
			html.EscapeString(rec.SessionID),
			html.EscapeString(rec.RootDir),
		)
	})
}

const webInspectorHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>spiegel — %s</title>
<style>
:root{--bg:#090d16;--surface:#0f1624;--card:#131c2e;--code-bg:#080c14;--chip-bg:#151f33;--border:#1e293b;--border-hi:#334155;--text:#e2e8f0;--muted:#94a3b8;--accent:#38bdf8;--cyan:#22d3ee;--green:#22c55e;--amber:#f59e0b;--red:#ef4444;--purple:#a78bfa;--row-hover:rgba(56,189,248,.05);--glow:rgba(56,189,248,.09)}
:root.light{--bg:#f8fafc;--surface:#ffffff;--card:#ffffff;--code-bg:#f1f5f9;--chip-bg:#e2e8f0;--border:#e2e8f0;--border-hi:#cbd5e1;--text:#0f172a;--muted:#475569;--accent:#0284c7;--cyan:#0891b2;--green:#16a34a;--amber:#d97706;--red:#dc2626;--purple:#7c3aed;--row-hover:rgba(2,132,199,.06);--glow:rgba(2,132,199,.06)}
*{box-sizing:border-box}
body{margin:0;font-family:ui-sans-serif,system-ui,-apple-system,Segoe UI,Roboto,sans-serif;background:radial-gradient(1200px 600px at 15%% -10%%,var(--glow),transparent 60%%),var(--bg);color:var(--text);line-height:1.45;min-height:100vh;transition:background .2s,color .2s}
.wrap{max-width:1260px;margin:0 auto;padding:1.25rem 1.25rem 3rem}
header{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:.9rem;margin-bottom:1rem;padding-bottom:.9rem;border-bottom:1px solid var(--border)}
.brand{display:flex;align-items:center;gap:.55rem;flex-wrap:wrap}
.logo{background:linear-gradient(135deg,var(--accent),var(--cyan));color:#06121e;font-weight:800;font-size:.92rem;padding:.26rem .64rem;border-radius:8px;letter-spacing:.01em}
.ver{font-size:.75rem;color:var(--muted);font-family:ui-monospace,SFMono-Regular,Menlo,monospace}
.badge{font-size:.73rem;font-weight:600;padding:.2rem .58rem;border-radius:999px;background:var(--chip-bg);color:var(--text);border:1px solid var(--border);display:inline-flex;align-items:center;gap:.35rem}
.badge.active{background:rgba(34,197,94,.14);color:var(--green);border-color:rgba(34,197,94,.35)}
.badge.paused{background:rgba(239,68,68,.15);color:var(--red);border-color:rgba(239,68,68,.35)}
.badge.mode{background:rgba(245,158,11,.14);color:var(--amber);border-color:rgba(245,158,11,.35)}
.dot{width:7px;height:7px;border-radius:50%%;background:currentColor;display:inline-block}
.badge.active .dot{animation:pulse 2s infinite}
@keyframes pulse{0%%,100%%{opacity:1;transform:scale(1)}50%%{opacity:.45;transform:scale(.82)}}
.actions{display:flex;flex-wrap:wrap;gap:.42rem;align-items:center}
button{cursor:pointer;background:var(--surface);color:var(--text);border:1px solid var(--border-hi);border-radius:8px;padding:.4rem .72rem;font-size:.8rem;font-weight:500;transition:all .15s}
button:hover{filter:brightness(1.08);border-color:var(--accent)}
button.primary{background:rgba(56,189,248,.16);border-color:rgba(56,189,248,.48);color:var(--accent)}
button.good{background:rgba(34,197,94,.14);border-color:rgba(34,197,94,.42);color:var(--green)}
button.warn{background:rgba(245,158,11,.14);border-color:rgba(245,158,11,.42);color:var(--amber)}
button.danger{background:rgba(239,68,68,.14);border-color:rgba(239,68,68,.42);color:var(--red)}
button.sm{padding:.24rem .54rem;font-size:.74rem}
.meta{font-size:.8rem;color:var(--muted);margin-bottom:1rem;display:flex;flex-wrap:wrap;gap:.45rem 1.15rem;align-items:center}
.meta code{color:var(--text);background:var(--chip-bg);padding:.12rem .42rem;border-radius:5px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace}
.offline{display:none;margin-bottom:1rem;padding:.65rem .95rem;border-radius:9px;background:rgba(239,68,68,.14);border:1px solid rgba(239,68,68,.42);color:var(--red);font-size:.83rem;font-weight:600}
.offline.show{display:block}
.toast{display:none;margin-bottom:1rem;padding:.6rem .9rem;border-radius:9px;background:rgba(56,189,248,.12);border:1px solid rgba(56,189,248,.38);font-size:.83rem;word-break:break-all}
.toast.ok{background:rgba(34,197,94,.12);border-color:rgba(34,197,94,.4);color:var(--green)}
.toast.err{background:rgba(239,68,68,.14);border-color:rgba(239,68,68,.42);color:var(--red)}
.toast.show{display:flex;justify-content:space-between;align-items:center;gap:.75rem}
.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(200px,1fr));gap:.75rem;margin-bottom:1.1rem}
.kpi{background:var(--card);border:1px solid var(--border);border-radius:12px;padding:.85rem 1rem;display:flex;flex-direction:column;justify-content:space-between;box-shadow:0 1px 2px rgba(0,0,0,.08)}
.kpi .lbl{font-size:.7rem;text-transform:uppercase;letter-spacing:.06em;color:var(--muted);display:flex;justify-content:space-between;align-items:center;gap:.4rem}
.kpi .val{font-size:1.32rem;font-weight:700;margin-top:.2rem;letter-spacing:-.01em}
.kpi .sub{font-size:.74rem;color:var(--muted);margin-top:.15rem}
.spark{width:100%%;height:26px;margin-top:.35rem;display:block}
.bar-wrap{height:6px;background:var(--border);border-radius:999px;overflow:hidden;margin-top:.4rem}
.bar{height:100%%;background:var(--green);transition:width .35s}
.tabs{display:flex;flex-wrap:wrap;gap:.4rem;margin-bottom:.85rem;align-items:center;justify-content:space-between}
.tab-group{display:flex;gap:.35rem;flex-wrap:wrap}
.tab{background:var(--surface);border:1px solid var(--border);color:var(--muted);padding:.42rem .85rem;border-radius:8px;font-size:.82rem;font-weight:600;cursor:pointer}
.tab.active{background:rgba(56,189,248,.16);border-color:rgba(56,189,248,.5);color:var(--accent)}
.tab .cnt{margin-left:.35rem;font-size:.72rem;background:rgba(148,163,184,.18);padding:.05rem .38rem;border-radius:999px}
.panel{background:var(--card);border:1px solid var(--border);border-radius:12px;margin-bottom:1rem;overflow:hidden;box-shadow:0 1px 2px rgba(0,0,0,.08)}
.panel-hd{display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:.6rem;padding:.72rem .95rem;border-bottom:1px solid var(--border);background:var(--surface)}
.panel-hd h2{margin:0;font-size:.92rem;font-weight:600}
.controls{display:flex;flex-wrap:wrap;gap:.4rem;align-items:center}
.pill-btn{background:var(--bg);border:1px solid var(--border-hi);color:var(--muted);border-radius:999px;padding:.2rem .6rem;font-size:.74rem}
.pill-btn.active{background:rgba(167,139,250,.18);border-color:rgba(167,139,250,.5);color:var(--purple)}
.filter{background:var(--bg);border:1px solid var(--border-hi);color:var(--text);border-radius:7px;padding:.3rem .6rem;font-size:.8rem;min-width:200px}
.filter:focus{outline:none;border-color:var(--accent)}
.table-wrap{overflow-x:auto;max-height:460px}
table{width:100%%;border-collapse:collapse;font-size:.81rem}
th,td{text-align:left;padding:.48rem .8rem;border-bottom:1px solid var(--border);white-space:nowrap}
th{position:sticky;top:0;background:var(--surface);color:var(--muted);font-weight:600;font-size:.72rem;text-transform:uppercase;letter-spacing:.04em;user-select:none}
th.sort{cursor:pointer}th.sort:hover{color:var(--text)}
body.compact th,body.compact td{padding:.26rem .65rem;font-size:.77rem}
.two-col{display:grid;grid-template-columns:repeat(auto-fit,minmax(320px,1fr));gap:.9rem;margin-bottom:1rem}
.kbd-grid{display:grid;grid-template-columns:auto 1fr;gap:.4rem .8rem;font-size:.82rem;margin-bottom:.8rem;align-items:center}
tbody tr{cursor:pointer}
tbody tr:hover td{background:var(--row-hover)}
tbody tr.selected td{background:rgba(56,189,248,.1)}
td.path{max-width:440px;overflow:hidden;text-overflow:ellipsis;font-family:ui-monospace,SFMono-Regular,Menlo,monospace}
.m-badge{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.74rem;font-weight:700;padding:.1rem .38rem;border-radius:4px}
.m-GET,.m-HEAD{background:rgba(56,189,248,.14);color:var(--accent)}
.m-PUT,.m-POST{background:rgba(245,158,11,.15);color:var(--amber)}
.m-DELETE{background:rgba(239,68,68,.16);color:var(--red)}
.st{font-weight:600;padding:.1rem .4rem;border-radius:4px;font-size:.75rem;font-family:ui-monospace,SFMono-Regular,Menlo,monospace}
.s2{background:rgba(34,197,94,.14);color:var(--green)}
.s3{background:rgba(56,189,248,.14);color:var(--accent)}
.s4{background:rgba(245,158,11,.15);color:var(--amber)}
.s5{background:rgba(239,68,68,.16);color:var(--red)}
.lat-fast{color:var(--green)}
.lat-med{color:var(--amber)}
.lat-slow{color:var(--red);font-weight:600}
.drawer{border-top:1px solid var(--border);background:var(--surface);padding:.8rem 1rem;display:flex;flex-wrap:wrap;gap:.6rem 1.4rem;align-items:center;font-size:.8rem}
.drawer code{background:var(--chip-bg);padding:.12rem .38rem;border-radius:4px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace}
.empty{padding:1.6rem;text-align:center;color:var(--muted);font-size:.84rem}
.diff-box{background:var(--code-bg);border-top:1px solid var(--border);padding:.8rem 1rem;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.78rem;overflow-x:auto;max-height:420px;line-height:1.45;white-space:pre}
.diff-add{color:var(--green);background:rgba(34,197,94,.1);display:block}
.diff-del{color:var(--red);background:rgba(239,68,68,.1);display:block}
.diff-hunk{color:var(--accent);display:block;font-weight:600}
.diff-hdr{color:var(--text);font-weight:700;display:block}
pre.prompt-pre{margin:0;padding:1rem;background:var(--code-bg);color:var(--text);font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.79rem;overflow-x:auto;white-space:pre-wrap;line-height:1.45}
.toggle-lbl{display:inline-flex;align-items:center;gap:.38rem;font-size:.78rem;color:var(--muted);cursor:pointer;user-select:none}
.modal-bg{position:fixed;inset:0;background:rgba(0,0,0,.55);display:flex;align-items:center;justify-content:center;z-index:50;padding:1rem}
.modal{background:var(--card);border:1px solid var(--border-hi);border-radius:12px;max-width:440px;width:100%%;padding:1.15rem 1.25rem;box-shadow:0 16px 40px rgba(0,0,0,.35)}
.modal h3{margin:0 0 .45rem;font-size:1rem}
.modal p{margin:0 0 1rem;font-size:.84rem;color:var(--muted)}
.modal-actions{display:flex;justify-content:flex-end;gap:.5rem}
.hidden{display:none!important}
.kbd{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.7rem;background:var(--chip-bg);border:1px solid var(--border-hi);border-radius:4px;padding:.05rem .32rem;color:var(--muted)}
</style></head>
<body><div class="wrap">
<header>
  <div class="brand">
    <span class="logo">spiegel</span>
    <span class="ver">v%s</span>
    <span class="badge">%s</span>
    <span class="badge mode">%s</span>
    <span id="statusBadge" class="badge active"><span class="dot"></span><span id="statusText">ACTIVE</span></span>
  </div>
  <div class="actions">
    <button id="btnCopyPrompt" class="primary" onclick="copyPrompt()">Copy Gemini Prompt</button>
    <button id="btnLive" onclick="toggleLive()">Live: ON</button>
    <button id="btnPause" class="warn" onclick="togglePause()">Pause</button>
    <button onclick="extendTTL('30m')">+30m</button>
    <button onclick="extendTTL('1h')">+1h</button>
    <button onclick="extendTTL('4h')">+4h</button>
    <button onclick="rotateToken()">Rotate Token</button>
    <button id="btnDensity" onclick="toggleDensity()" title="Toggle compact row density">Compact</button>
    <button id="btnTheme" onclick="toggleTheme()" title="Toggle light/dark theme">Theme</button>
    <button onclick="openHelpModal()" title="Keyboard shortcuts">?</button>
  </div>
</header>
<div class="meta">
  <span>Session: <code>%s</code></span>
  <span>Root: <code>%s</code></span>
  <span>URL: <code id="pubUrl">—</code> <button class="sm" onclick="copyUrl()" title="Copy public URL">Copy</button></span>
  <span>Uptime: <code id="uptime">—</code></span>
  <span style="margin-left:auto;font-size:.74rem">Shortcuts: <span class="kbd">1-6</span> tabs · <span class="kbd">/</span> filter · <span class="kbd">l</span> freeze · <span class="kbd">d</span> density · <span class="kbd">?</span> help</span>
</div>
<div id="offlineBanner" class="offline">Connection lost to spiegel daemon — retrying automatically...</div>
<div id="toast" class="toast"><span id="toastText"></span><button class="sm" onclick="document.getElementById('toast').classList.remove('show')">Dismiss</button></div>

<div class="grid">
  <div class="kpi">
    <div class="lbl"><span>Requests</span><span id="kAvgLat">avg 0ms · p95 0ms</span></div>
    <div class="val" id="kReqs">0</div>
    <div class="sub" id="kHit">304 hit: 0%% · Writes: 0 · Err: 0</div>
    <svg id="sparkSvg" class="spark" viewBox="0 0 120 26" preserveAspectRatio="none"></svg>
  </div>
  <div class="kpi">
    <div class="lbl"><span>Traffic</span></div>
    <div class="val" id="kTraffic">0 B</div>
    <div class="sub" id="kTrafficSub">In 0 B · Out 0 B</div>
  </div>
  <div class="kpi">
    <div class="lbl"><span>Hash Cache</span></div>
    <div class="val" id="kHashHit">—</div>
    <div class="sub" id="kHashSub">0 cached entries</div>
  </div>
  <div class="kpi">
    <div class="lbl"><span>TTL Remaining</span></div>
    <div class="val" id="kTTL">—</div>
    <div class="bar-wrap"><div id="ttlBar" class="bar" style="width:100%%"></div></div>
  </div>
  <div class="kpi">
    <div class="lbl"><span>Clients / Staged</span></div>
    <div class="val" id="kClients">0</div>
    <div class="sub" id="kSub">Conflicts: 0 · Staged: 0</div>
  </div>
</div>

<div class="tabs">
  <div class="tab-group">
    <button class="tab active" data-tab="activity" onclick="setTab('activity')">1. Activity <span id="cntAct" class="cnt">0</span></button>
    <button class="tab" data-tab="staged" onclick="setTab('staged')">2. Staged <span id="cntStaged" class="cnt">0</span></button>
    <button class="tab" data-tab="history" onclick="setTab('history')">3. Transactions <span id="cntHist" class="cnt">0</span></button>
    <button class="tab" data-tab="prompt" onclick="setTab('prompt')">4. Prompt &amp; Nix</button>
    <button class="tab" data-tab="clients" onclick="setTab('clients')">5. Clients &amp; Endpoints <span id="cntClients" class="cnt">0</span></button>
    <button class="tab" data-tab="trash" onclick="setTab('trash')">6. Trash <span id="cntTrash" class="cnt">0</span></button>
  </div>
</div>

<section id="tab-activity" class="panel">
  <div class="panel-hd">
    <h2>Live Activity</h2>
    <div class="controls">
      <button class="pill-btn active" data-kind="all" onclick="setKind('all')">All</button>
      <button class="pill-btn" data-kind="writes" onclick="setKind('writes')">Writes</button>
      <button class="pill-btn" data-kind="errors" onclick="setKind('errors')">Errors</button>
      <button class="pill-btn" data-kind="304" onclick="setKind('304')">304</button>
      <input id="actFilter" class="filter" placeholder="Filter path, method, IP, status..." oninput="renderActivity()">
      <button class="sm" onclick="exportActivity('json')">JSON</button>
      <button class="sm" onclick="exportActivity('csv')">CSV</button>
      <button class="sm" onclick="clearActivity()">Clear</button>
    </div>
  </div>
  <div class="table-wrap"><table>
    <thead><tr><th class="sort" onclick="sortAct('time')" id="th-time">Time ▼</th><th class="sort" onclick="sortAct('method')" id="th-method">Method</th><th class="sort" onclick="sortAct('path')" id="th-path">Path</th><th class="sort" onclick="sortAct('status')" id="th-status">Status</th><th class="sort" onclick="sortAct('size')" id="th-size">Size</th><th class="sort" onclick="sortAct('latency')" id="th-latency">Latency</th><th>Client</th></tr></thead>
    <tbody id="actBody"><tr><td colspan="7" class="empty">Waiting for requests...</td></tr></tbody>
  </table></div>
  <div id="actDrawer" class="drawer hidden"></div>
</section>

<section id="tab-staged" class="panel hidden">
  <div class="panel-hd">
    <h2>Staged Tasks</h2>
    <button class="sm" onclick="refreshStaged()">Refresh</button>
  </div>
  <div class="table-wrap"><table>
    <thead><tr><th>Task ID</th><th>Operations</th><th>Updated</th><th>Actions</th></tr></thead>
    <tbody id="stagedBody"><tr><td colspan="4" class="empty">No staged tasks. Start spiegel with <code>--mode stage</code> to isolate remote writes.</td></tr></tbody>
  </table></div>
  <div id="diffPanel" class="hidden">
    <div class="panel-hd">
      <h2 id="diffTitle">Diff Preview</h2>
      <div class="controls">
        <input id="diffFilter" class="filter" style="min-width:160px" placeholder="Filter diff lines..." oninput="renderDiffFiltered()">
        <button class="sm good" id="btnApplyDiff">Apply Task</button>
        <button class="sm danger" id="btnDiscardDiff">Discard</button>
        <button class="sm" onclick="document.getElementById('diffPanel').classList.add('hidden')">Close</button>
      </div>
    </div>
    <div id="diffBox" class="diff-box"></div>
  </div>
</section>

<section id="tab-history" class="panel hidden">
  <div class="panel-hd">
    <h2>Recent Committed Transactions</h2>
    <button class="sm warn" onclick="undoTx('')">Undo Latest</button>
  </div>
  <div class="table-wrap"><table>
    <thead><tr><th>TxID</th><th>Time</th><th>Method</th><th>Operations</th><th>Action</th></tr></thead>
    <tbody id="histBody"><tr><td colspan="5" class="empty">No committed transactions yet.</td></tr></tbody>
  </table></div>
</section>

<section id="tab-prompt" class="panel hidden">
  <div class="panel-hd">
    <h2>Live Gemini Task Prompt &amp; VM Nix Setup</h2>
    <div class="controls">
      <label class="toggle-lbl"><input type="checkbox" id="chkWithNix" onchange="updatePromptView()"> Include Nix VM auto-install</label>
      <button class="sm primary" onclick="copyPrompt()">Copy Full Prompt</button>
      <button class="sm" onclick="copyEnvSnippet()">Copy Shell Exports</button>
      <button class="sm" onclick="copyNixCmd()">Copy Nix One-Liner</button>
    </div>
  </div>
  <pre id="promptPre" class="prompt-pre">Loading live session prompt...</pre>
</section>

<section id="tab-clients" class="hidden">
  <div class="two-col">
    <div class="panel">
      <div class="panel-hd"><h2>Active Clients (15m window)</h2></div>
      <div class="table-wrap"><table>
        <thead><tr><th>Client IP</th><th>Requests</th><th>Traffic (In / Out)</th><th>Last Seen</th></tr></thead>
        <tbody id="clientsBody"><tr><td colspan="4" class="empty">No active clients yet.</td></tr></tbody>
      </table></div>
    </div>
    <div class="panel">
      <div class="panel-hd"><h2>Hot Endpoints (Recent Window)</h2></div>
      <div class="table-wrap"><table>
        <thead><tr><th>Method</th><th>Path</th><th>Hits</th><th>Err</th><th>Avg</th><th>Out</th></tr></thead>
        <tbody id="endpointsBody"><tr><td colspan="6" class="empty">No endpoint data yet.</td></tr></tbody>
      </table></div>
    </div>
  </div>
</section>

<section id="tab-trash" class="panel hidden">
  <div class="panel-hd">
    <h2>Soft-Deleted Trash Snapshots</h2>
    <div class="controls">
      <input id="trashFilter" class="filter" placeholder="Filter trashed path..." oninput="renderTrash()">
      <button class="sm" onclick="refreshTrash()">Refresh</button>
    </div>
  </div>
  <div class="table-wrap"><table>
    <thead><tr><th>Timestamp</th><th>Path</th><th>Size</th><th>Action</th></tr></thead>
    <tbody id="trashBody"><tr><td colspan="4" class="empty">Trash is empty.</td></tr></tbody>
  </table></div>
</section>

</div>
<div id="modalBg" class="modal-bg hidden" onclick="if(event.target===this)closeModal()">
  <div class="modal">
    <h3 id="modalTitle">Confirm Action</h3>
    <p id="modalBody"></p>
    <div class="modal-actions">
      <button onclick="closeModal()">Cancel</button>
      <button id="modalConfirmBtn" class="warn">Confirm</button>
    </div>
  </div>
</div>
<script>
let lastStats = null;
let liveRefresh = true;
let activeTab = 'activity';
let actKind = 'all';
let cachedPromptData = null;
let selectedRowIdx = -1;
let currentDiffRaw = '';
let modalAction = null;
let actSortKey = 'time';
let actSortDir = -1;
let trashItems = [];
let toastTimer = null;

function applyTheme(t){
  document.documentElement.classList.toggle('light', t==='light');
  document.getElementById('btnTheme').textContent = t==='light' ? 'Dark' : 'Light';
}
(function initTheme(){
  const saved = localStorage.getItem('spiegel-theme');
  const pref = saved || (window.matchMedia && window.matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark');
  applyTheme(pref);
})();
function toggleTheme(){
  const next = document.documentElement.classList.contains('light') ? 'dark' : 'light';
  localStorage.setItem('spiegel-theme', next);
  applyTheme(next);
}
function applyDensity(c){
  document.body.classList.toggle('compact', !!c);
  const b = document.getElementById('btnDensity');
  if(b) b.textContent = c ? 'Normal' : 'Compact';
}
(function initDensity(){ applyDensity(localStorage.getItem('spiegel-compact')==='1'); })();
function toggleDensity(){
  const next = !document.body.classList.contains('compact');
  localStorage.setItem('spiegel-compact', next ? '1' : '0');
  applyDensity(next);
}
function openHelpModal(){
  document.getElementById('modalTitle').textContent = 'Keyboard Shortcuts';
  document.getElementById('modalBody').innerHTML = '<div class="kbd-grid">' +
    '<span class="kbd">1 - 6</span><span>Switch inspector tabs</span>' +
    '<span class="kbd">/</span><span>Focus Activity filter</span>' +
    '<span class="kbd">l</span><span>Freeze / resume live refresh</span>' +
    '<span class="kbd">d</span><span>Toggle compact row density</span>' +
    '<span class="kbd">t</span><span>Toggle light / dark theme</span>' +
    '<span class="kbd">Esc</span><span>Close modal or blur search</span>' +
    '</div>';
  const btn = document.getElementById('modalConfirmBtn');
  btn.className = 'primary'; btn.textContent = 'Close';
  modalAction = null; btn.onclick = closeModal;
  document.getElementById('modalBg').classList.remove('hidden');
}

function openModal(title, body, btnClass, btnText, onConfirm){
  document.getElementById('modalTitle').textContent = title;
  document.getElementById('modalBody').textContent = body;
  const btn = document.getElementById('modalConfirmBtn');
  btn.className = btnClass || 'warn';
  btn.textContent = btnText || 'Confirm';
  modalAction = onConfirm;
  btn.onclick = async () => { const fn = modalAction; closeModal(); if(fn) await fn(); };
  document.getElementById('modalBg').classList.remove('hidden');
}
function closeModal(){ modalAction = null; document.getElementById('modalBg').classList.add('hidden'); }

function fmtBytes(b){if(!b)return'0 B';const u=['B','KB','MB','GB'];let i=0,v=b;while(v>=1024&&i<u.length-1){v/=1024;i++}return(v<10&&i?v.toFixed(1):Math.round(v))+' '+u[i]}
function fmtDur(s){if(s<=0)return'0s';const h=Math.floor(s/3600),m=Math.floor((s%%3600)/60),sec=s%%60;if(h)return h+'h '+m+'m';if(m)return m+'m '+sec+'s';return sec+'s'}
function showToast(msg, kind=''){const t=document.getElementById('toast');t.className='toast show '+(kind||'');document.getElementById('toastText').textContent=msg;if(toastTimer)clearTimeout(toastTimer);if(kind!=='err'){toastTimer=setTimeout(()=>t.classList.remove('show'),4500)}}
function stClass(c){return c>=500?'s5':c>=400?'s4':c>=300?'s3':'s2'}
function latClass(ms){return ms>=150?'lat-slow':ms>=25?'lat-med':'lat-fast'}
function esc(s){return String(s??'').replace(/[&<>"]/g,m=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[m]))}

function setTab(name){
  activeTab=name;
  document.querySelectorAll('.tab').forEach(b=>b.classList.toggle('active', b.dataset.tab===name));
  ['activity','staged','history','prompt','clients','trash'].forEach(t=>document.getElementById('tab-'+t).classList.toggle('hidden', t!==name));
  if(name==='staged') refreshStaged();
  if(name==='prompt') refreshPrompt();
  if(name==='trash') refreshTrash();
}

function setKind(k){
  actKind=k;
  selectedRowIdx=-1;
  document.getElementById('actDrawer').classList.add('hidden');
  document.querySelectorAll('.pill-btn').forEach(b=>b.classList.toggle('active', b.dataset.kind===k));
  renderActivity();
}

function toggleLive(){
  liveRefresh=!liveRefresh;
  document.getElementById('btnLive').textContent='Live: '+(liveRefresh?'ON':'PAUSED');
  if(liveRefresh) refresh();
}

function renderSparkline(arr){
  const svg=document.getElementById('sparkSvg');
  if(!arr||!arr.length){svg.innerHTML='';return}
  const mx=Math.max(1,...arr);
  const w=120/arr.length;
  svg.innerHTML=arr.map((v,i)=>{
    const h=Math.max(2, Math.round((v/mx)*24));
    const y=26-h;
    return ` + "`" + `<rect x="${(i*w+0.5).toFixed(1)}" y="${y}" width="${Math.max(1,w-1.2).toFixed(1)}" height="${h}" rx="1" fill="${v>0?'var(--accent)':'var(--border)'}"/>` + "`" + `;
  }).join('');
}

function sortAct(key){
  if(actSortKey===key) actSortDir=-actSortDir;
  else { actSortKey=key; actSortDir=(key==='time'||key==='latency'||key==='size'||key==='status')?-1:1; }
  ['time','method','path','status','size','latency'].forEach(k=>{
    const el=document.getElementById('th-'+k);
    if(!el) return;
    const base=k.charAt(0).toUpperCase()+k.slice(1);
    el.textContent=k===actSortKey ? base+(actSortDir>0?' ▲':' ▼') : base;
  });
  renderActivity();
}

function getFilteredActivity(){
  const q=(document.getElementById('actFilter').value||'').toLowerCase();
  const all=((lastStats&&lastStats.recent)||[]).slice().reverse();
  const rows=all.filter(r=>{
    if(actKind==='writes' && !(r.method==='PUT'||r.method==='DELETE'||(r.method==='POST'&&r.path!=='/stat'&&r.path!=='/archive/pull'&&r.path!=='/keepalive'))) return false;
    if(actKind==='errors' && r.status<400) return false;
    if(actKind==='304' && r.status!==304) return false;
    if(q && !(r.path+' '+r.method+' '+r.status+' '+(r.client_ip||'')+' '+(r.tx_id||'')).toLowerCase().includes(q)) return false;
    return true;
  });
  if(actSortKey==='time' && actSortDir===-1) return rows;
  return rows.sort((a,b)=>{
    let av, bv;
    if(actSortKey==='time'){ av=a.timestamp||''; bv=b.timestamp||''; }
    else if(actSortKey==='method'){ av=a.method||''; bv=b.method||''; }
    else if(actSortKey==='path'){ av=a.path||''; bv=b.path||''; }
    else if(actSortKey==='status'){ av=a.status||0; bv=b.status||0; }
    else if(actSortKey==='size'){ av=(a.bytes_in||0)+(a.bytes_out||0); bv=(b.bytes_in||0)+(b.bytes_out||0); }
    else if(actSortKey==='latency'){ av=a.duration_ms||0; bv=b.duration_ms||0; }
    if(av<bv) return -actSortDir;
    if(av>bv) return actSortDir;
    return 0;
  });
}

function inspectActivityRow(idx){
  const rows=getFilteredActivity();
  const r=rows[idx];
  const d=document.getElementById('actDrawer');
  if(!r || selectedRowIdx===idx){ selectedRowIdx=-1; d.classList.add('hidden'); renderActivity(); return; }
  selectedRowIdx=idx;
  const pub=(lastStats&&lastStats.public_url)||'';
  const curlCmd=` + "`" + `curl -fsS -X ${r.method} -H "Authorization: Bearer $SPIEGEL_TOKEN" "${pub}${r.path}"` + "`" + `;
  d.innerHTML=` + "`" + `<span><strong>Time:</strong> <code>${esc(r.timestamp)}</code></span><span><strong>Method:</strong> <code>${esc(r.method)}</code></span><span><strong>Path:</strong> <code>${esc(r.path)}</code></span><span><strong>In/Out:</strong> ${fmtBytes(r.bytes_in||0)} / ${fmtBytes(r.bytes_out||0)}</span><span><strong>Tx:</strong> <code>${esc(r.tx_id||'—')}</code></span><span style="margin-left:auto;display:flex;gap:.35rem"><button class="sm" onclick='copyText(${JSON.stringify(r.path)},"Copied path.")'>Copy Path</button><button class="sm primary" onclick='copyText(${JSON.stringify(curlCmd)},"Copied curl command.")'>Copy curl</button><button class="sm" onclick="inspectActivityRow(${idx})">Close</button></span>` + "`" + `;
  d.classList.remove('hidden');
  renderActivity();
}

function copyText(txt, msg){
  if(navigator.clipboard) navigator.clipboard.writeText(txt).catch(()=>{});
  showToast(msg||'Copied.','ok');
}

function renderActivity(){
  const tb=document.getElementById('actBody');
  const all=((lastStats&&lastStats.recent)||[]);
  document.getElementById('cntAct').textContent=all.length;
  const rows=getFilteredActivity();
  if(!rows.length){tb.innerHTML='<tr><td colspan="7" class="empty">No matching activity.</td></tr>';return}
  tb.innerHTML=rows.map((r,i)=>` + "`" + `<tr class="${i===selectedRowIdx?'selected':''}" onclick="inspectActivityRow(${i})"><td>${esc((r.timestamp||'').slice(11,19))}</td><td><span class="m-badge m-${esc(r.method)}">${esc(r.method)}</span></td><td class="path" title="${esc(r.path)}">${esc(r.path)}</td><td><span class="st ${stClass(r.status)}">${r.status}</span></td><td>${fmtBytes((r.bytes_out||0)+(r.bytes_in||0))}</td><td class="${latClass(r.duration_ms||0)}">${r.duration_ms}ms</td><td>${esc(r.client_ip)}</td></tr>` + "`" + `).join('');
}

function exportActivity(fmt){
  const rows=getFilteredActivity();
  let content, mime, ext;
  if(fmt==='csv'){
    const hdr='timestamp,method,path,status,bytes_in,bytes_out,duration_ms,client_ip,tx_id';
    const lines=rows.map(r=>[r.timestamp,r.method,JSON.stringify(r.path||''),r.status,r.bytes_in||0,r.bytes_out||0,r.duration_ms||0,r.client_ip||'',r.tx_id||''].join(','));
    content=[hdr,...lines].join('\n'); mime='text/csv'; ext='csv';
  }else{
    content=JSON.stringify(rows,null,2); mime='application/json'; ext='json';
  }
  const a=document.createElement('a');
  a.href=URL.createObjectURL(new Blob([content],{type:mime}));
  a.download='spiegel-activity.'+ext;
  a.click();
  URL.revokeObjectURL(a.href);
  showToast('Exported '+rows.length+' rows as '+ext.toUpperCase()+'.','ok');
}

function renderDiff(text, filterQ=''){
  if(!text) return '<span class="diff-hdr">(empty diff)</span>';
  const q=(filterQ||'').toLowerCase();
  const lines=text.split('\n').filter(l=>!q||l.toLowerCase().includes(q));
  if(!lines.length) return '<span class="diff-hdr">(no diff lines match filter)</span>';
  return lines.map(l=>{
    const e=esc(l);
    if(l.startsWith('+++')||l.startsWith('---')) return '<span class="diff-hdr">'+e+'</span>';
    if(l.startsWith('@@')) return '<span class="diff-hunk">'+e+'</span>';
    if(l.startsWith('+')) return '<span class="diff-add">'+e+'</span>';
    if(l.startsWith('-')) return '<span class="diff-del">'+e+'</span>';
    return e;
  }).join('\n');
}

function renderDiffFiltered(){
  document.getElementById('diffBox').innerHTML=renderDiff(currentDiffRaw, document.getElementById('diffFilter').value);
}

async function inspectStaged(taskId){
  const r=await fetch('/api/staged/'+encodeURIComponent(taskId)+'/diff').then(x=>x.json());
  if(r.error){showToast('Diff error: '+r.error,'err');return}
  currentDiffRaw=r.diff||'';
  document.getElementById('diffFilter').value='';
  document.getElementById('diffTitle').textContent='Diff — '+taskId;
  renderDiffFiltered();
  document.getElementById('btnApplyDiff').onclick=()=>applyStaged(taskId);
  document.getElementById('btnDiscardDiff').onclick=()=>discardStaged(taskId);
  document.getElementById('diffPanel').classList.remove('hidden');
}

function applyStaged(taskId){
  openModal('Apply Staged Task', 'Apply staged task "'+taskId+'" to the local working directory?', 'good', 'Apply', async ()=>{
    const res=await fetch('/api/staged/'+encodeURIComponent(taskId)+'/apply',{method:'POST',headers:{'Content-Type':'application/json'},body:'{}'});
    const data=await res.json();
    if(!res.ok){showToast('Apply failed: '+(data.error||res.status),'err');return}
    showToast('Applied '+taskId+' ('+(data.applied||[]).length+' file(s)).','ok');
    document.getElementById('diffPanel').classList.add('hidden');
    refreshStaged(); refresh();
  });
}

function discardStaged(taskId){
  openModal('Discard Staged Task', 'Permanently discard staged task "'+taskId+'"? This cannot be undone.', 'danger', 'Discard', async ()=>{
    const res=await fetch('/api/staged/'+encodeURIComponent(taskId)+'/discard',{method:'POST'});
    if(!res.ok){showToast('Discard failed','err');return}
    showToast('Discarded staged task '+taskId,'ok');
    document.getElementById('diffPanel').classList.add('hidden');
    refreshStaged(); refresh();
  });
}

async function refreshStaged(){
  try{
    const tasks=await fetch('/api/staged').then(r=>r.json());
    document.getElementById('cntStaged').textContent=(tasks||[]).length;
    const tb=document.getElementById('stagedBody');
    if(!tasks||!tasks.length){tb.innerHTML='<tr><td colspan="4" class="empty">No staged tasks. Start spiegel with <code>--mode stage</code> to isolate remote writes.</td></tr>';return}
    tb.innerHTML=tasks.map(t=>{
      const ops=Object.values(t.operations||{});
      const adds=ops.filter(o=>o.op==='create'||o.op==='put').length;
      const dels=ops.filter(o=>o.op==='delete').length;
      return ` + "`" + `<tr><td><code>${esc(t.task_id)}</code></td><td>${ops.length} op(s) <span class="st s2">+${adds}</span> <span class="st s5">-${dels}</span></td><td>${esc(t.updated_at)}</td><td><button class="sm primary" onclick="inspectStaged('${esc(t.task_id)}')">Diff</button> <button class="sm good" onclick="applyStaged('${esc(t.task_id)}')">Apply</button> <button class="sm danger" onclick="discardStaged('${esc(t.task_id)}')">Discard</button></td></tr>` + "`" + `;
    }).join('');
  }catch(e){}
}

function undoTx(txId){
  const label=txId||'latest transaction';
  openModal('Undo Transaction', 'Roll back '+label+'? Local files modified since will be protected.', 'warn', 'Roll Back', async ()=>{
    const res=await fetch('/api/undo',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({tx_id:txId})});
    const data=await res.json();
    if(!res.ok){showToast('Undo failed: '+(data.error||res.status),'err');return}
    showToast('Undid '+data.tx_id+' ('+(data.actions||[]).length+' action(s)).','ok');
    refresh();
  });
}

function buildPromptText(d){
  const withNix = document.getElementById('chkWithNix') && document.getElementById('chkWithNix').checked;
  const nixEnv = withNix ? 'SPIEGEL_ENSURE_NIX=1 ' : '';
  return [
    '=== GEMINI TASK PROMPT (copy & paste) ===',
    ` + "`" + `Live project access via spiegel: project="${d.project}"  mode=${d.mode}` + "`" + `,
    '',
    '1) Bootstrap (run once — saves URL, token & installs spiegel to PATH):',
    String.fromCharCode(96).repeat(3)+'bash',
    ` + "`" + `${nixEnv}SPIEGEL_URL="${d.url}" SPIEGEL_TOKEN="${d.token}" sh -c 'curl -fsS -H "Authorization: Bearer $SPIEGEL_TOKEN" "$SPIEGEL_URL/bootstrap.sh" | sh'` + "`" + `,
    'spiegel info && spiegel pull',
    String.fromCharCode(96).repeat(3),
    'Credentials are saved in ~/.spiegel/session.json — run spiegel commands directly without re-exporting env vars.',
    withNix ? 'Nix is automatically ensured on the VM (or run spiegel nix ensure anytime).' : 'Tip: Run spiegel nix ensure anytime on the VM to install & configure Nix (nix-portable).',
    '========================================='
  ].join('\n');
}

function updatePromptView(){
  if(cachedPromptData) document.getElementById('promptPre').textContent=buildPromptText(cachedPromptData);
}

async function refreshPrompt(){
  try{
    cachedPromptData=await fetch('/api/prompt').then(r=>r.json());
    updatePromptView();
  }catch(e){}
}

async function copyPrompt(){
  if(!cachedPromptData) await refreshPrompt();
  if(!cachedPromptData) return;
  copyText(buildPromptText(cachedPromptData), 'Copied live Gemini Task prompt to clipboard.');
}

async function copyEnvSnippet(){
  if(!cachedPromptData) await refreshPrompt();
  if(!cachedPromptData) return;
  copyText(` + "`" + `export SPIEGEL_URL="${cachedPromptData.url}"\nexport SPIEGEL_TOKEN="${cachedPromptData.token}"\n` + "`" + `, 'Copied SPIEGEL_URL & SPIEGEL_TOKEN exports.');
}

function copyNixCmd(){
  copyText('spiegel nix ensure', 'Copied "spiegel nix ensure" to clipboard.');
}
function copyUrl(){
  const u=(lastStats&&lastStats.public_url)||'';
  if(u) copyText(u, 'Copied URL: '+u);
}
function renderClientsAndEndpoints(s){
  const cs=(s&&s.client_stats)||[];
  document.getElementById('cntClients').textContent=cs.length;
  const cb=document.getElementById('clientsBody');
  if(!cs.length){ cb.innerHTML='<tr><td colspan="4" class="empty">No active clients yet.</td></tr>'; }
  else { cb.innerHTML=cs.map(c=>'<tr><td><code>'+esc(c.ip)+'</code></td><td>'+c.requests+'</td><td>↓'+fmtBytes(c.bytes_in)+' / ↑'+fmtBytes(c.bytes_out)+'</td><td>'+esc((c.last_seen||'').slice(11,19))+'</td></tr>').join(''); }
  const eps=(s&&s.top_endpoints)||[];
  const eb=document.getElementById('endpointsBody');
  if(!eps.length){ eb.innerHTML='<tr><td colspan="6" class="empty">No endpoint data yet.</td></tr>'; }
  else { eb.innerHTML=eps.map(e=>'<tr><td><span class="m-badge m-'+esc(e.method)+'">'+esc(e.method)+'</span></td><td class="path" title="'+esc(e.path)+'">'+esc(e.path)+'</td><td>'+e.count+'</td><td>'+(e.errors?'<span class="st s4">'+e.errors+'</span>':'0')+'</td><td class="'+latClass(e.avg_ms||0)+'">'+e.avg_ms+'ms</td><td>'+fmtBytes(e.bytes_out)+'</td></tr>').join(''); }
}
async function refreshTrash(){
  try{
    trashItems=await fetch('/api/trash').then(r=>r.json());
    document.getElementById('cntTrash').textContent=(trashItems||[]).length;
    renderTrash();
  }catch(e){}
}
function renderTrash(){
  const q=(document.getElementById('trashFilter').value||'').toLowerCase();
  const rows=(trashItems||[]).filter(t=>!q||(t.path+' '+t.timestamp).toLowerCase().includes(q));
  const tb=document.getElementById('trashBody');
  if(!rows.length){ tb.innerHTML='<tr><td colspan="4" class="empty">No matching trash snapshots.</td></tr>'; return; }
  tb.innerHTML=rows.map(t=>'<tr><td><code>'+esc(t.timestamp)+'</code></td><td class="path">'+esc(t.path)+'</td><td>'+fmtBytes(t.size)+'</td><td><button class="sm good" onclick='restoreTrash('+JSON.stringify(t.timestamp)+','+JSON.stringify(t.path)+')'>Restore</button></td></tr>').join('');
}
function restoreTrash(ts, p){
  openModal('Restore Trashed File', 'Restore "'+p+'" from snapshot '+ts+'?', 'good', 'Restore', async ()=>{
    const res=await fetch('/api/trash/restore',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({timestamp:ts,path:p})});
    const data=await res.json();
    if(!res.ok){ showToast('Restore failed: '+(data.error||res.status),'err'); return; }
    showToast('Restored '+p+' from '+ts,'ok');
    refreshTrash(); refresh();
  });
}

async function clearActivity(){
  await fetch('/api/clear-activity',{method:'POST'});
  selectedRowIdx=-1;
  document.getElementById('actDrawer').classList.add('hidden');
  showToast('Cleared activity feed.','ok');
  refresh();
}

async function refresh(){
  try{
    const res=await fetch('/api/stats');
    if(!res.ok) throw new Error('status '+res.status);
    const s=await res.json();
    document.getElementById('offlineBanner').classList.remove('show');
    lastStats=s;
    document.getElementById('pubUrl').textContent=s.public_url||'—';
    document.getElementById('uptime').textContent=fmtDur(s.uptime_seconds||0);
    const sb=document.getElementById('statusBadge');
    document.getElementById('statusText').textContent=s.paused?'PAUSED (503)':'ACTIVE';
    sb.className='badge '+(s.paused?'paused':'active');
    document.getElementById('btnPause').textContent=s.paused?'Resume':'Pause';
    document.getElementById('kReqs').textContent=s.requests_total;
    document.getElementById('kAvgLat').textContent=((s.req_per_sec||0).toFixed(1))+'/s · p50 '+(s.p50_latency_ms||0)+'ms · p95 '+(s.p95_latency_ms||0)+'ms';
    const hit=s.requests_total?((s.cache_304*100)/s.requests_total).toFixed(1):'0.0';
    document.getElementById('kHit').textContent='304 hit: '+hit+'%% · Writes: '+(s.writes_total||0)+' · Err: '+(s.errors_total||0);
    renderSparkline(s.req_sparkline);
    document.getElementById('kTraffic').textContent=fmtBytes((s.bytes_in||0)+(s.bytes_out||0));
    document.getElementById('kTrafficSub').textContent='In '+fmtBytes(s.bytes_in)+' · Out '+fmtBytes(s.bytes_out);
    const hcTot=(s.hash_cache_hits||0)+(s.hash_cache_misses||0);
    document.getElementById('kHashHit').textContent=hcTot?((s.hash_cache_hits*100)/hcTot).toFixed(0)+'%% hit':'—';
    document.getElementById('kHashSub').textContent=(s.hash_cache_entries||0)+' cached files';
    if(s.ttl_remaining_seconds>0){
      document.getElementById('kTTL').textContent=fmtDur(s.ttl_remaining_seconds);
      const tot=Math.max(s.ttl_total_seconds||7200, s.ttl_remaining_seconds);
      const pct=Math.max(0,Math.min(100,Math.round(s.ttl_remaining_seconds*100/tot)));
      const bar=document.getElementById('ttlBar');
      bar.style.width=pct+'%%';
      bar.style.background=pct<=10?'var(--red)':pct<=30?'var(--amber)':'var(--green)';
    }else{
      document.getElementById('kTTL').textContent='Unlimited';
      document.getElementById('ttlBar').style.width='100%%';
    }
    document.getElementById('kClients').textContent=(s.active_clients||[]).length;
    document.getElementById('kSub').textContent='Conflicts: '+s.conflicts+' · Staged: '+s.staged_tasks;
    document.getElementById('cntStaged').textContent=s.staged_tasks||0;
    renderActivity();
    renderClientsAndEndpoints(s);
    const h=await fetch('/api/history').then(r=>r.json());
    document.getElementById('cntHist').textContent=(h||[]).length;
    const hb=document.getElementById('histBody');
    if(!h||!h.length){hb.innerHTML='<tr><td colspan="5" class="empty">No committed transactions yet.</td></tr>'}
    else{hb.innerHTML=h.map(t=>` + "`" + `<tr><td><code>${esc(t.tx_id)}</code></td><td>${esc((t.timestamp||'').slice(0,19).replace('T',' '))}</td><td><span class="m-badge m-${esc(t.method)}">${esc(t.method)}</span></td><td class="path">${esc((t.ops||[]).map(o=>o.op+':'+o.path).join(', '))}</td><td><button class="sm warn" onclick="undoTx('${esc(t.tx_id)}')">Undo</button></td></tr>` + "`" + `).join('')}
  }catch(e){
    document.getElementById('offlineBanner').classList.add('show');
  }
}
async function togglePause(){
  const ep=(lastStats&&lastStats.paused)?'/api/resume':'/api/pause';
  await fetch(ep,{method:'POST'}); showToast(ep==='/api/pause'?'Session paused (503).':'Session resumed.','ok'); refresh();
}
async function extendTTL(dur){
  const r=await fetch('/api/extend',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({duration:dur||'1h'})}).then(r=>r.json());
  showToast('Extended TTL +'+(dur||'1h')+' (expires '+r.expires_at+')','ok'); refresh();
}
async function rotateToken(){
  const r=await fetch('/api/rotate-token',{method:'POST'}).then(r=>r.json());
  cachedPromptData=null;
  const cmd='export SPIEGEL_TOKEN="'+r.token+'"';
  copyText(cmd, 'Rotated token (30s grace, copied): '+cmd);
  refresh();
}
document.addEventListener('keydown',e=>{
  if(e.key==='Escape'&&!document.getElementById('modalBg').classList.contains('hidden')){closeModal();return}
  if(e.target.tagName==='INPUT'||e.target.tagName==='TEXTAREA'){if(e.key==='Escape')e.target.blur();return}
  if(e.key==='1') setTab('activity');
  else if(e.key==='2') setTab('staged');
  else if(e.key==='3') setTab('history');
  else if(e.key==='4') setTab('prompt');
  else if(e.key==='5') setTab('clients');
  else if(e.key==='6') setTab('trash');
  else if(e.key==='l') toggleLive();
  else if(e.key==='d') toggleDensity();
  else if(e.key==='t') toggleTheme();
  else if(e.key==='?') openHelpModal();
  else if(e.key==='/'){e.preventDefault();setTab('activity');document.getElementById('actFilter').focus()}
});
refresh(); setInterval(()=>{if(liveRefresh)refresh()}, 1500);
</script></body></html>`
