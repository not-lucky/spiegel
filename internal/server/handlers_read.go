package server

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/spiegel-sync/spiegel/internal/clientembed"
	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/hashcache"
	"github.com/spiegel-sync/spiegel/internal/ignore"
	"github.com/spiegel-sync/spiegel/internal/pool"
	"github.com/spiegel-sync/spiegel/internal/sandbox"
)

func (s *Server) handleHelp(w *statusRecorder, r *http.Request, p *Project) {
	baseURL := s.PublicURL(r)
	if p.Alias != "" {
		baseURL += "/p/" + p.Alias
	}
	rem, finite, _ := s.TTLRemaining()
	ttlText := "disabled"
	expiresAt := ""
	if finite {
		ttlText = fmt.Sprintf("%ds", rem)
		expiresAt = time.Now().UTC().Add(time.Duration(rem) * time.Second).Format(time.RFC3339)
	}
	writable := p.Ignore.WritableGlobs()

	if r.URL.Query().Get("format") == "json" {
		s.writeJSON(w, r, http.StatusOK, map[string]any{
			"service":          "spiegel",
			"protocol_version": config.ProtocolVersion,
			"project_name":     p.Name,
			"base_url":         baseURL,
			"mode":             string(p.Mode),
			"writable_globs":   writable,
			"paused":           s.paused.Load(),
			"ttl_remaining":    rem,
			"expires_at":       expiresAt,
			"limits": map[string]any{
				"max_file_size":     p.MaxFileSize,
				"max_archive_size":  p.MaxArchiveSize,
				"max_archive_files": p.MaxArchiveFiles,
			},
			"bootstrap": map[string]string{
				"install": `curl -fsS -H "Authorization: Bearer $SPIEGEL_TOKEN" "$SPIEGEL_URL/bootstrap.sh" | sh`,
				"pull":    "spiegel pull",
				"sync":    "spiegel sync",
			},
			"endpoints": []string{
				"GET /help", "GET /bootstrap.sh", "GET /client.py", "GET /install-nix.sh", "GET /health", "POST /keepalive",
				"GET /manifest", "GET /tree", "POST /stat", "GET /search", "GET /diff", "GET /events",
				"HEAD /files/{path}", "GET /files/{path}", "PUT /files/{path}", "DELETE /files/{path}",
				"POST /move", "GET /archive", "POST /archive/pull", "POST /archive", "POST /patch",
			},
		})
		return
	}

	writableLine := "all non-ignored paths"
	if len(writable) > 0 {
		writableLine = strings.Join(writable, ", ")
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "spiegel v%s (protocol %s) — project: %s\n", config.Version, config.ProtocolVersion, p.Name)
	fmt.Fprintf(&sb, "Base URL: %s | Mode: %s | Paused: %v\n", baseURL, p.Mode, s.paused.Load())
	fmt.Fprintf(&sb, "Writable: %s | TTL: %s (expires: %s)\n", writableLine, ttlText, expiresAt)
	fmt.Fprintf(&sb, "Limits: max_file=%dB max_archive=%dB max_files=%d\n\n", p.MaxFileSize, p.MaxArchiveSize, p.MaxArchiveFiles)
	sb.WriteString("FAST PATH (Recommended):\n")
	sb.WriteString("  curl -fsS -H \"Authorization: Bearer $SPIEGEL_TOKEN\" \"$SPIEGEL_URL/bootstrap.sh\" | sh\n")
	sb.WriteString("  spiegel pull && spiegel status && spiegel sync\n")
	sb.WriteString("  spiegel push-git --dry-run && spiegel push-git\n\n")
	sb.WriteString("RAW CURL FALLBACKS (always pass -H \"Authorization: Bearer $SPIEGEL_TOKEN\"):\n")
	sb.WriteString("  Health:   curl -fsS -H \"Authorization: Bearer $SPIEGEL_TOKEN\" \"$SPIEGEL_URL/health\"\n")
	sb.WriteString("  Recent:   curl -fsS -H \"Authorization: Bearer $SPIEGEL_TOKEN\" \"$SPIEGEL_URL/tree?sort=mtime&limit=20\"\n")
	sb.WriteString("  Stat:     curl -fsS -H \"Authorization: Bearer $SPIEGEL_TOKEN\" -d '{\"paths\":[\"README.md\"]}' \"$SPIEGEL_URL/stat\"\n")
	sb.WriteString("  Search:   curl -fsS -H \"Authorization: Bearer $SPIEGEL_TOKEN\" \"$SPIEGEL_URL/search?q=TODO&context=2\"\n")
	sb.WriteString("  Manifest: curl -fsS -H \"Authorization: Bearer $SPIEGEL_TOKEN\" \"$SPIEGEL_URL/manifest?format=sha256\"\n")
	sb.WriteString("  Archive:  curl -fsS -H \"Authorization: Bearer $SPIEGEL_TOKEN\" \"$SPIEGEL_URL/archive\" | tar -xzf -\n")
	sb.WriteString("  Pull sub: curl -fsS -H \"Authorization: Bearer $SPIEGEL_TOKEN\" -d '{\"paths\":[\"a.go\"]}' \"$SPIEGEL_URL/archive/pull?format=json\"\n")
	sb.WriteString("  Read:     curl -fsS -H \"Authorization: Bearer $SPIEGEL_TOKEN\" \"$SPIEGEL_URL/files/src/app.go?lines=1-50\"\n")
	sb.WriteString("  Write:    curl -fsS -X PUT -H \"Authorization: Bearer $SPIEGEL_TOKEN\" -H \"If-Match: \\\"<sha>\\\"\" -H \"Idempotency-Key: <id>\" --data-binary @file \"$SPIEGEL_URL/files/src/app.go\"\n")
	sb.WriteString("  Delete:   curl -fsS -X DELETE -H \"Authorization: Bearer $SPIEGEL_TOKEN\" -H \"If-Match: \\\"<sha>\\\"\" \"$SPIEGEL_URL/files/old.go\"\n")
	sb.WriteString("  Move:     curl -fsS -X POST -H \"Authorization: Bearer $SPIEGEL_TOKEN\" -d '{\"from\":\"a.go\",\"to\":\"b.go\"}' \"$SPIEGEL_URL/move\"\n")
	sb.WriteString("  Patch:    git diff | curl -fsS -X POST -H \"Authorization: Bearer $SPIEGEL_TOKEN\" -H \"Content-Type: text/x-diff\" --data-binary @- \"$SPIEGEL_URL/patch\"\n")
	sb.WriteString("  Bulk up:  tar -czf - src | curl -fsS -X POST -H \"Authorization: Bearer $SPIEGEL_TOKEN\" --data-binary @- \"$SPIEGEL_URL/archive?mode=merge&dry_run=true\"\n\n")
	sb.WriteString("NOTES:\n")
	sb.WriteString("  - Send If-Match/If-None-Match on writes; 412 returns live error.current and error.hint.\n")
	sb.WriteString("  - Pass X-Spiegel-Task-Id: <slug> to isolate writes in --mode stage and tag audit logs.\n")
	sb.WriteString("  - .spiegelignore, .syncignore, .spiegel.toml are read-only from remote (403 PROTECTED_FILE).\n")
	sb.WriteString("  - Secrets (.env, *.key, *.pem, .git/) and symlinks are strictly blocked server-side.\n")

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	s.writeCompressedBytes(w, r, http.StatusOK, []byte(sb.String()))
}

func (s *Server) handleBootstrap(w *statusRecorder, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(clientembed.BootstrapSh))
}

func (s *Server) handleClientPy(w *statusRecorder, r *http.Request) {
	etag := `"` + clientembed.ClientPySHA256 + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Spiegel-Protocol-Version", config.ProtocolVersion)
	if etagMatches(r.Header.Get("If-None-Match"), clientembed.ClientPySHA256) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "text/x-python; charset=utf-8")
	s.writeCompressedBytes(w, r, http.StatusOK, clientembed.ClientPy)
}

func (s *Server) handleInstallNix(w *statusRecorder, r *http.Request) {
	etag := `"` + clientembed.InstallNixShSHA256 + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Spiegel-Protocol-Version", config.ProtocolVersion)
	if etagMatches(r.Header.Get("If-None-Match"), clientembed.InstallNixShSHA256) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	s.writeCompressedBytes(w, r, http.StatusOK, clientembed.InstallNixSh)
}

func (s *Server) handleHealth(w *statusRecorder, r *http.Request, p *Project) {
	rem, finite, _ := s.TTLRemaining()
	s.ttlMu.RLock()
	startedAt := s.startedAt.UTC().Format(time.RFC3339)
	idleSec := int64(s.idleTimeout.Seconds())
	s.ttlMu.RUnlock()
	expiresAt := ""
	if finite {
		expiresAt = time.Now().UTC().Add(time.Duration(rem) * time.Second).Format(time.RFC3339)
	}
	writable := p.Ignore.WritableGlobs()
	if writable == nil {
		writable = []string{}
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"service":              "spiegel",
		"protocol_version":     config.ProtocolVersion,
		"project_name":         p.Name,
		"mode":                 string(p.Mode),
		"read_only":            p.Mode == config.ModeReadOnly,
		"writable_globs":       writable,
		"paused":               s.paused.Load(),
		"trash_enabled":        !p.HardDelete,
		"is_git":               p.IsGit,
		"capabilities":         []string{"patch", "move", "stat", "lines", "events", "stage", "idempotency", "nix"},
		"client_script_sha256": clientembed.ClientPySHA256,
		"install_nix_sha256":   clientembed.InstallNixShSHA256,
		"session": map[string]any{
			"started_at":            startedAt,
			"expires_at":            expiresAt,
			"ttl_remaining_seconds": rem,
			"idle_timeout_seconds":  idleSec,
			"ttl_action":            string(s.Config.TTLAction),
		},
		"limits": map[string]any{
			"max_file_size":     p.MaxFileSize,
			"max_archive_size":  p.MaxArchiveSize,
			"max_archive_files": p.MaxArchiveFiles,
		},
		"server_time": time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleKeepalive(w *statusRecorder, r *http.Request) {
	rem, finite, _ := s.TTLRemaining()
	expiresAt := ""
	if finite {
		expiresAt = time.Now().UTC().Add(time.Duration(rem) * time.Second).Format(time.RFC3339)
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"ok":                    true,
		"ttl_remaining_seconds": rem,
		"expires_at":            expiresAt,
	})
}

func (s *Server) handleManifest(w *statusRecorder, r *http.Request, p *Project, reqID string) {
	q := r.URL.Query()
	prefix, err := sandbox.ValidatePrefix(q.Get("prefix"))
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", "", nil)
		return
	}
	var sinceUnix int64
	if sv := q.Get("since"); sv != "" {
		sinceUnix, err = strconv.ParseInt(sv, 10, 64)
		if err != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid since timestamp", "", "", nil)
			return
		}
	}

	entries, totalBytes, manifestSHA, err := hashcache.WalkManifest(p.RootDir, p.Ignore, p.Cache, hashcache.FilterOptions{
		Prefix:      prefix,
		Glob:        q.Get("glob"),
		SinceUnix:   sinceUnix,
		MaxFileSize: p.MaxFileSize,
	})
	if err != nil {
		s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", "", nil)
		return
	}

	w.Header().Set("ETag", `"`+manifestSHA+`"`)
	if etagMatches(r.Header.Get("If-None-Match"), manifestSHA) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	format := q.Get("format")
	if format == "sha256" {
		var sb strings.Builder
		sb.Grow(len(entries) * 96)
		for _, e := range entries {
			if e.Oversized {
				continue
			}
			sb.WriteString(e.SHA256)
			sb.WriteString("  ")
			sb.WriteString(e.Path)
			sb.WriteByte('\n')
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		s.writeCompressedBytes(w, r, http.StatusOK, []byte(sb.String()))
		return
	}

	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"manifest_sha256": manifestSHA,
		"file_count":      len(entries),
		"total_bytes":     totalBytes,
		"files":           entries,
	})
}

func (s *Server) handleTree(w *statusRecorder, r *http.Request, p *Project, reqID string) {
	q := r.URL.Query()
	prefix, err := sandbox.ValidatePrefix(q.Get("prefix"))
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", "", nil)
		return
	}
	depth, limit := 0, 0
	var sinceUnix int64
	if v := q.Get("depth"); v != "" {
		if depth, err = strconv.Atoi(v); err != nil || depth < 0 {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid depth", "", "", nil)
			return
		}
	}
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 0 {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid limit", "", "", nil)
			return
		}
	}
	if v := q.Get("since"); v != "" {
		if sinceUnix, err = strconv.ParseInt(v, 10, 64); err != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid since", "", "", nil)
			return
		}
	}

	entries, totalBytes, err := hashcache.WalkTree(p.RootDir, p.Ignore, hashcache.FilterOptions{
		Prefix:    prefix,
		Glob:      q.Get("glob"),
		Depth:     depth,
		SinceUnix: sinceUnix,
	})
	if err != nil {
		s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", "", nil)
		return
	}

	sortBy := q.Get("sort")
	switch sortBy {
	case "mtime":
		slices.SortFunc(entries, func(a, b hashcache.TreeEntry) int {
			if b.MtimeUnix != a.MtimeUnix {
				if b.MtimeUnix > a.MtimeUnix {
					return 1
				}
				return -1
			}
			return strings.Compare(a.Path, b.Path)
		})
	case "size":
		slices.SortFunc(entries, func(a, b hashcache.TreeEntry) int {
			if b.Size != a.Size {
				if b.Size > a.Size {
					return 1
				}
				return -1
			}
			return strings.Compare(a.Path, b.Path)
		})
	default:
		slices.SortFunc(entries, func(a, b hashcache.TreeEntry) int {
			return strings.Compare(a.Path, b.Path)
		})
	}
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}

	// Lightweight tree ETag from metadata (zero-alloc scratch buffer + pooled hasher)
	h := pool.GetSHA256()
	defer pool.PutSHA256(h)
	scratch := make([]byte, 0, 128)
	for _, e := range entries {
		scratch = append(scratch[:0], e.Path...)
		scratch = append(scratch, ':')
		scratch = strconv.AppendInt(scratch, e.Size, 10)
		scratch = append(scratch, ':')
		scratch = strconv.AppendInt(scratch, e.MtimeUnix, 10)
		scratch = append(scratch, '\n')
		_, _ = h.Write(scratch)
	}
	var sumBuf [32]byte
	etag := hex.EncodeToString(h.Sum(sumBuf[:0]))
	w.Header().Set("ETag", `"`+etag+`"`)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"prefix":      prefix,
		"file_count":  len(entries),
		"total_bytes": totalBytes,
		"entries":     entries,
	})
}

func (s *Server) handleStat(w *statusRecorder, r *http.Request, p *Project, reqID string) {
	var body struct {
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid JSON body", "", "", nil)
		return
	}
	if len(body.Paths) > 500 {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Maximum 500 paths per /stat request", "", "", nil)
		return
	}
	p.Ignore.ReloadIfNeeded()

	entries := make(map[string]any, len(body.Paths))
	for _, raw := range body.Paths {
		rel, err := sandbox.ValidateRelPath(raw, false)
		if err != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", raw, nil)
			return
		}
		// Pre-filesystem ignore check (zero existence oracle!)
		if p.Ignore.IsIgnored(rel, false) {
			entries[rel] = map[string]any{"exists": false, "ignored": true}
			continue
		}
		st, err := sandbox.InspectTarget(p.RootDir, rel)
		if err != nil {
			entries[rel] = map[string]any{"exists": false}
			continue
		}
		if st == nil {
			entries[rel] = map[string]any{"exists": false}
			continue
		}
		sha, herr := p.Cache.HashFile(p.RootDir, rel, st)
		if herr != nil {
			entries[rel] = map[string]any{"exists": false}
			continue
		}
		entries[rel] = map[string]any{
			"exists": true,
			"sha256": sha,
			"size":   st.Size(),
			"mode":   sandbox.FormatMode(st.Mode()),
			"mtime":  st.ModTime().UTC().Format(time.RFC3339),
		}
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) handleSearch(w *statusRecorder, r *http.Request, p *Project, reqID string) {
	q := r.URL.Query()
	query := q.Get("q")
	if query == "" {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Missing required query parameter 'q'", "", "", nil)
		return
	}
	prefix, err := sandbox.ValidatePrefix(q.Get("prefix"))
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", "", nil)
		return
	}
	isRegex := q.Get("regex") == "true"
	caseInsens := q.Get("case_insensitive") == "true"
	filesOnly := q.Get("files_only") == "true"
	ctxLines := 0
	if v := q.Get("context"); v != "" {
		ctxLines, _ = strconv.Atoi(v)
		ctxLines = max(0, min(ctxLines, 5))
	}
	maxResults := 100
	if v := q.Get("max_results"); v != "" {
		if mr, err := strconv.Atoi(v); err == nil && mr > 0 {
			maxResults = min(mr, 1000)
		}
	}

	var re *regexp.Regexp
	if isRegex {
		pat := query
		if caseInsens {
			pat = "(?i)" + pat
		}
		re, err = regexp.Compile(pat)
		if err != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid regex: "+err.Error(), "", "", nil)
			return
		}
	}
	searchStart := time.Now()
	lowerQuery := strings.ToLower(query)
	queryBytes := []byte(query)

	entries, _, err := hashcache.WalkTree(p.RootDir, p.Ignore, hashcache.FilterOptions{
		Prefix: prefix,
		Glob:   q.Get("glob"),
	})
	if err != nil {
		s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", "", nil)
		return
	}
	slices.SortFunc(entries, func(a, b hashcache.TreeEntry) int {
		return strings.Compare(a.Path, b.Path)
	})

	type searchMatch struct {
		Path   string   `json:"path"`
		Line   int      `json:"line,omitempty"`
		Text   string   `json:"text,omitempty"`
		Before []string `json:"before,omitempty"`
		After  []string `json:"after,omitempty"`
	}

	const maxSearchFileSize = 2 * 1024 * 1024
	workers := min(max(runtime.GOMAXPROCS(0), 2), max(len(entries), 1))
	fileResults := make([][]searchMatch, len(entries))
	jobs := make(chan int, len(entries))
	for i := range entries {
		if entries[i].Size > 0 && entries[i].Size <= maxSearchFileSize {
			jobs <- i
		}
	}
	close(jobs)

	var approxFound atomic.Int64
	stopThreshold := int64(maxResults) * 2
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for idx := range jobs {
				if approxFound.Load() >= stopThreshold {
					continue
				}
				e := entries[idx]
				f, _, ferr := sandbox.OpenRegularFile(p.RootDir, e.Path)
				if ferr != nil {
					continue
				}
				data, rerr := io.ReadAll(io.LimitReader(f, maxSearchFileSize+1))
				_ = f.Close()
				if rerr != nil || len(data) > maxSearchFileSize || isBinaryBytes(data) || !utf8.Valid(data) {
					continue
				}
				// Fast-path: skip line splitting entirely when literal query is absent from the file.
				if re == nil && !caseInsens && !bytes.Contains(data, queryBytes) {
					continue
				}
				lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
				var local []searchMatch
				for li, line := range lines {
					var matched bool
					if re != nil {
						matched = re.MatchString(line)
					} else if caseInsens {
						matched = strings.Contains(strings.ToLower(line), lowerQuery)
					} else {
						matched = strings.Contains(line, query)
					}
					if !matched {
						continue
					}
					if filesOnly {
						local = append(local, searchMatch{Path: e.Path})
						break
					}
					sm := searchMatch{Path: e.Path, Line: li + 1, Text: line}
					if ctxLines > 0 {
						bStart := max(0, li-ctxLines)
						aEnd := min(len(lines), li+1+ctxLines)
						sm.Before = append([]string(nil), lines[bStart:li]...)
						sm.After = append([]string(nil), lines[li+1:aEnd]...)
					}
					local = append(local, sm)
				}
				if len(local) > 0 {
					approxFound.Add(int64(len(local)))
					fileResults[idx] = local
				}
			}
		})
	}
	wg.Wait()

	matches := make([]searchMatch, 0, min(maxResults, 64))
	truncated := false
	for _, list := range fileResults {
		for _, m := range list {
			if len(matches) >= maxResults {
				truncated = true
				break
			}
			matches = append(matches, m)
		}
		if truncated {
			break
		}
	}

	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"query":          query,
		"truncated":      truncated,
		"files_searched": len(entries),
		"elapsed_ms":     time.Since(searchStart).Milliseconds(),
		"matches":        matches,
	})
}

func (s *Server) handleDiff(w *statusRecorder, r *http.Request, p *Project, reqID string) {
	q := r.URL.Query()
	if taskID := q.Get("task_id"); taskID != "" && p.Mode == config.ModeStage {
		diffText, meta, err := p.Stage.DiffTask(taskID)
		if err != nil {
			s.writeError(w, reqID, http.StatusNotFound, "NOT_FOUND", "Staged task not found", "", "", nil)
			return
		}
		s.writeJSON(w, r, http.StatusOK, map[string]any{
			"is_git":  p.IsGit,
			"staged":  true,
			"task_id": taskID,
			"meta":    meta,
			"patch":   diffText,
		})
		return
	}

	if !p.IsGit {
		s.writeJSON(w, r, http.StatusOK, map[string]any{"is_git": false})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	branchOut, _ := exec.CommandContext(ctx, "git", "-C", p.RootDir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	statusOut, _ := exec.CommandContext(ctx, "git", "-C", p.RootDir, "status", "--porcelain").Output()

	p.Ignore.ReloadIfNeeded()
	var filteredStatus []string
	var allowedPaths []string
	for line := range strings.SplitSeq(string(statusOut), "\n") {
		if len(line) < 4 {
			continue
		}
		rel := strings.TrimSpace(line[3:])
		if idx := strings.Index(rel, " -> "); idx >= 0 {
			rel = rel[idx+4:]
		}
		if p.Ignore.IsIgnored(rel, false) {
			continue
		}
		filteredStatus = append(filteredStatus, line)
		allowedPaths = append(allowedPaths, rel)
	}

	diffArgs := []string{"-C", p.RootDir, "diff"}
	if q.Get("stat") == "true" {
		diffArgs = append(diffArgs, "--stat")
	}
	if base := q.Get("base"); base != "" {
		if strings.HasPrefix(base, "-") {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid git base ref", "", "", nil)
			return
		}
		diffArgs = append(diffArgs, base)
	}
	diffArgs = append(diffArgs, "--")
	if filterPath := q.Get("path"); filterPath != "" {
		rel, err := sandbox.ValidateRelPath(filterPath, false)
		if err != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", filterPath, nil)
			return
		}
		if p.Ignore.IsIgnored(rel, false) {
			s.writeError(w, reqID, http.StatusForbidden, "PATH_IGNORED", "Path is ignored", "", rel, nil)
			return
		}
		diffArgs = append(diffArgs, rel)
	} else if len(allowedPaths) > 0 {
		diffArgs = append(diffArgs, allowedPaths...)
	}

	var diffOut []byte
	if filterPath := q.Get("path"); filterPath != "" || len(allowedPaths) > 0 {
		diffOut, _ = exec.CommandContext(ctx, "git", diffArgs...).Output()
	}

	resp := map[string]any{
		"is_git": true,
		"branch": strings.TrimSpace(string(branchOut)),
		"status": filteredStatus,
	}
	if q.Get("stat") == "true" {
		resp["diff_stat"] = string(diffOut)
	} else {
		resp["patch"] = string(diffOut)
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

func (s *Server) handleEvents(w *statusRecorder, r *http.Request, p *Project) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	w.Flush()

	ch, unsub := p.Events.Subscribe()
	defer unsub()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = io.WriteString(w, ": keepalive\n\n")
			w.Flush()
		case ev := <-ch:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, ev.Data)
			w.Flush()
		}
	}
}

func (s *Server) handleFileGet(w *statusRecorder, r *http.Request, p *Project, rawRel, reqID string, headOnly bool) {
	rel, err := sandbox.DecodeAndValidateURLPath(rawRel)
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", rawRel, nil)
		return
	}
	p.Ignore.ReloadIfNeeded()
	if p.Ignore.IsIgnored(rel, false) {
		s.writeError(w, reqID, http.StatusForbidden, "PATH_IGNORED", "Path matches ignore rules", "", rel, nil)
		return
	}

	f, st, err := sandbox.OpenRegularFile(p.RootDir, rel)
	if err != nil {
		s.writeSandboxErr(w, reqID, err, rel)
		return
	}
	defer f.Close()

	if st.Size() > p.MaxFileSize {
		s.writeError(w, reqID, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "File exceeds max_file_size", "", rel, nil)
		return
	}

	sha, err := p.Cache.HashFile(p.RootDir, rel, st)
	if err != nil {
		s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
		return
	}

	etag := `"` + sha + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Spiegel-Mode", sandbox.FormatMode(st.Mode()))
	w.Header().Set("X-Spiegel-Mtime", st.ModTime().UTC().Format(time.RFC3339))

	if etagMatches(r.Header.Get("If-None-Match"), sha) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	linesParam := r.URL.Query().Get("lines")
	rangeHdr := r.Header.Get("Range")
	if linesParam != "" && rangeHdr != "" {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "?lines= and Range header are mutually exclusive", "", rel, nil)
		return
	}

	if linesParam != "" {
		s.serveFileLines(w, r, f, rel, linesParam, reqID, headOnly)
		return
	}

	// Range + If-Range support (AC-INT-10)
	if rangeHdr != "" && !headOnly {
		ifRange := strings.TrimSpace(r.Header.Get("If-Range"))
		if ifRange == "" || etagMatches(ifRange, sha) {
			start, end, ok := parseByteRange(rangeHdr, st.Size())
			if !ok {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", st.Size()))
				s.writeError(w, reqID, http.StatusRequestedRangeNotSatisfiable, "RANGE_NOT_SATISFIABLE", "Invalid Range header", "", rel, nil)
				return
			}
			length := end - start + 1
			if _, err := f.Seek(start, io.SeekStart); err != nil {
				s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, st.Size()))
			w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
			w.WriteHeader(http.StatusPartialContent)
			dst := &pool.LimitedWriter{W: w, Ctx: r.Context(), Lim: s.bwLimiter}
			_, _ = pool.Copy(dst, io.LimitReader(f, length))
			return
		}
		// If-Range did not match -> fall through to 200 OK full updated file!
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	if headOnly {
		w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	dst := &pool.LimitedWriter{W: w, Ctx: r.Context(), Lim: s.bwLimiter}
	if st.Size() >= 1024 && !isPrecompressedPath(rel) && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		w.WriteHeader(http.StatusOK)
		gz := pool.GetGzipWriter(dst)
		_, _ = pool.Copy(gz, f)
		_ = gz.Close()
		pool.PutGzipWriter(gz)
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	w.WriteHeader(http.StatusOK)
	_, _ = pool.Copy(dst, f)
}

func (s *Server) serveFileLines(w *statusRecorder, r *http.Request, f *os.File, rel, linesParam, reqID string, headOnly bool) {
	parts := strings.Split(linesParam, "-")
	if len(parts) != 2 {
		s.writeError(w, reqID, http.StatusRequestedRangeNotSatisfiable, "RANGE_NOT_SATISFIABLE", "Expected ?lines=<start>-<end>", "", rel, nil)
		return
	}
	startLine, err1 := strconv.Atoi(parts[0])
	endLine, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || startLine < 1 || endLine < startLine {
		s.writeError(w, reqID, http.StatusRequestedRangeNotSatisfiable, "RANGE_NOT_SATISFIABLE", "Invalid line range", "", rel, nil)
		return
	}

	slice := make([]string, 0, min(endLine-startLine+1, 256))
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	total := 0
	for sc.Scan() {
		total++
		if total >= startLine && total <= endLine {
			slice = append(slice, sc.Text())
		}
	}
	if startLine > total && total > 0 {
		s.writeError(w, reqID, http.StatusRequestedRangeNotSatisfiable, "RANGE_NOT_SATISFIABLE", "Start line exceeds file length", "", rel, nil)
		return
	}
	if endLine > total {
		endLine = total
	}
	out := strings.Join(slice, "\n")
	if len(slice) > 0 {
		out += "\n"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Spiegel-Total-Lines", strconv.Itoa(total))
	w.Header().Set("X-Spiegel-Line-Range", fmt.Sprintf("%d-%d", startLine, endLine))
	if headOnly {
		w.Header().Set("Content-Length", strconv.Itoa(len(out)))
		w.WriteHeader(http.StatusOK)
		return
	}
	s.writeCompressedBytes(w, r, http.StatusOK, []byte(out))
}

func isPrecompressedPath(rel string) bool {
	dot := strings.LastIndexByte(rel, '.')
	if dot < 0 || dot == len(rel)-1 {
		return false
	}
	switch strings.ToLower(rel[dot:]) {
	case ".gz", ".tgz", ".zip", ".zst", ".xz", ".bz2", ".br", ".7z",
		".png", ".jpg", ".jpeg", ".webp", ".avif", ".gif",
		".mp4", ".webm", ".mp3", ".ogg", ".woff2":
		return true
	default:
		return false
	}
}

func parseByteRange(hdr string, size int64) (int64, int64, bool) {
	if !strings.HasPrefix(hdr, "bytes=") || size <= 0 {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(hdr, "bytes=")
	if strings.Contains(spec, ",") {
		return 0, 0, false
	}
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, 0, false
	}
	sPart, ePart := strings.TrimSpace(spec[:dash]), strings.TrimSpace(spec[dash+1:])
	if sPart == "" {
		// Suffix range: bytes=-N
		n, err := strconv.ParseInt(ePart, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	}
	start, err := strconv.ParseInt(sPart, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	if ePart == "" {
		return start, size - 1, true
	}
	end, err := strconv.ParseInt(ePart, 10, 64)
	if err != nil || end < start {
		return 0, 0, false
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

func (s *Server) handleArchiveGet(w *statusRecorder, r *http.Request, p *Project, reqID string) {
	q := r.URL.Query()
	prefix, err := sandbox.ValidatePrefix(q.Get("prefix"))
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", "", nil)
		return
	}
	var sinceUnix int64
	if sv := q.Get("since"); sv != "" {
		sinceUnix, err = strconv.ParseInt(sv, 10, 64)
		if err != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid since", "", "", nil)
			return
		}
	}
	entries, _, manifestSHA, err := hashcache.WalkManifest(p.RootDir, p.Ignore, p.Cache, hashcache.FilterOptions{
		Prefix:      prefix,
		Glob:        q.Get("glob"),
		SinceUnix:   sinceUnix,
		MaxFileSize: p.MaxFileSize,
	})
	if err != nil {
		s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", "", nil)
		return
	}

	var paths []string
	var totalBytes int64
	for _, e := range entries {
		if e.Oversized {
			continue
		}
		if len(paths) >= p.MaxArchiveFiles || totalBytes+e.Size > p.MaxArchiveSize {
			break
		}
		paths = append(paths, e.Path)
		totalBytes += e.Size
	}

	w.Header().Set("X-Spiegel-Manifest-SHA256", manifestSHA)
	w.Header().Set("X-Spiegel-File-Count", strconv.Itoa(len(paths)))
	compress := q.Get("compression") != "none"
	s.streamTarArchive(w, r, p, paths, compress)
}

func (s *Server) handleArchivePull(w *statusRecorder, r *http.Request, p *Project, reqID string) {
	q := r.URL.Query()
	ignoreMissing := q.Get("ignore_missing") == "true"
	format := q.Get("format")

	var reqPaths []string
	var reqGlobs []string
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "text/plain") {
		data, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", err.Error(), "", "", nil)
			return
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if t := strings.TrimSpace(line); t != "" {
				reqPaths = append(reqPaths, t)
			}
		}
	} else {
		var body struct {
			Paths []string `json:"paths"`
			Globs []string `json:"globs"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&body); err != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid JSON body", "", "", nil)
			return
		}
		reqPaths = body.Paths
		reqGlobs = body.Globs
	}

	p.Ignore.ReloadIfNeeded()
	resolvedSet := make(map[string]struct{})
	missing := 0

	for _, raw := range reqPaths {
		rel, err := sandbox.ValidateRelPath(raw, false)
		if err != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", raw, nil)
			return
		}
		if p.Ignore.IsIgnored(rel, false) {
			s.writeError(w, reqID, http.StatusForbidden, "PATH_IGNORED", "Path is ignored", "", rel, nil)
			return
		}
		st, err := sandbox.InspectTarget(p.RootDir, rel)
		if err != nil {
			s.writeSandboxErr(w, reqID, err, rel)
			return
		}
		if st == nil {
			if ignoreMissing {
				missing++
				continue
			}
			s.writeError(w, reqID, http.StatusNotFound, "NOT_FOUND", "File not found", "", rel, nil)
			return
		}
		resolvedSet[rel] = struct{}{}
	}

	if len(reqGlobs) > 0 {
		entries, _, err := hashcache.WalkTree(p.RootDir, p.Ignore, hashcache.FilterOptions{})
		if err != nil {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", "", nil)
			return
		}
		for _, e := range entries {
			for _, g := range reqGlobs {
				if ignore.MatchGlob(g, e.Path) {
					resolvedSet[e.Path] = struct{}{}
					break
				}
			}
		}
	}

	paths := make([]string, 0, len(resolvedSet))
	for rp := range resolvedSet {
		paths = append(paths, rp)
	}
	slices.Sort(paths)

	if ignoreMissing {
		w.Header().Set("X-Spiegel-Missing-Count", strconv.Itoa(missing))
	}
	w.Header().Set("X-Spiegel-File-Count", strconv.Itoa(len(paths)))

	if format == "json" {
		files := make(map[string]any, len(paths))
		for _, rel := range paths {
			f, st, err := sandbox.OpenRegularFile(p.RootDir, rel)
			if err != nil {
				continue
			}
			if st.Size() > 1<<20 {
				_ = f.Close()
				s.writeError(w, reqID, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "File exceeds 1MB inline JSON limit", "Use format=tar.gz for files > 1MB.", rel, nil)
				return
			}
			data, rerr := io.ReadAll(f)
			_ = f.Close()
			if rerr != nil {
				continue
			}
			sha, _ := p.Cache.HashFile(p.RootDir, rel, st)
			files[rel] = map[string]any{
				"sha256":  sha,
				"size":    st.Size(),
				"mode":    sandbox.FormatMode(st.Mode()),
				"content": string(data),
			}
		}
		s.writeJSON(w, r, http.StatusOK, map[string]any{
			"file_count":    len(files),
			"missing_count": missing,
			"files":         files,
		})
		return
	}

	s.streamTarArchive(w, r, p, paths, true)
}

func (s *Server) streamTarArchive(w *statusRecorder, r *http.Request, p *Project, paths []string, compress bool) {
	if compress {
		w.Header().Set("Content-Type", "application/gzip")
	} else {
		w.Header().Set("Content-Type", "application/x-tar")
	}
	w.WriteHeader(http.StatusOK)

	var out io.Writer = &pool.LimitedWriter{W: w, Ctx: r.Context(), Lim: s.bwLimiter}
	if compress {
		gw := pool.GetGzipWriter(out)
		defer func() {
			_ = gw.Close()
			pool.PutGzipWriter(gw)
		}()
		out = gw
	}
	tw := tar.NewWriter(out)
	defer tw.Close()

	buf := pool.GetCopyBuf()
	defer pool.PutCopyBuf(buf)

	for _, rel := range paths {
		f, st, err := sandbox.OpenRegularFile(p.RootDir, rel)
		if err != nil {
			continue
		}
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     rel,
			Size:     st.Size(),
			Mode:     int64(sandbox.NormalizeMode(st.Mode())),
			ModTime:  st.ModTime().UTC(),
			Format:   tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = f.Close()
			return
		}
		_, err = io.CopyBuffer(tw, io.LimitReader(f, st.Size()), *buf)
		_ = f.Close()
		if err != nil {
			return
		}
	}
}

func (s *Server) writeSandboxErr(w *statusRecorder, reqID string, err error, rel string) {
	switch {
	case errors.Is(err, sandbox.ErrNotFound):
		s.writeError(w, reqID, http.StatusNotFound, "NOT_FOUND", "File not found", "", rel, nil)
	case errors.Is(err, sandbox.ErrForbiddenFileType):
		s.writeError(w, reqID, http.StatusForbidden, "FORBIDDEN_FILE_TYPE", err.Error(), "", rel, nil)
	case errors.Is(err, sandbox.ErrPathConflict):
		s.writeError(w, reqID, http.StatusConflict, "PATH_CONFLICT", err.Error(), "", rel, nil)
	case errors.Is(err, sandbox.ErrInvalidPath):
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", rel, nil)
	default:
		s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
	}
}
