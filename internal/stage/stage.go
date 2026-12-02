// Package stage manages isolated review-mode mutations under ~/.spiegel/staged/<project>/<task-id>/
// powering --mode stage, GET /diff?task_id=..., and `spiegel stage list|diff|apply|export|discard|gc`.
package stage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/patch"
	"github.com/spiegel-sync/spiegel/internal/sandbox"
)

// StagedOp describes a single staged mutation for a path within a task.
type StagedOp struct {
	Op         string `json:"op"` // create, update, delete, move
	Path       string `json:"path"`
	FromPath   string `json:"from_path,omitempty"`
	BaseSHA256 string `json:"base_sha256,omitempty"`
	NewSHA256  string `json:"new_sha256,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Size       int64  `json:"size,omitempty"`
	UpdatedAt  string `json:"updated_at"`
}

// TaskMeta is persisted as ~/.spiegel/staged/<project-slug>/<task-id>/meta.json.
type TaskMeta struct {
	TaskID      string              `json:"task_id"`
	Project     string              `json:"project"`
	RootDir     string              `json:"root_dir"`
	CreatedAt   string              `json:"created_at"`
	UpdatedAt   string              `json:"updated_at"`
	Operations  map[string]StagedOp `json:"operations"`
}

// Store manages staged tasks for one project.
type Store struct {
	mu       sync.Mutex
	baseDir  string
	rootDir  string
	project  string
	trashDir string
}

// NewStore creates a staging Store for rootDir under homeDir/staged/<project-slug>/.
func NewStore(homeDir, rootDir, project, trashDir string) *Store {
	return &Store{
		baseDir:  filepath.Join(homeDir, "staged", config.ProjectSlug(rootDir)),
		rootDir:  rootDir,
		project:  project,
		trashDir: trashDir,
	}
}

func (s *Store) taskDir(taskID string) string {
	if taskID == "" {
		taskID = "default"
	}
	return filepath.Join(s.baseDir, taskID)
}

func (s *Store) loadOrInitLocked(taskID string) (*TaskMeta, error) {
	if taskID == "" {
		taskID = "default"
	}
	dir := s.taskDir(taskID)
	metaPath := filepath.Join(dir, "meta.json")
	data, err := os.ReadFile(metaPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		now := time.Now().UTC().Format(time.RFC3339)
		return &TaskMeta{
			TaskID:     taskID,
			Project:    s.project,
			RootDir:    s.rootDir,
			CreatedAt:  now,
			UpdatedAt:  now,
			Operations: make(map[string]StagedOp),
		}, nil
	}
	var m TaskMeta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m.Operations == nil {
		m.Operations = make(map[string]StagedOp)
	}
	return &m, nil
}

func (s *Store) saveLocked(m *TaskMeta) error {
	dir := s.taskDir(m.TaskID)
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0o700); err != nil {
		return err
	}
	m.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), data, 0o600); err != nil {
		return err
	}
	// Regenerate changes.patch for text files.
	diffText := s.buildDiffLocked(m)
	return os.WriteFile(filepath.Join(dir, "changes.patch"), []byte(diffText), 0o600)
}

// StagePut records a staged create/update file payload.
func (s *Store) StagePut(taskID, relPath, baseSHA, newSHA, mode string, content []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, err := s.loadOrInitLocked(taskID)
	if err != nil {
		return err
	}
	fileDst := filepath.Join(s.taskDir(m.TaskID), "files", filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fileDst), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(fileDst, content, 0o600); err != nil {
		return err
	}
	opKind := "update"
	if baseSHA == "" {
		opKind = "create"
	}
	// Preserve original base hash if path was already staged in this task.
	if prev, ok := m.Operations[relPath]; ok && prev.BaseSHA256 != "" {
		baseSHA = prev.BaseSHA256
		opKind = "update"
	}
	m.Operations[relPath] = StagedOp{
		Op:         opKind,
		Path:       relPath,
		BaseSHA256: baseSHA,
		NewSHA256:  newSHA,
		Mode:       mode,
		Size:       int64(len(content)),
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
	}
	return s.saveLocked(m)
}

// StageDelete records a staged deletion.
func (s *Store) StageDelete(taskID, relPath, baseSHA string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, err := s.loadOrInitLocked(taskID)
	if err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(s.taskDir(m.TaskID), "files", filepath.FromSlash(relPath)))
	if prev, ok := m.Operations[relPath]; ok && prev.BaseSHA256 != "" {
		baseSHA = prev.BaseSHA256
	}
	m.Operations[relPath] = StagedOp{
		Op:         "delete",
		Path:       relPath,
		BaseSHA256: baseSHA,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
	}
	return s.saveLocked(m)
}

// StageMove records a staged move from -> to.
func (s *Store) StageMove(taskID, fromPath, toPath, baseSHA, mode string, content []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, err := s.loadOrInitLocked(taskID)
	if err != nil {
		return err
	}
	fileDst := filepath.Join(s.taskDir(m.TaskID), "files", filepath.FromSlash(toPath))
	if err := os.MkdirAll(filepath.Dir(fileDst), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(fileDst, content, 0o600); err != nil {
		return err
	}
	m.Operations[toPath] = StagedOp{
		Op:         "move",
		Path:       toPath,
		FromPath:   fromPath,
		BaseSHA256: baseSHA,
		NewSHA256:  baseSHA,
		Mode:       mode,
		Size:       int64(len(content)),
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
	}
	return s.saveLocked(m)
}

// ListTasks returns all staged tasks for this project.
func (s *Store) ListTasks() ([]TaskMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.baseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []TaskMeta
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.baseDir, e.Name(), "meta.json"))
		if err != nil {
			continue
		}
		var m TaskMeta
		if json.Unmarshal(data, &m) == nil {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b TaskMeta) int {
		return strings.Compare(b.UpdatedAt, a.UpdatedAt)
	})
	return out, nil
}

// DiffTask returns the unified diff for taskID.
func (s *Store) DiffTask(taskID string) (string, *TaskMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if taskID == "" {
		taskID = "default"
	}
	metaPath := filepath.Join(s.taskDir(taskID), "meta.json")
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return "", nil, err
	}
	var m TaskMeta
	if err := json.Unmarshal(data, &m); err != nil {
		return "", nil, err
	}
	return s.buildDiffLocked(&m), &m, nil
}

func (s *Store) buildDiffLocked(m *TaskMeta) string {
	paths := make([]string, 0, len(m.Operations))
	for p := range m.Operations {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	var sb strings.Builder
	for _, p := range paths {
		op := m.Operations[p]
		liveAbs := filepath.Join(s.rootDir, filepath.FromSlash(p))
		stagedAbs := filepath.Join(s.taskDir(m.TaskID), "files", filepath.FromSlash(p))

		switch op.Op {
		case "create":
			newBytes, _ := os.ReadFile(stagedAbs)
			if isBinary(newBytes) {
				fmt.Fprintf(&sb, "Binary file %s created (%d bytes)\n", p, len(newBytes))
			} else {
				sb.WriteString(patch.GenerateUnifiedDiff("/dev/null", "b/"+p, nil, newBytes))
			}
		case "update":
			oldBytes, _ := os.ReadFile(liveAbs)
			newBytes, _ := os.ReadFile(stagedAbs)
			if isBinary(oldBytes) || isBinary(newBytes) {
				fmt.Fprintf(&sb, "Binary file %s modified (%d -> %d bytes)\n", p, len(oldBytes), len(newBytes))
			} else {
				sb.WriteString(patch.GenerateUnifiedDiff("a/"+p, "b/"+p, oldBytes, newBytes))
			}
		case "delete":
			oldBytes, _ := os.ReadFile(liveAbs)
			if isBinary(oldBytes) {
				fmt.Fprintf(&sb, "Binary file %s deleted\n", p)
			} else {
				sb.WriteString(patch.GenerateUnifiedDiff("a/"+p, "/dev/null", oldBytes, nil))
			}
		case "move":
			fmt.Fprintf(&sb, "rename from %s\nrename to %s\n", op.FromPath, p)
		}
	}
	return sb.String()
}

// ApplyTask verifies base hashes against live <ROOT_DIR> and atomically applies selected (or all) ops.
func (s *Store) ApplyTask(taskID string, selectedPaths map[string]bool, force bool) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if taskID == "" {
		taskID = "default"
	}
	data, err := os.ReadFile(filepath.Join(s.taskDir(taskID), "meta.json"))
	if err != nil {
		return nil, err
	}
	var m TaskMeta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}

	paths := make([]string, 0, len(m.Operations))
	for p := range m.Operations {
		if len(selectedPaths) > 0 && !selectedPaths[p] {
			continue
		}
		paths = append(paths, p)
	}
	slices.Sort(paths)

	// Phase 1: Base hash conflict verification.
	if !force {
		var conflicts []string
		for _, p := range paths {
			op := m.Operations[p]
			checkPath := p
			if op.Op == "move" {
				checkPath = op.FromPath
			}
			liveAbs := filepath.Join(s.rootDir, filepath.FromSlash(checkPath))
			curBytes, rerr := os.ReadFile(liveAbs)
			if op.Op == "create" {
				if rerr == nil {
					conflicts = append(conflicts, p+" (already exists locally)")
				}
				continue
			}
			if rerr != nil {
				conflicts = append(conflicts, checkPath+" (missing locally)")
				continue
			}
			sum := sha256.Sum256(curBytes)
			if op.BaseSHA256 != "" && hex.EncodeToString(sum[:]) != op.BaseSHA256 {
				conflicts = append(conflicts, checkPath+" (modified locally since staging)")
			}
		}
		if len(conflicts) > 0 {
			return nil, fmt.Errorf("stage apply aborted due to conflicts: %s (use --force to override)", strings.Join(conflicts, "; "))
		}
	}

	// Phase 2: Atomic commit to <ROOT_DIR> with trash backups.
	var applied []string
	for _, p := range paths {
		op := m.Operations[p]
		liveAbs := filepath.Join(s.rootDir, filepath.FromSlash(p))
		stagedAbs := filepath.Join(s.taskDir(m.TaskID), "files", filepath.FromSlash(p))

		switch op.Op {
		case "create", "update":
			if op.Op == "update" && s.trashDir != "" {
				if _, err := os.Lstat(liveAbs); err == nil {
					_, _ = sandbox.BackupToTrash(liveAbs, s.trashDir, p)
				}
			}
			if err := sandbox.EnsureParentDirs(s.rootDir, p); err != nil {
				return applied, err
			}
			f, err := os.Open(stagedAbs)
			if err != nil {
				return applied, err
			}
			err = sandbox.CopyFileAtomic(filepath.Dir(liveAbs), liveAbs, f, sandbox.ParseModeHeader(op.Mode))
			_ = f.Close()
			if err != nil {
				return applied, err
			}
		case "delete":
			if s.trashDir != "" {
				_, _ = sandbox.MoveToTrash(liveAbs, s.trashDir, p)
			} else {
				_ = os.Remove(liveAbs)
			}
			sandbox.PruneEmptyParents(s.rootDir, p)
		case "move":
			fromAbs := filepath.Join(s.rootDir, filepath.FromSlash(op.FromPath))
			if err := sandbox.EnsureParentDirs(s.rootDir, p); err != nil {
				return applied, err
			}
			if err := os.Rename(fromAbs, liveAbs); err != nil {
				return applied, err
			}
			sandbox.PruneEmptyParents(s.rootDir, op.FromPath)
		}
		delete(m.Operations, p)
		applied = append(applied, p)
	}

	if len(m.Operations) == 0 {
		_ = os.RemoveAll(s.taskDir(taskID))
	} else {
		_ = s.saveLocked(&m)
	}
	return applied, nil
}

// DiscardTask deletes a staged task directory.
func (s *Store) DiscardTask(taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if taskID == "" {
		taskID = "default"
	}
	return os.RemoveAll(s.taskDir(taskID))
}

// GC removes staged tasks older than maxAge.
func (s *Store) GC(maxAge time.Duration) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.baseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err == nil && info.ModTime().Before(cutoff) {
			if os.RemoveAll(filepath.Join(s.baseDir, e.Name())) == nil {
				removed++
			}
		}
	}
	return removed, nil
}

func isBinary(b []byte) bool {
	check := b
	if len(check) > 8192 {
		check = check[:8192]
	}
	for _, c := range check {
		if c == 0 {
			return true
		}
	}
	return !utf8.Valid(check)
}
