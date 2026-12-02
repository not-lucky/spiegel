package txlog_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/sandbox"
	"github.com/spiegel-sync/spiegel/internal/txlog"
)

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestTxLogHistoryAndUndoAllOps(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	trash := t.TempDir()
	logger := txlog.NewLogger(home, "sess1")

	// Prepare initial state:
	// 1. created.txt was created
	_ = os.WriteFile(filepath.Join(root, "created.txt"), []byte("new-file"), 0o644)
	// 2. updated.txt was updated from "v1" -> "v2" (with v1 in trash)
	_ = os.WriteFile(filepath.Join(root, "updated.txt"), []byte("v1"), 0o644)
	updTrash, err := sandbox.BackupToTrash(filepath.Join(root, "updated.txt"), trash, "updated.txt")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, "updated.txt"), []byte("v2"), 0o644)
	// 3. deleted.txt was moved to trash
	_ = os.WriteFile(filepath.Join(root, "deleted.txt"), []byte("gone"), 0o644)
	delTrash, err := sandbox.MoveToTrash(filepath.Join(root, "deleted.txt"), trash, "deleted.txt")
	if err != nil {
		t.Fatal(err)
	}
	// 4. moved_to.txt was moved from moved_from.txt
	_ = os.WriteFile(filepath.Join(root, "moved_to.txt"), []byte("mvdata"), 0o644)

	tx := txlog.Transaction{
		TxID:      txlog.NewTxID(),
		SessionID: "sess1",
		Project:   "proj",
		RootDir:   root,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Method:    "POST /archive",
		Ops: []txlog.OpRecord{
			{Op: "create", Path: "created.txt", AfterSHA256: sha("new-file")},
			{Op: "update", Path: "updated.txt", BeforeSHA256: sha("v1"), AfterSHA256: sha("v2"), TrashPath: updTrash},
			{Op: "delete", Path: "deleted.txt", BeforeSHA256: sha("gone"), TrashPath: delTrash},
			{Op: "move", Path: "moved_to.txt", FromPath: "moved_from.txt", BeforeSHA256: sha("mvdata"), AfterSHA256: sha("mvdata")},
		},
	}
	if err := logger.Append(tx); err != nil {
		t.Fatal(err)
	}

	hist, err := txlog.ReadHistory(home, "sess1", 10)
	if err != nil || len(hist) != 1 || hist[0].TxID != tx.TxID {
		t.Fatalf("ReadHistory mismatch: %+v err=%v", hist, err)
	}

	// Dry-run does not mutate disk
	dryRes, err := txlog.Undo(hist[0], trash, true, false)
	if err != nil || len(dryRes.Actions) != 4 {
		t.Fatalf("Undo dry-run failed: %+v err=%v", dryRes, err)
	}
	if _, err := os.Stat(filepath.Join(root, "created.txt")); err != nil {
		t.Fatal("dry-run removed created.txt!")
	}

	// Local edit conflict blocks undo unless --force
	_ = os.WriteFile(filepath.Join(root, "updated.txt"), []byte("v3-local"), 0o644)
	if _, err := txlog.Undo(hist[0], trash, false, false); err == nil {
		t.Fatal("expected Undo to abort on local edit conflict")
	}
	// Restore v2 so clean undo succeeds
	_ = os.WriteFile(filepath.Join(root, "updated.txt"), []byte("v2"), 0o644)

	if _, err := txlog.Undo(hist[0], trash, false, false); err != nil {
		t.Fatalf("Undo failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "created.txt")); !os.IsNotExist(err) {
		t.Fatal("created.txt was not removed by undo")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "updated.txt")); string(b) != "v1" {
		t.Fatalf("updated.txt not restored to v1: %q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(root, "deleted.txt")); string(b) != "gone" {
		t.Fatalf("deleted.txt not restored: %q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(root, "moved_from.txt")); string(b) != "mvdata" {
		t.Fatalf("moved_from.txt not restored: %q", string(b))
	}
}
