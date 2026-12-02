package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/hashcache"
	"github.com/spiegel-sync/spiegel/internal/idempotency"
	"github.com/spiegel-sync/spiegel/internal/ignore"
	"github.com/spiegel-sync/spiegel/internal/patch"
	"github.com/spiegel-sync/spiegel/internal/pool"
	"github.com/spiegel-sync/spiegel/internal/sandbox"
	"github.com/spiegel-sync/spiegel/internal/txlog"
)

func (s *Server) checkWritable(w *statusRecorder, p *Project, rel, reqID string) bool {
	if p.Mode == config.ModeReadOnly {
		s.writeError(w, reqID, http.StatusForbidden, "READ_ONLY", "Daemon is running in read-only mode", "", rel, nil)
		return false
	}
	if ignore.IsProtectedFile(rel) {
		s.writeError(w, reqID, http.StatusForbidden, "PROTECTED_FILE", "File is protected from remote modification", "", rel, nil)
		return false
	}
	p.Ignore.ReloadIfNeeded()
	if p.Ignore.IsIgnored(rel, false) {
		s.writeError(w, reqID, http.StatusForbidden, "PATH_IGNORED", "Path matches ignore rules", "", rel, nil)
		return false
	}
	if !p.Ignore.IsWritable(rel) {
		hint := fmt.Sprintf("Allowed writable globs: %s", strings.Join(p.Ignore.WritableGlobs(), ", "))
		s.writeError(w, reqID, http.StatusForbidden, "READ_ONLY", "Path is outside --writable scope", hint, rel, nil)
		return false
	}
	return true
}

func (s *Server) currentStateObj(p *Project, rel string) map[string]any {
	st, err := sandbox.InspectTarget(p.RootDir, rel)
	if err != nil || st == nil {
		return map[string]any{"exists": false}
	}
	sha, _ := p.Cache.HashFile(p.RootDir, rel, st)
	return map[string]any{
		"exists": true,
		"sha256": sha,
		"size":   st.Size(),
		"mode":   sandbox.FormatMode(st.Mode()),
		"mtime":  st.ModTime().UTC().Format(time.RFC3339),
	}
}

func (s *Server) replayIdempotent(w *statusRecorder, e *idempotency.Entry) {
	for k, vals := range e.Headers {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(e.Status)
	_, _ = w.Write(e.Body)
}

// PUT /files/{path}
func (s *Server) handleFilePut(w *statusRecorder, r *http.Request, p *Project, rawRel, reqID, clientIP string) {
	s.inFlight.Add(1)
	defer s.inFlight.Done()

	rel, err := sandbox.DecodeAndValidateURLPath(rawRel)
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", rawRel, nil)
		return
	}
	if !s.checkWritable(w, p, rel, reqID) {
		return
	}

	idempKey := r.Header.Get("Idempotency-Key")
	if idempKey != "" && !idempotency.ValidateKey(idempKey) {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid Idempotency-Key header", "", rel, nil)
		return
	}

	// Stream body into staging temp file enforcing --max-file-size while hashing incrementally.
	tmp, err := os.CreateTemp(p.StagingDir, ".put-*.spiegel.tmp")
	if err != nil {
		if sandbox.IsNoSpace(err) {
			s.writeError(w, reqID, http.StatusInsufficientStorage, "INSUFFICIENT_STORAGE", "Disk full during staging", "", rel, nil)
		} else {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
		}
		return
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	h := pool.GetSHA256()
	defer pool.PutSHA256(h)
	limitedBody := &pool.LimitedReader{
		R:   io.LimitReader(r.Body, p.MaxFileSize+1),
		Ctx: r.Context(),
		Lim: s.bwLimiter,
	}
	written, err := pool.Copy(io.MultiWriter(tmp, h), limitedBody)
	if err != nil {
		if sandbox.IsNoSpace(err) {
			s.writeError(w, reqID, http.StatusInsufficientStorage, "INSUFFICIENT_STORAGE", "Disk full during upload", "", rel, nil)
		} else {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Upload interrupted: "+err.Error(), "", rel, nil)
		}
		return
	}
	if written > p.MaxFileSize {
		s.writeError(w, reqID, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "File exceeds max_file_size", "", rel, nil)
		return
	}
	if r.ContentLength >= 0 && written != r.ContentLength {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Truncated upload body", "", rel, nil)
		return
	}

	newSHA := hex.EncodeToString(h.Sum(nil))
	if wantSHA := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Spiegel-SHA256"))); wantSHA != "" && wantSHA != newSHA {
		s.writeError(w, reqID, http.StatusUnprocessableEntity, "HASH_MISMATCH", "Uploaded bytes do not match X-Spiegel-SHA256", "Recompute SHA-256 and retry.", rel, nil)
		return
	}

	// Check Idempotency-Key cache using the computed payload hash.
	if idempKey != "" {
		entry, res := s.idempCache.Get(p.Name, r.Method, rel, idempKey, newSHA)
		if res == idempotency.Conflict {
			s.writeError(w, reqID, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotency-Key reused with different payload", "", rel, nil)
			return
		}
		if res == idempotency.Hit {
			s.replayIdempotent(w, entry)
			return
		}
	}

	mode := sandbox.ParseModeHeader(r.Header.Get("X-Spiegel-Mode"))
	if err := tmp.Chmod(mode); err != nil {
		s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
		return
	}
	if err := tmp.Sync(); err != nil {
		s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
		return
	}
	if err := tmp.Close(); err != nil {
		s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
		return
	}

	unlock, err := p.Locks.AcquirePath(r.Context(), rel)
	if err != nil {
		s.writeError(w, reqID, http.StatusConflict, "LOCK_CONTENTION", err.Error(), "Retry shortly.", rel, nil)
		return
	}
	defer unlock()

	// Inspect target + check case collision.
	existingInfo, err := sandbox.InspectTarget(p.RootDir, rel)
	if err != nil {
		s.writeSandboxErr(w, reqID, err, rel)
		return
	}
	if existingInfo == nil {
		if cerr := sandbox.CheckCaseCollision(p.RootDir, rel); cerr != nil {
			s.writeSandboxErr(w, reqID, cerr, rel)
			return
		}
	}

	var existingSHA string
	if existingInfo != nil {
		existingSHA, _ = p.Cache.HashFile(p.RootDir, rel, existingInfo)
	}

	// Evaluate preconditions.
	if ifNone := strings.TrimSpace(r.Header.Get("If-None-Match")); ifNone == "*" && existingInfo != nil {
		s.writeError(w, reqID, http.StatusPreconditionFailed, "PRECONDITION_FAILED", "Target already exists (If-None-Match: *)", "Fetch current file or use If-Match to update.", rel, map[string]any{"current": s.currentStateObj(p, rel)})
		return
	}
	if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" {
		if existingInfo == nil || !etagMatches(ifMatch, existingSHA) {
			s.writeError(w, reqID, http.StatusPreconditionFailed, "PRECONDITION_FAILED", "Server file hash does not match If-Match header", fmt.Sprintf("Run 'spiegel diff %s' or re-fetch before retrying.", rel), rel, map[string]any{"current": s.currentStateObj(p, rel)})
			return
		}
	}

	txID := txlog.NewTxID()
	taskID := r.Header.Get("X-Spiegel-Task-Id")
	created := existingInfo == nil
	staged := p.Mode == config.ModeStage

	if staged {
		data, rerr := os.ReadFile(tmpName)
		if rerr != nil {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", rerr.Error(), "", rel, nil)
			return
		}
		if serr := p.Stage.StagePut(taskID, rel, existingSHA, newSHA, sandbox.FormatMode(mode), data); serr != nil {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", serr.Error(), "", rel, nil)
			return
		}
	} else {
		dstAbs := filepath.Join(p.RootDir, filepath.FromSlash(rel))
		if err := sandbox.EnsureParentDirs(p.RootDir, rel); err != nil {
			s.writeSandboxErr(w, reqID, err, rel)
			return
		}
		var trashPath string
		if !created && !p.HardDelete {
			// Backup previous version to trash (supports X-Spiegel-Backup and `spiegel undo`).
			trashPath, _ = sandbox.BackupToTrash(dstAbs, p.TrashDir, rel)
		}
		if err := os.Rename(tmpName, dstAbs); err != nil {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
			return
		}
		committed = true
		p.Cache.Invalidate(rel)
		p.Events.EmitChange(rel)

		opKind := "update"
		if created {
			opKind = "create"
		}
		_ = s.TxLogger.Append(txlog.Transaction{
			TxID:      txID,
			SessionID: s.SessionID,
			Project:   p.Name,
			RootDir:   p.RootDir,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			TaskID:    taskID,
			ClientIP:  clientIP,
			Method:    "PUT",
			Ops: []txlog.OpRecord{{
				Op:           opKind,
				Path:         rel,
				BeforeSHA256: existingSHA,
				AfterSHA256:  newSHA,
				TrashPath:    trashPath,
			}},
		})
		p.RunHook("post_push", txID, []string{rel})
	}

	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	w.Header().Set("ETag", `"`+newSHA+`"`)
	w.Header().Set("X-Spiegel-Tx-Id", txID)
	respObj := map[string]any{
		"tx_id":   txID,
		"path":    rel,
		"sha256":  newSHA,
		"size":    written,
		"mode":    sandbox.FormatMode(mode),
		"created": created,
		"staged":  staged,
	}
	respBytes := s.writeJSON(w, r, status, respObj)
	if idempKey != "" {
		hdrs := http.Header{
			"Content-Type":  []string{"application/json; charset=utf-8"},
			"ETag":          []string{`"` + newSHA + `"`},
			"X-Spiegel-Tx-Id": []string{txID},
		}
		s.idempCache.Put(p.Name, r.Method, rel, idempKey, newSHA, status, hdrs, respBytes)
	}
}

// DELETE /files/{path}
func (s *Server) handleFileDelete(w *statusRecorder, r *http.Request, p *Project, rawRel, reqID, clientIP string) {
	s.inFlight.Add(1)
	defer s.inFlight.Done()

	rel, err := sandbox.DecodeAndValidateURLPath(rawRel)
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", rawRel, nil)
		return
	}
	if !s.checkWritable(w, p, rel, reqID) {
		return
	}

	idempKey := r.Header.Get("Idempotency-Key")
	if idempKey != "" {
		if !idempotency.ValidateKey(idempKey) {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid Idempotency-Key", "", rel, nil)
			return
		}
		reqHash := hashString("DELETE:" + rel + ":" + r.Header.Get("If-Match"))
		entry, res := s.idempCache.Get(p.Name, r.Method, rel, idempKey, reqHash)
		if res == idempotency.Conflict {
			s.writeError(w, reqID, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotency-Key conflict", "", rel, nil)
			return
		}
		if res == idempotency.Hit {
			s.replayIdempotent(w, entry)
			return
		}
	}

	unlock, err := p.Locks.AcquirePath(r.Context(), rel)
	if err != nil {
		s.writeError(w, reqID, http.StatusConflict, "LOCK_CONTENTION", err.Error(), "", rel, nil)
		return
	}
	defer unlock()

	st, err := sandbox.InspectTarget(p.RootDir, rel)
	if err != nil {
		s.writeSandboxErr(w, reqID, err, rel)
		return
	}
	if st == nil {
		s.writeError(w, reqID, http.StatusNotFound, "NOT_FOUND", "File not found", "", rel, nil)
		return
	}
	existingSHA, _ := p.Cache.HashFile(p.RootDir, rel, st)

	if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" && !etagMatches(ifMatch, existingSHA) {
		s.writeError(w, reqID, http.StatusPreconditionFailed, "PRECONDITION_FAILED", "Server file hash does not match If-Match header", "Re-fetch current file before deleting.", rel, map[string]any{"current": s.currentStateObj(p, rel)})
		return
	}

	txID := txlog.NewTxID()
	taskID := r.Header.Get("X-Spiegel-Task-Id")
	staged := p.Mode == config.ModeStage
	trashed := false

	if staged {
		if err := p.Stage.StageDelete(taskID, rel, existingSHA); err != nil {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
			return
		}
	} else {
		abs := filepath.Join(p.RootDir, filepath.FromSlash(rel))
		var trashPath string
		if p.HardDelete {
			if err := os.Remove(abs); err != nil {
				s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
				return
			}
		} else {
			trashPath, err = sandbox.MoveToTrash(abs, p.TrashDir, rel)
			if err != nil {
				s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", rel, nil)
				return
			}
			trashed = true
		}
		sandbox.PruneEmptyParents(p.RootDir, rel)
		p.Cache.Invalidate(rel)
		p.Events.EmitDelete(rel)

		_ = s.TxLogger.Append(txlog.Transaction{
			TxID:      txID,
			SessionID: s.SessionID,
			Project:   p.Name,
			RootDir:   p.RootDir,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			TaskID:    taskID,
			ClientIP:  clientIP,
			Method:    "DELETE",
			Ops: []txlog.OpRecord{{
				Op:           "delete",
				Path:         rel,
				BeforeSHA256: existingSHA,
				TrashPath:    trashPath,
			}},
		})
	}

	w.Header().Set("X-Spiegel-Tx-Id", txID)
	respBytes := s.writeJSON(w, r, http.StatusOK, map[string]any{
		"tx_id":   txID,
		"deleted": true,
		"path":    rel,
		"trashed": trashed,
		"staged":  staged,
	})
	if idempKey != "" {
		reqHash := hashString("DELETE:" + rel + ":" + r.Header.Get("If-Match"))
		s.idempCache.Put(p.Name, r.Method, rel, idempKey, reqHash, http.StatusOK, http.Header{
			"Content-Type":    []string{"application/json; charset=utf-8"},
			"X-Spiegel-Tx-Id": []string{txID},
		}, respBytes)
	}
}

// POST /move
func (s *Server) handleMove(w *statusRecorder, r *http.Request, p *Project, reqID, clientIP string) {
	s.inFlight.Add(1)
	defer s.inFlight.Done()

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", err.Error(), "", "", nil)
		return
	}
	var req struct {
		From      string `json:"from"`
		To        string `json:"to"`
		IfMatch   string `json:"if_match"`
		Overwrite bool   `json:"overwrite"`
	}
	if err := json.Unmarshal(rawBody, &req); err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid JSON body", "", "", nil)
		return
	}
	fromRel, err := sandbox.ValidateRelPath(req.From, false)
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", req.From, nil)
		return
	}
	toRel, err := sandbox.ValidateRelPath(req.To, false)
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", err.Error(), "", req.To, nil)
		return
	}
	if !s.checkWritable(w, p, fromRel, reqID) || !s.checkWritable(w, p, toRel, reqID) {
		return
	}

	idempKey := r.Header.Get("Idempotency-Key")
	reqHash := hashBytes(rawBody)
	if idempKey != "" {
		if !idempotency.ValidateKey(idempKey) {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid Idempotency-Key", "", "", nil)
			return
		}
		entry, res := s.idempCache.Get(p.Name, r.Method, "/move", idempKey, reqHash)
		if res == idempotency.Conflict {
			s.writeError(w, reqID, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotency-Key conflict", "", "", nil)
			return
		}
		if res == idempotency.Hit {
			s.replayIdempotent(w, entry)
			return
		}
	}

	unlock, err := p.Locks.AcquireTwoPaths(r.Context(), fromRel, toRel)
	if err != nil {
		s.writeError(w, reqID, http.StatusConflict, "LOCK_CONTENTION", err.Error(), "", "", nil)
		return
	}
	defer unlock()

	srcInfo, err := sandbox.InspectTarget(p.RootDir, fromRel)
	if err != nil {
		s.writeSandboxErr(w, reqID, err, fromRel)
		return
	}
	if srcInfo == nil {
		s.writeError(w, reqID, http.StatusNotFound, "NOT_FOUND", "Source file not found", "", fromRel, nil)
		return
	}
	srcSHA, _ := p.Cache.HashFile(p.RootDir, fromRel, srcInfo)
	if req.IfMatch != "" && !etagMatches(req.IfMatch, srcSHA) {
		s.writeError(w, reqID, http.StatusPreconditionFailed, "PRECONDITION_FAILED", "Source hash does not match if_match", "", fromRel, map[string]any{"current": s.currentStateObj(p, fromRel)})
		return
	}

	dstInfo, err := sandbox.InspectTarget(p.RootDir, toRel)
	if err != nil {
		s.writeSandboxErr(w, reqID, err, toRel)
		return
	}
	if dstInfo != nil && !req.Overwrite {
		s.writeError(w, reqID, http.StatusConflict, "PATH_CONFLICT", "Destination already exists", "Set overwrite: true to replace destination.", toRel, nil)
		return
	}
	if dstInfo == nil {
		if cerr := sandbox.CheckCaseCollision(p.RootDir, toRel); cerr != nil {
			s.writeSandboxErr(w, reqID, cerr, toRel)
			return
		}
	}

	txID := txlog.NewTxID()
	taskID := r.Header.Get("X-Spiegel-Task-Id")
	staged := p.Mode == config.ModeStage

	if staged {
		data, rerr := os.ReadFile(filepath.Join(p.RootDir, filepath.FromSlash(fromRel)))
		if rerr != nil {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", rerr.Error(), "", fromRel, nil)
			return
		}
		if err := p.Stage.StageMove(taskID, fromRel, toRel, srcSHA, sandbox.FormatMode(srcInfo.Mode()), data); err != nil {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", toRel, nil)
			return
		}
	} else {
		if err := sandbox.EnsureParentDirs(p.RootDir, toRel); err != nil {
			s.writeSandboxErr(w, reqID, err, toRel)
			return
		}
		fromAbs := filepath.Join(p.RootDir, filepath.FromSlash(fromRel))
		toAbs := filepath.Join(p.RootDir, filepath.FromSlash(toRel))
		var trashPath string
		if dstInfo != nil && !p.HardDelete {
			trashPath, _ = sandbox.BackupToTrash(toAbs, p.TrashDir, toRel)
		}
		if err := os.Rename(fromAbs, toAbs); err != nil {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", toRel, nil)
			return
		}
		sandbox.PruneEmptyParents(p.RootDir, fromRel)
		p.Cache.Invalidate(fromRel)
		p.Cache.Invalidate(toRel)
		p.Events.EmitDelete(fromRel)
		p.Events.EmitChange(toRel)

		_ = s.TxLogger.Append(txlog.Transaction{
			TxID:      txID,
			SessionID: s.SessionID,
			Project:   p.Name,
			RootDir:   p.RootDir,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			TaskID:    taskID,
			ClientIP:  clientIP,
			Method:    "POST /move",
			Ops: []txlog.OpRecord{{
				Op:           "move",
				Path:         toRel,
				FromPath:     fromRel,
				BeforeSHA256: srcSHA,
				AfterSHA256:  srcSHA,
				TrashPath:    trashPath,
			}},
		})
	}

	w.Header().Set("X-Spiegel-Tx-Id", txID)
	respBytes := s.writeJSON(w, r, http.StatusOK, map[string]any{
		"tx_id":  txID,
		"moved":  true,
		"from":   fromRel,
		"to":     toRel,
		"sha256": srcSHA,
		"staged": staged,
	})
	if idempKey != "" {
		s.idempCache.Put(p.Name, r.Method, "/move", idempKey, reqHash, http.StatusOK, http.Header{
			"Content-Type":    []string{"application/json; charset=utf-8"},
			"X-Spiegel-Tx-Id": []string{txID},
		}, respBytes)
	}
}

// POST /archive
func (s *Server) handleArchivePost(w *statusRecorder, r *http.Request, p *Project, reqID, clientIP string) {
	s.inFlight.Add(1)
	defer s.inFlight.Done()

	if p.Mode == config.ModeReadOnly {
		s.writeError(w, reqID, http.StatusForbidden, "READ_ONLY", "Daemon is running in read-only mode", "", "", nil)
		return
	}

	q := r.URL.Query()
	mode := q.Get("mode")
	if mode == "" {
		mode = "merge"
	}
	if mode != "merge" && mode != "replace" {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "mode must be merge or replace", "", "", nil)
		return
	}
	dryRun := q.Get("dry_run") == "true"
	forceDeleteRatio := q.Get("force_delete_ratio") == "true"

	idempKey := r.Header.Get("Idempotency-Key")
	if idempKey != "" && !idempotency.ValidateKey(idempKey) {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid Idempotency-Key", "", "", nil)
		return
	}

	// Stage and validate 100% of archive entries before acquiring workspace write lock.
	txDir, err := os.MkdirTemp(p.StagingDir, "tx-*")
	if err != nil {
		s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", "", nil)
		return
	}
	defer os.RemoveAll(txDir)

	reqHasher := pool.GetSHA256()
	defer pool.PutSHA256(reqHasher)

	// Cap compressed stream at maxArchiveSize+1 as well.
	limitedIn := &pool.LimitedReader{
		R:   io.TeeReader(io.LimitReader(r.Body, p.MaxArchiveSize+1), reqHasher),
		Ctx: r.Context(),
		Lim: s.bwLimiter,
	}
	gr, err := gzip.NewReader(limitedIn)
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid gzip stream: "+err.Error(), "", "", nil)
		return
	}
	defer gr.Close()

	// Cap uncompressed bytes strictly to prevent gzip bombs (AC-INT-06).
	tr := tar.NewReader(io.LimitReader(gr, p.MaxArchiveSize+1))

	type stagedEntry struct {
		rel      string
		tmpPath  string
		sha256   string
		size     int64
		mode     os.FileMode
	}
	var entries []stagedEntry
	entryMap := make(map[string]stagedEntry)
	var preconds map[string]*string
	var totalUncompressed int64
	p.Ignore.ReloadIfNeeded()

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Corrupt tar archive: "+err.Error(), "", "", nil)
			return
		}
		if hdr.Typeflag == tar.TypeDir || hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			s.writeError(w, reqID, http.StatusForbidden, "FORBIDDEN_FILE_TYPE", "Archive contains non-regular entry: "+hdr.Name, "", hdr.Name, nil)
			return
		}
		if len(entries) >= p.MaxArchiveFiles {
			s.writeError(w, reqID, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Archive exceeds max_archive_files", "", "", nil)
			return
		}
		if hdr.Size > p.MaxFileSize {
			s.writeError(w, reqID, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Archive entry exceeds max_file_size", "", hdr.Name, nil)
			return
		}
		if hdr.Size > p.MaxArchiveSize || totalUncompressed+hdr.Size > p.MaxArchiveSize {
			s.writeError(w, reqID, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Archive uncompressed size exceeds max_archive_size", "", hdr.Name, nil)
			return
		}

		cleanName := strings.TrimPrefix(hdr.Name, "./")
		if cleanName == ".spiegel-preconditions.json" {
			data, rerr := io.ReadAll(io.LimitReader(tr, 4<<20))
			if rerr != nil {
				s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Failed reading preconditions: "+rerr.Error(), "", "", nil)
				return
			}
			if jerr := json.Unmarshal(data, &preconds); jerr != nil {
				s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid .spiegel-preconditions.json", "", "", nil)
				return
			}
			continue
		}

		rel, verr := sandbox.ValidateRelPath(cleanName, false)
		if verr != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", verr.Error(), "", hdr.Name, nil)
			return
		}
		if !s.checkWritable(w, p, rel, reqID) {
			return
		}

		tmpFile, cerr := os.CreateTemp(txDir, "f-*")
		if cerr != nil {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", cerr.Error(), "", rel, nil)
			return
		}
		fh := pool.GetSHA256()
		n, cerr := pool.Copy(io.MultiWriter(tmpFile, fh), io.LimitReader(tr, p.MaxArchiveSize-totalUncompressed+1))
		sum := hex.EncodeToString(fh.Sum(nil))
		pool.PutSHA256(fh)
		_ = tmpFile.Chmod(sandbox.NormalizeMode(os.FileMode(hdr.Mode)))
		_ = tmpFile.Sync()
		_ = tmpFile.Close()
		if cerr != nil {
			if sandbox.IsNoSpace(cerr) {
				s.writeError(w, reqID, http.StatusInsufficientStorage, "INSUFFICIENT_STORAGE", "Disk full", "", rel, nil)
			} else {
				s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Truncated archive entry", "", rel, nil)
			}
			return
		}
		totalUncompressed += n
		if totalUncompressed > p.MaxArchiveSize {
			s.writeError(w, reqID, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Archive uncompressed size exceeds max_archive_size", "", rel, nil)
			return
		}

		se := stagedEntry{rel: rel, tmpPath: tmpFile.Name(), sha256: sum, size: n, mode: sandbox.NormalizeMode(os.FileMode(hdr.Mode))}
		entries = append(entries, se)
		entryMap[rel] = se
	}

	reqHash := hex.EncodeToString(reqHasher.Sum(nil))
	if idempKey != "" && !dryRun {
		entry, res := s.idempCache.Get(p.Name, r.Method, "/archive?"+mode, idempKey, reqHash)
		if res == idempotency.Conflict {
			s.writeError(w, reqID, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotency-Key conflict", "", "", nil)
			return
		}
		if res == idempotency.Hit {
			s.replayIdempotent(w, entry)
			return
		}
	}

	// Acquire workspace exclusive lock ONLY for validation + commit.
	unlock, err := p.Locks.AcquireWorkspaceWrite(r.Context())
	if err != nil {
		s.writeError(w, reqID, http.StatusConflict, "LOCK_CONTENTION", err.Error(), "", "", nil)
		return
	}
	defer unlock()

	// Validate preconditions (.spiegel-preconditions.json)
	if len(preconds) > 0 {
		var conflicts []map[string]any
		for rawPath, expected := range preconds {
			rel, verr := sandbox.ValidateRelPath(rawPath, false)
			if verr != nil {
				s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", verr.Error(), "", rawPath, nil)
				return
			}
			cur := s.currentStateObj(p, rel)
			exists := cur["exists"].(bool)
			if expected == nil {
				if exists {
					conflicts = append(conflicts, map[string]any{"path": rel, "expected": nil, "current": cur})
				}
			} else {
				if !exists || cur["sha256"] != *expected {
					conflicts = append(conflicts, map[string]any{"path": rel, "expected": *expected, "current": cur})
				}
			}
		}
		if len(conflicts) > 0 {
			s.writeError(w, reqID, http.StatusPreconditionFailed, "PRECONDITION_FAILED", "One or more archive preconditions failed", "Re-sync and retry.", "", map[string]any{"conflicts": conflicts})
			return
		}
	}

	// Determine created, updated, deleted lists and check case collisions.
	var created, updated, deleted []string
	beforeSHAs := make(map[string]string, len(entries))
	for _, se := range entries {
		st, ierr := sandbox.InspectTarget(p.RootDir, se.rel)
		if ierr != nil {
			s.writeSandboxErr(w, reqID, ierr, se.rel)
			return
		}
		if st == nil {
			if cerr := sandbox.CheckCaseCollision(p.RootDir, se.rel); cerr != nil {
				s.writeSandboxErr(w, reqID, cerr, se.rel)
				return
			}
			created = append(created, se.rel)
		} else {
			curSHA, _ := p.Cache.HashFile(p.RootDir, se.rel, st)
			beforeSHAs[se.rel] = curSHA
			if curSHA != se.sha256 {
				updated = append(updated, se.rel)
			}
		}
	}

	if mode == "replace" {
		existingFiles, _, _, _ := hashcache.WalkManifest(p.RootDir, p.Ignore, p.Cache, hashcache.FilterOptions{MaxFileSize: p.MaxFileSize})
		for _, ef := range existingFiles {
			if ignore.IsProtectedFile(ef.Path) || !p.Ignore.IsWritable(ef.Path) {
				continue
			}
			if _, ok := entryMap[ef.Path]; !ok {
				deleted = append(deleted, ef.Path)
				beforeSHAs[ef.Path] = ef.SHA256
			}
		}
		// Bulk delete-ratio guardrail (AC-INT-07)
		if len(existingFiles) >= 10 && !forceDeleteRatio {
			ratio := float64(len(deleted)) / float64(len(existingFiles))
			if ratio > p.MaxDeleteRatio {
				s.writeError(w, reqID, http.StatusConflict, "DELETE_RATIO_EXCEEDED",
					fmt.Sprintf("Replace archive would delete %d of %d files (%.1f%% > %.1f%%)", len(deleted), len(existingFiles), ratio*100, p.MaxDeleteRatio*100),
					"Pass force_delete_ratio=true to override.", "", nil)
				return
			}
		}
	}

	slices.Sort(created)
	slices.Sort(updated)
	slices.Sort(deleted)

	if dryRun {
		s.writeJSON(w, r, http.StatusOK, map[string]any{
			"applied": false,
			"dry_run": true,
			"staged":  p.Mode == config.ModeStage,
			"created": nonNilSlice(created),
			"updated": nonNilSlice(updated),
			"deleted": nonNilSlice(deleted),
		})
		return
	}

	txID := txlog.NewTxID()
	taskID := r.Header.Get("X-Spiegel-Task-Id")
	staged := p.Mode == config.ModeStage
	var txOps []txlog.OpRecord
	var gitCheckpoint string

	if staged {
		for _, se := range entries {
			data, _ := os.ReadFile(se.tmpPath)
			_ = p.Stage.StagePut(taskID, se.rel, beforeSHAs[se.rel], se.sha256, sandbox.FormatMode(se.mode), data)
		}
		for _, d := range deleted {
			_ = p.Stage.StageDelete(taskID, d, beforeSHAs[d])
		}
	} else {
		gitCheckpoint = p.CreateGitCheckpoint(r.Context())
		for _, se := range entries {
			if err := sandbox.EnsureParentDirs(p.RootDir, se.rel); err != nil {
				s.writeSandboxErr(w, reqID, err, se.rel)
				return
			}
			dstAbs := filepath.Join(p.RootDir, filepath.FromSlash(se.rel))
			var trashPath string
			if beforeSHAs[se.rel] != "" && !p.HardDelete {
				trashPath, _ = sandbox.BackupToTrash(dstAbs, p.TrashDir, se.rel)
			}
			if err := os.Rename(se.tmpPath, dstAbs); err != nil {
				s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", se.rel, nil)
				return
			}
			p.Cache.Invalidate(se.rel)
			opKind := "update"
			if beforeSHAs[se.rel] == "" {
				opKind = "create"
			}
			txOps = append(txOps, txlog.OpRecord{Op: opKind, Path: se.rel, BeforeSHA256: beforeSHAs[se.rel], AfterSHA256: se.sha256, TrashPath: trashPath})
		}
		for _, d := range deleted {
			abs := filepath.Join(p.RootDir, filepath.FromSlash(d))
			var trashPath string
			if p.HardDelete {
				_ = os.Remove(abs)
			} else {
				trashPath, _ = sandbox.MoveToTrash(abs, p.TrashDir, d)
			}
			sandbox.PruneEmptyParents(p.RootDir, d)
			p.Cache.Invalidate(d)
			txOps = append(txOps, txlog.OpRecord{Op: "delete", Path: d, BeforeSHA256: beforeSHAs[d], TrashPath: trashPath})
		}
		p.Events.EmitChange(append(created, updated...)...)
		p.Events.EmitDelete(deleted...)
		_ = s.TxLogger.Append(txlog.Transaction{
			TxID: txID, SessionID: s.SessionID, Project: p.Name, RootDir: p.RootDir,
			Timestamp: time.Now().UTC().Format(time.RFC3339), TaskID: taskID, ClientIP: clientIP,
			Method: "POST /archive", GitCheckpoint: gitCheckpoint, Ops: txOps,
		})
		p.RunHook("post_push", txID, append(append([]string(nil), created...), updated...))
	}

	w.Header().Set("X-Spiegel-Tx-Id", txID)
	respBytes := s.writeJSON(w, r, http.StatusOK, map[string]any{
		"tx_id":   txID,
		"applied": true,
		"dry_run": false,
		"staged":  staged,
		"created": nonNilSlice(created),
		"updated": nonNilSlice(updated),
		"deleted": nonNilSlice(deleted),
	})
	if idempKey != "" {
		s.idempCache.Put(p.Name, r.Method, "/archive?"+mode, idempKey, reqHash, http.StatusOK, http.Header{
			"Content-Type":    []string{"application/json; charset=utf-8"},
			"X-Spiegel-Tx-Id": []string{txID},
		}, respBytes)
	}
}

// POST /patch
func (s *Server) handlePatch(w *statusRecorder, r *http.Request, p *Project, reqID, clientIP string) {
	s.inFlight.Add(1)
	defer s.inFlight.Done()

	if p.Mode == config.ModeReadOnly {
		s.writeError(w, reqID, http.StatusForbidden, "READ_ONLY", "Daemon is running in read-only mode", "", "", nil)
		return
	}
	dryRun := r.URL.Query().Get("dry_run") == "true"

	rawDiff, err := io.ReadAll(io.LimitReader(r.Body, p.MaxArchiveSize+1))
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", err.Error(), "", "", nil)
		return
	}
	if int64(len(rawDiff)) > p.MaxArchiveSize {
		s.writeError(w, reqID, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Patch exceeds max_archive_size", "", "", nil)
		return
	}

	idempKey := r.Header.Get("Idempotency-Key")
	reqHash := hashBytes(rawDiff)
	if idempKey != "" && !dryRun {
		if !idempotency.ValidateKey(idempKey) {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid Idempotency-Key", "", "", nil)
			return
		}
		entry, res := s.idempCache.Get(p.Name, r.Method, "/patch", idempKey, reqHash)
		if res == idempotency.Conflict {
			s.writeError(w, reqID, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotency-Key conflict", "", "", nil)
			return
		}
		if res == idempotency.Hit {
			s.replayIdempotent(w, entry)
			return
		}
	}

	filePatches, err := patch.Parse(string(rawDiff))
	if err != nil {
		s.writeError(w, reqID, http.StatusBadRequest, "INVALID_REQUEST", "Invalid unified diff: "+err.Error(), "", "", nil)
		return
	}

	// Validate all target paths before locking.
	for i := range filePatches {
		target := filePatches[i].TargetPath()
		rel, verr := sandbox.ValidateRelPath(target, false)
		if verr != nil {
			s.writeError(w, reqID, http.StatusBadRequest, "INVALID_PATH", verr.Error(), "", target, nil)
			return
		}
		if !s.checkWritable(w, p, rel, reqID) {
			return
		}
	}

	unlock, err := p.Locks.AcquireWorkspaceWrite(r.Context())
	if err != nil {
		s.writeError(w, reqID, http.StatusConflict, "LOCK_CONTENTION", err.Error(), "", "", nil)
		return
	}
	defer unlock()

	type prepared struct {
		rel       string
		op        string // create, update, delete
		beforeSHA string
		afterSHA  string
		mode      os.FileMode
		newBytes  []byte
	}
	var plan []prepared
	var patched, created, deleted []string

	// Validate & apply every hunk in memory first (100% all-or-nothing atomicity, AC-INT-08).
	for _, fp := range filePatches {
		rel, _ := sandbox.ValidateRelPath(fp.TargetPath(), false)
		st, ierr := sandbox.InspectTarget(p.RootDir, rel)
		if ierr != nil {
			s.writeSandboxErr(w, reqID, ierr, rel)
			return
		}
		if fp.IsCreate() {
			if st != nil {
				s.writeError(w, reqID, http.StatusConflict, "PATCH_FAILED", "Cannot create file that already exists", "", rel, nil)
				return
			}
			if cerr := sandbox.CheckCaseCollision(p.RootDir, rel); cerr != nil {
				s.writeSandboxErr(w, reqID, cerr, rel)
				return
			}
			newBytes, aerr := patch.Apply(nil, fp)
			if aerr != nil {
				s.writeError(w, reqID, http.StatusConflict, "PATCH_FAILED", aerr.Error(), "Re-fetch file and regenerate diff.", rel, nil)
				return
			}
			plan = append(plan, prepared{rel: rel, op: "create", afterSHA: hashBytes(newBytes), mode: 0o644, newBytes: newBytes})
			created = append(created, rel)
			continue
		}

		if st == nil {
			s.writeError(w, reqID, http.StatusConflict, "PATCH_FAILED", "Target file does not exist", "", rel, nil)
			return
		}
		origBytes, rerr := os.ReadFile(filepath.Join(p.RootDir, filepath.FromSlash(rel)))
		if rerr != nil {
			s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", rerr.Error(), "", rel, nil)
			return
		}
		beforeSHA := hashBytes(origBytes)

		if fp.IsDelete() {
			if _, aerr := patch.Apply(origBytes, fp); aerr != nil {
				s.writeError(w, reqID, http.StatusConflict, "PATCH_FAILED", aerr.Error(), "", rel, nil)
				return
			}
			plan = append(plan, prepared{rel: rel, op: "delete", beforeSHA: beforeSHA})
			deleted = append(deleted, rel)
			continue
		}

		newBytes, aerr := patch.Apply(origBytes, fp)
		if aerr != nil {
			s.writeError(w, reqID, http.StatusConflict, "PATCH_FAILED", aerr.Error(), "Re-fetch file and regenerate diff.", rel, nil)
			return
		}
		plan = append(plan, prepared{rel: rel, op: "update", beforeSHA: beforeSHA, afterSHA: hashBytes(newBytes), mode: sandbox.NormalizeMode(st.Mode()), newBytes: newBytes})
		patched = append(patched, rel)
	}

	if dryRun {
		s.writeJSON(w, r, http.StatusOK, map[string]any{
			"applied": false,
			"dry_run": true,
			"staged":  p.Mode == config.ModeStage,
			"patched": nonNilSlice(patched),
			"created": nonNilSlice(created),
			"deleted": nonNilSlice(deleted),
		})
		return
	}

	txID := txlog.NewTxID()
	taskID := r.Header.Get("X-Spiegel-Task-Id")
	staged := p.Mode == config.ModeStage
	var txOps []txlog.OpRecord
	var gitCheckpoint string

	if staged {
		for _, item := range plan {
			if item.op == "delete" {
				_ = p.Stage.StageDelete(taskID, item.rel, item.beforeSHA)
			} else {
				_ = p.Stage.StagePut(taskID, item.rel, item.beforeSHA, item.afterSHA, sandbox.FormatMode(item.mode), item.newBytes)
			}
		}
	} else {
		gitCheckpoint = p.CreateGitCheckpoint(r.Context())
		for _, item := range plan {
			dstAbs := filepath.Join(p.RootDir, filepath.FromSlash(item.rel))
			var trashPath string
			if item.op == "delete" {
				if p.HardDelete {
					_ = os.Remove(dstAbs)
				} else {
					trashPath, _ = sandbox.MoveToTrash(dstAbs, p.TrashDir, item.rel)
				}
				sandbox.PruneEmptyParents(p.RootDir, item.rel)
			} else {
				if item.op == "update" && !p.HardDelete {
					trashPath, _ = sandbox.BackupToTrash(dstAbs, p.TrashDir, item.rel)
				}
				if err := sandbox.EnsureParentDirs(p.RootDir, item.rel); err != nil {
					s.writeSandboxErr(w, reqID, err, item.rel)
					return
				}
				if err := sandbox.CopyFileAtomic(p.StagingDir, dstAbs, bytes.NewReader(item.newBytes), item.mode); err != nil {
					s.writeError(w, reqID, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), "", item.rel, nil)
					return
				}
			}
			p.Cache.Invalidate(item.rel)
			txOps = append(txOps, txlog.OpRecord{Op: item.op, Path: item.rel, BeforeSHA256: item.beforeSHA, AfterSHA256: item.afterSHA, TrashPath: trashPath})
		}
		p.Events.EmitChange(append(patched, created...)...)
		p.Events.EmitDelete(deleted...)
		_ = s.TxLogger.Append(txlog.Transaction{
			TxID: txID, SessionID: s.SessionID, Project: p.Name, RootDir: p.RootDir,
			Timestamp: time.Now().UTC().Format(time.RFC3339), TaskID: taskID, ClientIP: clientIP,
			Method: "POST /patch", GitCheckpoint: gitCheckpoint, Ops: txOps,
		})
		p.RunHook("post_patch", txID, append(append([]string(nil), patched...), created...))
	}

	w.Header().Set("X-Spiegel-Tx-Id", txID)
	respBytes := s.writeJSON(w, r, http.StatusOK, map[string]any{
		"tx_id":   txID,
		"applied": true,
		"dry_run": false,
		"staged":  staged,
		"patched": nonNilSlice(patched),
		"created": nonNilSlice(created),
		"deleted": nonNilSlice(deleted),
	})
	if idempKey != "" {
		s.idempCache.Put(p.Name, r.Method, "/patch", idempKey, reqHash, http.StatusOK, http.Header{
			"Content-Type":    []string{"application/json; charset=utf-8"},
			"X-Spiegel-Tx-Id": []string{txID},
		}, respBytes)
	}
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hashString(s string) string {
	return hashBytes([]byte(s))
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
