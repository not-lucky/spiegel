// Package txlog manages committed mutation transaction records (~/.spiegel/logs/<session-id>.tx.jsonl)
// powering `spiegel history` and safe local `spiegel undo`.
package txlog

import (
	"bufio"
	"crypto/rand"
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

	"github.com/spiegel-sync/spiegel/internal/sandbox"
)

// OpRecord captures a single path mutation within a transaction.
type OpRecord struct {
	Op           string `json:"op"` // create, update, delete, move
	Path         string `json:"path"`
	FromPath     string `json:"from_path,omitempty"` // for move
	BeforeSHA256 string `json:"before_sha256,omitempty"`
	AfterSHA256  string `json:"after_sha256,omitempty"`
	TrashPath    string `json:"trash_path,omitempty"`
}

// Transaction represents one committed remote mutation.
type Transaction struct {
	TxID          string     `json:"tx_id"`
	SessionID     string     `json:"session_id"`
	Project       string     `json:"project"`
	RootDir       string     `json:"root_dir"`
	Timestamp     string     `json:"timestamp"`
	TaskID        string     `json:"task_id,omitempty"`
	ClientIP      string     `json:"client_ip,omitempty"`
	Method        string     `json:"method,omitempty"`
	GitCheckpoint string     `json:"git_checkpoint,omitempty"`
	Ops           []OpRecord `json:"ops"`
}

// NewTxID generates a compact sortable transaction ID (tx_<base36ts>_<rand>).
func NewTxID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("tx_%x_%s", time.Now().UTC().UnixMilli(), hex.EncodeToString(b[:]))
}

// NewRequestID generates a compact correlation ID (req_<ts>_<rand>).
func NewRequestID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("req_%x_%s", time.Now().UTC().UnixMilli(), hex.EncodeToString(b[:]))
}

// Logger appends committed transactions to ~/.spiegel/logs/<session-id>.tx.jsonl.
type Logger struct {
	mu   sync.Mutex
	path string
}

// NewLogger creates a transaction logger for sessionID.
func NewLogger(homeDir, sessionID string) *Logger {
	return &Logger{
		path: filepath.Join(homeDir, "logs", sessionID+".tx.jsonl"),
	}
}

// Append writes a Transaction as a single JSONL line.
func (l *Logger) Append(tx Transaction) error {
	if l == nil {
		return nil
	}
	data, err := json.Marshal(tx)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(data, '\n'))
	return err
}

// ReadHistory loads recent transactions (newest first). If sessionID is empty, reads across all *.tx.jsonl files.
func ReadHistory(homeDir, sessionID string, limit int) ([]Transaction, error) {
	logsDir := filepath.Join(homeDir, "logs")
	var files []string
	if sessionID != "" {
		files = []string{filepath.Join(logsDir, sessionID+".tx.jsonl")}
	} else {
		matches, err := filepath.Glob(filepath.Join(logsDir, "*.tx.jsonl"))
		if err != nil {
			return nil, err
		}
		files = matches
	}

	var all []Transaction
	for _, fp := range files {
		f, err := os.Open(fp)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		var rawLines []string
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			rawLines = append(rawLines, line)
			if limit > 0 && len(rawLines) > limit*2 {
				copy(rawLines, rawLines[len(rawLines)-limit:])
				rawLines = rawLines[:limit]
			}
		}
		startIdx := 0
		if limit > 0 && len(rawLines) > limit {
			startIdx = len(rawLines) - limit
		}
		for _, line := range rawLines[startIdx:] {
			var tx Transaction
			if json.Unmarshal([]byte(line), &tx) == nil {
				all = append(all, tx)
			}
		}
		_ = f.Close()
	}

	slices.SortFunc(all, func(a, b Transaction) int {
		return strings.Compare(b.Timestamp, a.Timestamp)
	})
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// UndoResult summarizes what Undo did or would do.
type UndoResult struct {
	TxID    string   `json:"tx_id"`
	DryRun  bool     `json:"dry_run"`
	Actions []string `json:"actions"`
}

// Undo safely rolls back tx, verifying no newer local edits would be clobbered unless force is true.
func Undo(tx Transaction, trashDir string, dryRun, force bool) (*UndoResult, error) {
	res := &UndoResult{TxID: tx.TxID, DryRun: dryRun}
	rootDir := tx.RootDir
	if rootDir == "" {
		return nil, errors.New("transaction missing root_dir")
	}

	// Phase 1: Verify preconditions for every op (in reverse order).
	for i := len(tx.Ops) - 1; i >= 0; i-- {
		op := tx.Ops[i]
		targetAbs := filepath.Join(rootDir, filepath.FromSlash(op.Path))
		switch op.Op {
		case "create", "update":
			if !force && op.AfterSHA256 != "" {
				cur, err := hashAbs(targetAbs)
				if err != nil {
					return nil, fmt.Errorf("cannot undo %s (%s): file missing or unreadable: %w", op.Path, op.Op, err)
				}
				if cur != op.AfterSHA256 {
					return nil, fmt.Errorf("conflict on %s: modified locally since %s (use --force to override)", op.Path, tx.TxID)
				}
			}
			if op.Op == "update" {
				if op.TrashPath == "" {
					return nil, fmt.Errorf("cannot undo update on %s: no trash backup recorded (was --hard-delete enabled?)", op.Path)
				}
				if _, err := os.Stat(op.TrashPath); err != nil {
					return nil, fmt.Errorf("cannot undo update on %s: backup missing at %s", op.Path, op.TrashPath)
				}
			}
		case "delete":
			if !force {
				if _, err := os.Lstat(targetAbs); err == nil {
					return nil, fmt.Errorf("conflict on %s: file was recreated locally since %s (use --force to override)", op.Path, tx.TxID)
				}
			}
			if op.TrashPath == "" {
				return nil, fmt.Errorf("cannot undo delete on %s: no trash backup recorded", op.Path)
			}
			if _, err := os.Stat(op.TrashPath); err != nil {
				return nil, fmt.Errorf("cannot undo delete on %s: backup missing at %s", op.Path, op.TrashPath)
			}
		case "move":
			if !force && op.AfterSHA256 != "" {
				cur, err := hashAbs(targetAbs)
				if err != nil || cur != op.AfterSHA256 {
					return nil, fmt.Errorf("conflict on %s: moved file changed locally since %s (use --force to override)", op.Path, tx.TxID)
				}
			}
		}
	}

	// Phase 2: Execute (or report dry-run).
	for i := len(tx.Ops) - 1; i >= 0; i-- {
		op := tx.Ops[i]
		targetAbs := filepath.Join(rootDir, filepath.FromSlash(op.Path))
		switch op.Op {
		case "create":
			res.Actions = append(res.Actions, "remove created "+op.Path)
			if !dryRun {
				if trashDir != "" {
					_, _ = sandbox.MoveToTrash(targetAbs, trashDir, op.Path)
				} else {
					_ = os.Remove(targetAbs)
				}
				sandbox.PruneEmptyParents(rootDir, op.Path)
			}
		case "update", "delete":
			res.Actions = append(res.Actions, "restore "+op.Path+" from trash")
			if !dryRun {
				if err := os.MkdirAll(filepath.Dir(targetAbs), 0o755); err != nil {
					return nil, err
				}
				if err := sandbox.CopyToTrash(op.TrashPath, targetAbs); err != nil {
					return nil, err
				}
			}
		case "move":
			fromAbs := filepath.Join(rootDir, filepath.FromSlash(op.FromPath))
			res.Actions = append(res.Actions, fmt.Sprintf("move %s back to %s", op.Path, op.FromPath))
			if !dryRun {
				if err := os.MkdirAll(filepath.Dir(fromAbs), 0o755); err != nil {
					return nil, err
				}
				if err := os.Rename(targetAbs, fromAbs); err != nil {
					return nil, err
				}
				sandbox.PruneEmptyParents(rootDir, op.Path)
				if op.TrashPath != "" {
					_ = sandbox.CopyToTrash(op.TrashPath, targetAbs)
				}
			}
		}
	}
	return res, nil
}

func hashAbs(abs string) (string, error) {
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
