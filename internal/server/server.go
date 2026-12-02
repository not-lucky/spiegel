// Package server implements the spiegel HTTP API v1 daemon, authentication/TTL/pause middleware,
// multi-project routing, local Unix control socket, and loopback-only Web Inspector.
package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/idempotency"
	"github.com/spiegel-sync/spiegel/internal/pool"
	"github.com/spiegel-sync/spiegel/internal/ratelimit"
	"github.com/spiegel-sync/spiegel/internal/txlog"
)

// ActivityItem records a recent request for --tui and `spiegel ui`.
type ActivityItem struct {
	Timestamp string `json:"timestamp"`
	Method    string `json:"method"`
	Path      string `json:"path"`
	Status    int    `json:"status"`
	ClientIP  string `json:"client_ip"`
	TxID      string `json:"tx_id,omitempty"`
	Duration  int64  `json:"duration_ms"`
	BytesIn   int64  `json:"bytes_in,omitempty"`
	BytesOut  int64  `json:"bytes_out,omitempty"`
}

// ProjectStat summarizes an individual project served by the daemon.
type ProjectStat struct {
	Name        string   `json:"name"`
	Mode        string   `json:"mode"`
	RootDir     string   `json:"root_dir"`
	PublicURL   string   `json:"public_url"`
	StagedTasks int      `json:"staged_tasks"`
	Writable    []string `json:"writable,omitempty"`
}

// ClientStat summarizes recent activity from a single remote client IP.
type ClientStat struct {
	IP       string `json:"ip"`
	Requests int64  `json:"requests"`
	BytesIn  int64  `json:"bytes_in"`
	BytesOut int64  `json:"bytes_out"`
	LastSeen string `json:"last_seen"`
}

// EndpointStat summarizes hit count and latency for a hot endpoint in the recent window.
type EndpointStat struct {
	Method   string `json:"method"`
	Path     string `json:"path"`
	Count    int    `json:"count"`
	Errors   int    `json:"errors"`
	AvgMs    int64  `json:"avg_ms"`
	BytesOut int64  `json:"bytes_out"`
}

// StatsSnapshot holds live telemetry for `spiegel stats`, `--tui`, and `spiegel ui`.
type StatsSnapshot struct {
	SessionID     string         `json:"session_id"`
	ProjectName   string         `json:"project_name"`
	RootDir       string         `json:"root_dir"`
	Writable      []string       `json:"writable,omitempty"`
	Projects      []string       `json:"projects,omitempty"`
	ProjectStats  []ProjectStat  `json:"project_stats,omitempty"`
	Mode          string         `json:"mode"`
	Paused        bool           `json:"paused"`
	PublicURL     string         `json:"public_url"`
	UptimeSeconds int64          `json:"uptime_seconds"`
	TTLRemaining  int64          `json:"ttl_remaining_seconds"`
	TTLTotal      int64          `json:"ttl_total_seconds"`
	RequestsTotal    int64          `json:"requests_total"`
	WritesTotal      int64          `json:"writes_total"`
	Cache304         int64          `json:"cache_304"`
	ErrorsTotal      int64          `json:"errors_total"`
	AvgLatencyMs     int64          `json:"avg_latency_ms"`
	P50LatencyMs     int64          `json:"p50_latency_ms"`
	P95LatencyMs     int64          `json:"p95_latency_ms"`
	ReqPerSec        float64        `json:"req_per_sec"`
	HashCacheHits    int64          `json:"hash_cache_hits"`
	HashCacheMisses  int64          `json:"hash_cache_misses"`
	HashCacheEntries int            `json:"hash_cache_entries"`
	BytesIn          int64          `json:"bytes_in"`
	BytesOut         int64          `json:"bytes_out"`
	Conflicts        int64          `json:"conflicts"`
	ActiveClients    []string       `json:"active_clients"`
	ClientStats      []ClientStat   `json:"client_stats,omitempty"`
	TopEndpoints     []EndpointStat `json:"top_endpoints,omitempty"`
	StagedTasks      int            `json:"staged_tasks"`
	ReqSparkline     []int          `json:"req_sparkline"`
	Recent           []ActivityItem `json:"recent"`
}

type clientEntry struct {
	lastSeen time.Time
	requests int64
	bytesIn  int64
	bytesOut int64
}

// Server is the core spiegel HTTP daemon.
type Server struct {
	SessionID  string
	HomeDir    string
	Config     *config.Config
	Primary    *Project
	Projects   map[string]*Project // alias -> Project (for `spiegel up`)
	MultiHub   bool
	FunnelPath string

	Logger   *slog.Logger
	logFile  *os.File
	TxLogger *txlog.Logger

	rateLimiter *ratelimit.Limiter
	idempCache  *idempotency.Cache
	bwLimiter   *pool.BandwidthLimiter

	// Auth & rotation state (protected by authMu)
	authMu         sync.RWMutex
	activeToken    []byte
	prevToken      []byte
	prevTokenUntil time.Time

	// Monotonic TTL & idle state (protected by ttlMu)
	ttlMu          sync.RWMutex
	startedAt      time.Time
	deadline       time.Time // monotonic clock embedded in time.Time
	ttlTotal       time.Duration
	ttlDisabled    bool
	idleTimeout    time.Duration
	lastActivity   time.Time
	expired        atomic.Bool
	ttlWarnEmitted atomic.Bool

	// Pause & shutdown state
	paused     atomic.Bool
	shuttingDn atomic.Bool
	inFlight   sync.WaitGroup
	OnExpire   func() // called when TTLAction == shutdown

	// Telemetry
	reqTotal        atomic.Int64
	writesTotal     atomic.Int64
	cache304        atomic.Int64
	errorsTotal     atomic.Int64
	totalDurationMs atomic.Int64
	bytesIn         atomic.Int64
	bytesOut        atomic.Int64
	conflicts       atomic.Int64
	clientsMu       sync.Mutex
	clients         map[string]*clientEntry
	recentMu        sync.Mutex
	recent          []ActivityItem
	latRing         [128]int64
	latCount        int
	latPos          int
	sparkBuckets    [24]int
	sparkSec        [24]int64
	publicURL      atomic.Value // string
	boundAddr      string
	ctrlSocket     net.Listener
	ctrlSocketPath string
}

// New creates a new single-project or multi-project Server.
func New(cfg *config.Config, multiProjects map[string]*Project) (*Server, error) {
	if err := config.EnsureHomeLayout(cfg.Home); err != nil {
		return nil, err
	}
	var rb [4]byte
	_, _ = rand.Read(rb[:])
	sessionID := fmt.Sprintf("s_%x_%s", time.Now().UTC().Unix(), hex.EncodeToString(rb[:]))

	logPath := filepath.Join(cfg.Home, "logs", sessionID+".jsonl")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}

	var logOut io.Writer = logFile
	if !cfg.TUI {
		logOut = io.MultiWriter(os.Stderr, logFile)
	}
	lvl := parseSlogLevel(cfg.LogLevel)
	logger := slog.New(slog.NewJSONHandler(logOut, &slog.HandlerOptions{Level: lvl}))

	var primary *Project
	projects := make(map[string]*Project)
	multiHub := len(multiProjects) > 0
	if multiHub {
		for alias, p := range multiProjects {
			projects[alias] = p
			if primary == nil {
				primary = p
			}
		}
	} else {
		p, err := NewProject(cfg, sessionID, "")
		if err != nil {
			_ = logFile.Close()
			return nil, err
		}
		primary = p
	}

	now := time.Now()
	var deadline time.Time
	if cfg.TTL > 0 {
		deadline = now.Add(cfg.TTL)
	}

	s := &Server{
		SessionID:   sessionID,
		HomeDir:     cfg.Home,
		Config:      cfg,
		Primary:     primary,
		Projects:    projects,
		MultiHub:    multiHub,
		FunnelPath:  cfg.FunnelPath,
		Logger:      logger,
		logFile:     logFile,
		TxLogger:    txlog.NewLogger(cfg.Home, sessionID),
		rateLimiter: ratelimit.New(),
		idempCache:  idempotency.New(idempotency.DefaultMaxEntries, idempotency.DefaultTTL),
		bwLimiter:   pool.NewBandwidthLimiter(cfg.BandwidthLimit),
		activeToken: []byte(cfg.Token),
		startedAt:   now,
		deadline:    deadline,
		ttlTotal:    cfg.TTL,
		ttlDisabled: cfg.TTL <= 0,
		idleTimeout: cfg.IdleTimeout,
		lastActivity: now,
		clients:     make(map[string]*clientEntry),
	}
	s.publicURL.Store(cfg.PublicURL)
	return s, nil
}

// SetPublicURL updates the inferred/configured public URL.
func (s *Server) SetPublicURL(u string) {
	s.publicURL.Store(strings.TrimRight(u, "/"))
}

// PublicURL returns the current public URL (or fallback from Host header).
func (s *Server) PublicURL(r *http.Request) string {
	if v, ok := s.publicURL.Load().(string); ok && v != "" {
		return v
	}
	if r != nil && r.Host != "" {
		scheme := "https"
		if strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost") || strings.HasPrefix(r.Host, "[::1]") {
			scheme = "http"
		}
		return scheme + "://" + r.Host
	}
	return "http://" + s.boundAddr
}

// TTLRemaining returns (remainingSeconds, hasFiniteTTL, isExpired).
// Uses Go's monotonic clock embedded in time.Time (time.Until / time.Since).
func (s *Server) TTLRemaining() (int64, bool, bool) {
	if s.expired.Load() {
		return 0, true, true
	}
	s.ttlMu.RLock()
	ttlDis := s.ttlDisabled
	deadline := s.deadline
	idleTO := s.idleTimeout
	lastAct := s.lastActivity
	s.ttlMu.RUnlock()

	if ttlDis && idleTO <= 0 {
		return 0, false, false
	}

	var rem time.Duration
	hasFinite := false
	if !ttlDis {
		rem = time.Until(deadline)
		hasFinite = true
	}
	if idleTO > 0 {
		idleRem := idleTO - time.Since(lastAct)
		if !hasFinite || idleRem < rem {
			rem = idleRem
		}
		hasFinite = true
	}
	if rem <= 0 {
		s.expired.Store(true)
		return 0, true, true
	}
	return int64(rem.Seconds()), true, false
}

// ExtendTTL adds delta to the session deadline.
func (s *Server) ExtendTTL(delta time.Duration) time.Time {
	s.ttlMu.Lock()
	defer s.ttlMu.Unlock()
	if s.ttlDisabled {
		s.ttlDisabled = false
		s.deadline = time.Now().Add(delta)
	} else {
		base := s.deadline
		if time.Until(base) < 0 {
			base = time.Now()
		}
		s.deadline = base.Add(delta)
	}
	if rem := time.Until(s.deadline); rem > s.ttlTotal {
		s.ttlTotal = rem
	}
	s.lastActivity = time.Now()
	s.expired.Store(false)
	s.ttlWarnEmitted.Store(false)
	return s.deadline
}

// ActiveToken returns the current bearer token for local-only UX (TUI clipboard).
func (s *Server) ActiveToken() string {
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	return string(s.activeToken)
}

// RotateToken replaces the active bearer token with an optional grace window.
func (s *Server) RotateToken(grace time.Duration) (string, error) {
	newTok, err := config.GenerateToken()
	if err != nil {
		return "", err
	}
	s.authMu.Lock()
	if grace > 0 {
		s.prevToken = append([]byte(nil), s.activeToken...)
		s.prevTokenUntil = time.Now().Add(grace)
	} else {
		clear(s.prevToken)
		s.prevToken = nil
		s.prevTokenUntil = time.Time{}
	}
	s.activeToken = []byte(newTok)
	s.authMu.Unlock()
	return newTok, nil
}

// SetPaused pauses or resumes remote access and notifies SSE subscribers.
func (s *Server) SetPaused(p bool) {
	s.paused.Store(p)
	if p {
		// Wait briefly for in-flight commits to finish cleanly.
		done := make(chan struct{})
		go func() {
			s.inFlight.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	for _, proj := range s.allProjects() {
		proj.Events.BroadcastPaused(p)
	}
}

// StartBackground starts TTL watchdog and filesystem event watchers.
func (s *Server) StartBackground(ctx context.Context) {
	for _, p := range s.allProjects() {
		p.Events.StartWatcher(ctx, p.RootDir, p.Ignore, 300*time.Millisecond)
	}
	go s.ttlWatchdog(ctx)
}

func (s *Server) ttlWatchdog(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rem, finite, exp := s.TTLRemaining()
			if !finite {
				continue
			}
			if rem > 0 && rem <= 300 && s.ttlWarnEmitted.CompareAndSwap(false, true) {
				for _, p := range s.allProjects() {
					p.Events.BroadcastTTLWarning(rem)
				}
			}
			if exp {
				s.Logger.Warn("session_ttl_expired", "event", "ttl_expired", "action", string(s.Config.TTLAction))
				if s.Config.TTLAction == config.TTLActionShutdown && s.OnExpire != nil {
					s.OnExpire()
					return
				}
			}
		}
	}
}

// DrainAndClose waits up to 5s for in-flight commits and cleans up staging, sessions, and log files.
func (s *Server) DrainAndClose() {
	s.shuttingDn.Store(true)
	done := make(chan struct{})
	go func() {
		s.inFlight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	for _, p := range s.allProjects() {
		p.Cleanup()
	}
	s.cleanupSessionFiles()
	if s.logFile != nil {
		_ = s.logFile.Close()
	}
}

func (s *Server) allProjects() []*Project {
	if !s.MultiHub {
		return []*Project{s.Primary}
	}
	out := make([]*Project, 0, len(s.Projects))
	for _, p := range s.Projects {
		out = append(out, p)
	}
	return out
}

// Stats returns a live telemetry snapshot.
func (s *Server) Stats() StatsSnapshot {
	rem, _, _ := s.TTLRemaining()
	s.ttlMu.RLock()
	ttlTotal := int64(s.ttlTotal.Seconds())
	uptime := int64(time.Since(s.startedAt).Seconds())
	s.ttlMu.RUnlock()

	s.clientsMu.Lock()
	cutoff := time.Now().Add(-15 * time.Minute)
	clients := make([]string, 0, len(s.clients))
	clientStats := make([]ClientStat, 0, len(s.clients))
	for ip, ce := range s.clients {
		if ce.lastSeen.After(cutoff) {
			clients = append(clients, ip)
			clientStats = append(clientStats, ClientStat{
				IP:       ip,
				Requests: ce.requests,
				BytesIn:  ce.bytesIn,
				BytesOut: ce.bytesOut,
				LastSeen: ce.lastSeen.UTC().Format(time.RFC3339),
			})
		}
	}
	s.clientsMu.Unlock()
	slices.Sort(clients)
	slices.SortFunc(clientStats, func(a, b ClientStat) int {
		if b.Requests != a.Requests {
			if b.Requests > a.Requests {
				return 1
			}
			return -1
		}
		return strings.Compare(a.IP, b.IP)
	})

	nowBucket := time.Now().Unix() / 5
	spark := make([]int, 24)
	s.recentMu.Lock()
	rec := append([]ActivityItem(nil), s.recent...)
	p50Ms, p95Ms := computePercentiles(s.latRing[:s.latCount])
	for i := range 24 {
		target := nowBucket - int64(23-i)
		idx := int(target % 24)
		if idx < 0 {
			idx += 24
		}
		if s.sparkSec[idx] == target {
			spark[i] = s.sparkBuckets[idx]
		}
	}
	s.recentMu.Unlock()

	// Recent throughput over the last 30s (6 five-second buckets).
	var recent30s int
	for i := 18; i < 24; i++ {
		recent30s += spark[i]
	}
	reqPerSec := float64(recent30s) / 30.0
	topEndpoints := computeTopEndpoints(rec, 8)

	baseURL := strings.TrimRight(s.PublicURL(nil), "/")
	stagedCount := 0
	var hashHits, hashMisses int64
	hashEntries := 0
	var projNames []string
	var projStats []ProjectStat
	for _, p := range s.allProjects() {
		if p.Cache != nil {
			cs := p.Cache.Stats()
			hashHits += cs.Hits
			hashMisses += cs.Misses
			hashEntries += cs.Entries
		}
		pStaged := 0
		if tasks, err := p.Stage.ListTasks(); err == nil {
			pStaged = len(tasks)
			stagedCount += pStaged
		}
		pURL := baseURL
		pName := p.Name
		if p.Alias != "" {
			projNames = append(projNames, p.Alias)
			pName = p.Alias
			pURL = baseURL + "/p/" + p.Alias
		}
		projStats = append(projStats, ProjectStat{
			Name:        pName,
			Mode:        string(p.Mode),
			RootDir:     p.RootDir,
			PublicURL:   pURL,
			StagedTasks: pStaged,
			Writable:    p.Ignore.WritableGlobs(),
		})
	}
	slices.Sort(projNames)
	slices.SortFunc(projStats, func(a, b ProjectStat) int { return strings.Compare(a.Name, b.Name) })

	return StatsSnapshot{
		SessionID:     s.SessionID,
		ProjectName:   s.Primary.Name,
		RootDir:       s.Primary.RootDir,
		Writable:      s.Primary.Ignore.WritableGlobs(),
		Projects:      projNames,
		ProjectStats:  projStats,
		Mode:          string(s.Primary.Mode),
		Paused:        s.paused.Load(),
		PublicURL:     s.PublicURL(nil),
		UptimeSeconds: uptime,
		TTLRemaining:  rem,
		TTLTotal:      ttlTotal,
		RequestsTotal:    s.reqTotal.Load(),
		WritesTotal:      s.writesTotal.Load(),
		Cache304:         s.cache304.Load(),
		ErrorsTotal:      s.errorsTotal.Load(),
		AvgLatencyMs:     avgLatency(s.totalDurationMs.Load(), s.reqTotal.Load()),
		P50LatencyMs:     p50Ms,
		P95LatencyMs:     p95Ms,
		ReqPerSec:        reqPerSec,
		HashCacheHits:    hashHits,
		HashCacheMisses:  hashMisses,
		HashCacheEntries: hashEntries,
		BytesIn:          s.bytesIn.Load(),
		BytesOut:         s.bytesOut.Load(),
		Conflicts:        s.conflicts.Load(),
		ActiveClients:    clients,
		ClientStats:      clientStats,
		TopEndpoints:     topEndpoints,
		StagedTasks:      stagedCount,
		ReqSparkline:     spark,
		Recent:           rec,
	}
}

// ServeHTTP is the root HTTP handler implementing Auth -> RateLimit -> TTL -> Pause -> Routing -> Audit.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := txlog.NewRequestID()
	clientIP := ratelimit.ClientIP(r)
	w.Header().Set("X-Spiegel-Request-Id", reqID)
	s.reqTotal.Add(1)

	var bodyCounter *countingReadCloser
	if r.Body != nil && r.Body != http.NoBody {
		bodyCounter = &countingReadCloser{ReadCloser: r.Body}
		r.Body = bodyCounter
	}
	rw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	defer func() {
		durMs := time.Since(start).Milliseconds()
		var bytesIn int64
		if bodyCounter != nil {
			bytesIn = bodyCounter.n
		}
		if bytesIn > 0 {
			s.bytesIn.Add(bytesIn)
		}
		s.bytesOut.Add(rw.written)
		if rw.status == http.StatusNotModified {
			s.cache304.Add(1)
		}
		s.totalDurationMs.Add(durMs)
		if r.Method == http.MethodPut || r.Method == http.MethodDelete || (r.Method == http.MethodPost && r.URL.Path != "/stat" && r.URL.Path != "/archive/pull" && r.URL.Path != "/keepalive") {
			s.writesTotal.Add(1)
		}
		if rw.status >= 400 {
			s.errorsTotal.Add(1)
		}
		if rw.status == http.StatusConflict || rw.status == http.StatusPreconditionFailed {
			s.conflicts.Add(1)
		}
		txID := rw.Header().Get("X-Spiegel-Tx-Id")
		s.recordActivity(ActivityItem{
			Timestamp: start.UTC().Format(time.RFC3339),
			Method:    r.Method,
			Path:      r.URL.Path,
			Status:    rw.status,
			ClientIP:  clientIP,
			TxID:      txID,
			Duration:  durMs,
			BytesIn:   bytesIn,
			BytesOut:  rw.written,
		})
		// Audit log — NEVER log Authorization header or raw token!
		s.Logger.Info("http_request",
			"event", "http_request",
			"request_id", reqID,
			"tx_id", txID,
			"method", r.Method,
			"path", r.URL.Path,
			"status", rw.status,
			"duration_ms", durMs,
			"client_ip", clientIP,
			"task_id", r.Header.Get("X-Spiegel-Task-Id"),
			"bytes_in", bytesIn,
			"bytes_out", rw.written,
			"error_code", rw.errCode,
		)
	}()

	// 1. TTL check before token verification.
	remSec, hasFiniteTTL, isExpired := s.TTLRemaining()
	if isExpired {
		rw.Header().Set("WWW-Authenticate", "Bearer")
		s.writeError(rw, reqID, http.StatusUnauthorized, "TOKEN_EXPIRED", "Session TTL or idle timeout has elapsed", "Restart spiegel or run 'spiegel extend' locally.", "", nil)
		return
	}

	// 2. Rate-limit check (per-IP + global).
	if allowed, retryAfter := s.rateLimiter.Check(clientIP); !allowed {
		rw.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		s.writeError(rw, reqID, http.StatusTooManyRequests, "RATE_LIMITED", "Too many failed authentication attempts", "Wait for Retry-After seconds before retrying.", "", nil)
		return
	}

	// 3. Reject query-string tokens explicitly (T1 / AC-SEC-02).
	if r.URL.Query().Has("token") {
		fails := s.rateLimiter.RecordFailure(clientIP)
		s.Logger.Warn("auth_failed_query_token", "event", "auth_failure", "client_ip", clientIP, "method", r.Method, "path", r.URL.Path, "failures", fails)
		rw.Header().Set("WWW-Authenticate", "Bearer")
		s.writeError(rw, reqID, http.StatusUnauthorized, "UNAUTHORIZED", "Bearer token must be sent in Authorization header, never in query string", "Use: Authorization: Bearer $SPIEGEL_TOKEN", "", nil)
		return
	}

	// 4. Strict Authorization: Bearer <token> constant-time comparison.
	authHdr := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHdr, "Bearer ") || !s.verifyToken(authHdr[len("Bearer "):]) {
		fails := s.rateLimiter.RecordFailure(clientIP)
		s.Logger.Warn("auth_failed", "event", "auth_failure", "client_ip", clientIP, "method", r.Method, "path", r.URL.Path, "failures", fails)
		rw.Header().Set("WWW-Authenticate", "Bearer")
		s.writeError(rw, reqID, http.StatusUnauthorized, "UNAUTHORIZED", "Missing or invalid bearer token", "Set Authorization: Bearer $SPIEGEL_TOKEN", "", nil)
		return
	}

	// Auth succeeded: reset idle timer and track client IP.
	s.rateLimiter.RecordSuccess(clientIP)
	s.ttlMu.Lock()
	s.lastActivity = time.Now()
	s.ttlMu.Unlock()

	s.clientsMu.Lock()
	if ce, ok := s.clients[clientIP]; ok {
		ce.lastSeen = time.Now()
	} else {
		if len(s.clients) >= 128 {
			cutoff := time.Now().Add(-15 * time.Minute)
			for k, v := range s.clients {
				if v.lastSeen.Before(cutoff) {
					delete(s.clients, k)
				}
			}
		}
		s.clients[clientIP] = &clientEntry{lastSeen: time.Now()}
	}
	s.clientsMu.Unlock()

	if hasFiniteTTL {
		rw.Header().Set("X-Spiegel-TTL-Remaining", strconv.FormatInt(remSec, 10))
	}

	// Validate optional X-Spiegel-Task-Id header on any request.
	if taskID := r.Header.Get("X-Spiegel-Task-Id"); taskID != "" {
		if !isValidTaskID(taskID) {
			s.writeError(rw, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid X-Spiegel-Task-Id header", "Use 1-64 chars matching [a-zA-Z0-9._-].", "", nil)
			return
		}
	}

	// Resolve project & strip mount prefix.
	proj, routePath, rawRoutePath, ok := s.resolveProject(r.URL.Path, r.URL.RawPath)
	if !ok {
		s.writeError(rw, reqID, http.StatusNotFound, "NOT_FOUND", "Unknown project or endpoint", "", "", nil)
		return
	}

	// 5. Pause gate (GET /health always allowed).
	if s.paused.Load() && !(r.Method == http.MethodGet && routePath == "/health") {
		rw.Header().Set("Retry-After", "5")
		s.writeError(rw, reqID, http.StatusServiceUnavailable, "SERVICE_PAUSED", "Daemon is currently paused", "Run 'spiegel resume' locally or retry shortly.", "", nil)
		return
	}

	s.route(rw, r, proj, routePath, rawRoutePath, reqID, clientIP)
}

func (s *Server) verifyToken(presented string) bool {
	if presented == "" {
		return false
	}
	s.authMu.RLock()
	active := s.activeToken
	prev := s.prevToken
	prevUntil := s.prevTokenUntil
	s.authMu.RUnlock()

	if subtle.ConstantTimeCompare([]byte(presented), active) == 1 {
		return true
	}
	if len(prev) > 0 && time.Now().Before(prevUntil) {
		if subtle.ConstantTimeCompare([]byte(presented), prev) == 1 {
			return true
		}
	}
	return false
}

func (s *Server) resolveProject(urlPath, rawPath string) (*Project, string, string, bool) {
	if rawPath == "" {
		rawPath = urlPath
	}
	if s.MultiHub {
		if strings.HasPrefix(urlPath, "/p/") {
			rest := strings.TrimPrefix(urlPath, "/p/")
			alias, sub, hasSlash := strings.Cut(rest, "/")
			if p, ok := s.Projects[alias]; ok {
				if !hasSlash {
					sub = ""
				}
				rawRest := strings.TrimPrefix(rawPath, "/p/"+alias)
				if rawRest == "" {
					rawRest = "/"
				}
				return p, "/" + sub, rawRest, true
			}
			return nil, "", "", false
		}
		return s.Primary, urlPath, rawPath, true
	}

	if s.FunnelPath != "" && s.FunnelPath != "/" {
		if strings.HasPrefix(urlPath, s.FunnelPath+"/") || urlPath == s.FunnelPath {
			sub := strings.TrimPrefix(urlPath, s.FunnelPath)
			rawSub := strings.TrimPrefix(rawPath, s.FunnelPath)
			if sub == "" {
				sub = "/"
			}
			if rawSub == "" {
				rawSub = "/"
			}
			return s.Primary, sub, rawSub, true
		}
	}
	return s.Primary, urlPath, rawPath, true
}

func (s *Server) route(w *statusRecorder, r *http.Request, p *Project, routePath, rawRoutePath, reqID, clientIP string) {
	switch {
	case routePath == "/help" && r.Method == http.MethodGet:
		s.handleHelp(w, r, p)
	case routePath == "/bootstrap.sh" && r.Method == http.MethodGet:
		s.handleBootstrap(w, r)
	case routePath == "/client.py" && r.Method == http.MethodGet:
		s.handleClientPy(w, r)
	case routePath == "/install-nix.sh" && r.Method == http.MethodGet:
		s.handleInstallNix(w, r)
	case routePath == "/health" && r.Method == http.MethodGet:
		s.handleHealth(w, r, p)
	case routePath == "/keepalive" && r.Method == http.MethodPost:
		s.handleKeepalive(w, r)
	case routePath == "/manifest" && r.Method == http.MethodGet:
		s.handleManifest(w, r, p, reqID)
	case routePath == "/tree" && r.Method == http.MethodGet:
		s.handleTree(w, r, p, reqID)
	case routePath == "/stat" && r.Method == http.MethodPost:
		s.handleStat(w, r, p, reqID)
	case routePath == "/search" && r.Method == http.MethodGet:
		s.handleSearch(w, r, p, reqID)
	case routePath == "/diff" && r.Method == http.MethodGet:
		s.handleDiff(w, r, p, reqID)
	case routePath == "/events" && r.Method == http.MethodGet:
		s.handleEvents(w, r, p)
	case routePath == "/move" && r.Method == http.MethodPost:
		s.handleMove(w, r, p, reqID, clientIP)
	case routePath == "/archive/pull" && r.Method == http.MethodPost:
		s.handleArchivePull(w, r, p, reqID)
	case routePath == "/archive" && r.Method == http.MethodGet:
		s.handleArchiveGet(w, r, p, reqID)
	case routePath == "/archive" && r.Method == http.MethodPost:
		s.handleArchivePost(w, r, p, reqID, clientIP)
	case routePath == "/patch" && r.Method == http.MethodPost:
		s.handlePatch(w, r, p, reqID, clientIP)
	case strings.HasPrefix(routePath, "/files/"):
		rawRel := strings.TrimPrefix(rawRoutePath, "/files/")
		switch r.Method {
		case http.MethodHead, http.MethodGet:
			s.handleFileGet(w, r, p, rawRel, reqID, r.Method == http.MethodHead)
		case http.MethodPut:
			s.handleFilePut(w, r, p, rawRel, reqID, clientIP)
		case http.MethodDelete:
			s.handleFileDelete(w, r, p, rawRel, reqID, clientIP)
		default:
			s.writeError(w, reqID, http.StatusMethodNotAllowed, "INVALID_REQUEST", "Method not allowed", "", "", nil)
		}
	default:
		s.writeError(w, reqID, http.StatusNotFound, "NOT_FOUND", "Endpoint not found", "Run GET /help for available endpoints.", "", nil)
	}
}

func avgLatency(totalMs, count int64) int64 {
	if count <= 0 {
		return 0
	}
	return totalMs / count
}

func (s *Server) recordActivity(item ActivityItem) {
	bucket := time.Now().Unix() / 5
	idx := int(bucket % 24)
	if idx < 0 {
		idx += 24
	}
	s.recentMu.Lock()
	if s.sparkSec[idx] != bucket {
		s.sparkSec[idx] = bucket
		s.sparkBuckets[idx] = 0
	}
	s.sparkBuckets[idx]++
	s.latRing[s.latPos] = item.Duration
	s.latPos = (s.latPos + 1) % len(s.latRing)
	if s.latCount < len(s.latRing) {
		s.latCount++
	}
	if len(s.recent) < 200 {
		s.recent = append(s.recent, item)
	} else {
		copy(s.recent, s.recent[1:])
		s.recent[199] = item
	}
	s.recentMu.Unlock()

	s.clientsMu.Lock()
	if ce, ok := s.clients[item.ClientIP]; ok {
		ce.requests++
		ce.bytesIn += item.BytesIn
		ce.bytesOut += item.BytesOut
		ce.lastSeen = time.Now()
	}
	s.clientsMu.Unlock()
}

func computePercentiles(samples []int64) (p50, p95 int64) {
	if len(samples) == 0 {
		return 0, 0
	}
	var sorted [128]int64
	n := copy(sorted[:], samples)
	slices.Sort(sorted[:n])
	idx50 := max(0, min(n-1, (n*50+99)/100-1))
	idx95 := max(0, min(n-1, (n*95+99)/100-1))
	return sorted[idx50], sorted[idx95]
}

func computeTopEndpoints(recent []ActivityItem, limit int) []EndpointStat {
	if len(recent) == 0 || limit <= 0 {
		return nil
	}
	type agg struct {
		method   string
		path     string
		count    int
		errors   int
		totalMs  int64
		bytesOut int64
	}
	m := make(map[string]*agg, 16)
	for _, it := range recent {
		key := it.Method + " " + it.Path
		a, ok := m[key]
		if !ok {
			a = &agg{method: it.Method, path: it.Path}
			m[key] = a
		}
		a.count++
		if it.Status >= 400 {
			a.errors++
		}
		a.totalMs += it.Duration
		a.bytesOut += it.BytesOut
	}
	out := make([]EndpointStat, 0, len(m))
	for _, a := range m {
		out = append(out, EndpointStat{
			Method:   a.method,
			Path:     a.path,
			Count:    a.count,
			Errors:   a.errors,
			AvgMs:    a.totalMs / int64(a.count),
			BytesOut: a.bytesOut,
		})
	}
	slices.SortFunc(out, func(a, b EndpointStat) int {
		if b.Count != a.Count {
			if b.Count > a.Count {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Path, b.Path)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// ClearActivity clears the in-memory recent activity ring buffer (used by TUI [x]).
func (s *Server) ClearActivity() {
	s.recentMu.Lock()
	s.recent = nil
	s.recentMu.Unlock()
}

// --- Response & Error Helpers ---

type countingReadCloser struct {
	io.ReadCloser
	n int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n += int64(n)
	return n, err
}

type statusRecorder struct {
	http.ResponseWriter
	status  int
	written int64
	errCode string
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.written += int64(n)
	return n, err
}

func (r *statusRecorder) Flush() {
	if fl, ok := r.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := r.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (s *Server) writeJSON(w *statusRecorder, r *http.Request, status int, v any) []byte {
	data, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	s.writeCompressedBytes(w, r, status, data)
	return data
}

func (s *Server) writeCompressedBytes(w *statusRecorder, r *http.Request, status int, data []byte) {
	if len(data) > 512 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		buf := pool.GetBytesBuf()
		defer pool.PutBytesBuf(buf)
		gw := pool.GetGzipWriter(buf)
		_, _ = gw.Write(data)
		_ = gw.Close()
		pool.PutGzipWriter(gw)
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		w.WriteHeader(status)
		_, _ = w.Write(buf.Bytes())
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (s *Server) writeError(w *statusRecorder, reqID string, status int, code, msg, hint, path string, extra map[string]any) {
	w.errCode = code
	errObj := map[string]any{
		"code":       code,
		"message":    msg,
		"request_id": reqID,
	}
	if hint != "" {
		errObj["hint"] = hint
	}
	if path != "" {
		errObj["path"] = path
	}
	for k, v := range extra {
		errObj[k] = v
	}
	data, _ := json.Marshal(map[string]any{"error": errObj})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func parseSlogLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func isValidTaskID(s string) bool {
	if len(s) == 0 || len(s) > 64 || s == "." || s == ".." {
		return false
	}
	for i := range len(s) {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func etagMatches(hdr, sha string) bool {
	if hdr == "" {
		return false
	}
	target := `"` + sha + `"`
	for part := range strings.SplitSeq(hdr, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || p == target || p == "W/"+target || strings.Trim(p, `"`) == sha {
			return true
		}
	}
	return false
}

func isBinaryBytes(b []byte) bool {
	if len(b) > 8192 {
		b = b[:8192]
	}
	return bytes.IndexByte(b, 0) >= 0
}
