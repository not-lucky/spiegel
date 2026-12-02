package stage_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spiegel-sync/spiegel/internal/stage"
)

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestStageIsolationDiffApplyConflictsAndDiscard(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	trash := t.TempDir()

	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("orig-a\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "b.txt"), []byte("orig-b\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "c.txt"), []byte("orig-c\n"), 0o644)

	st := stage.NewStore(home, root, "proj", trash)

	// Task 1: update a.txt, delete b.txt, move c.txt -> d.txt, create e.txt
	if err := st.StagePut("task-1", "a.txt", sha("orig-a\n"), sha("new-a\n"), "0644", []byte("new-a\n")); err != nil {
		t.Fatal(err)
	}
	if err := st.StageDelete("task-1", "b.txt", sha("orig-b\n")); err != nil {
		t.Fatal(err)
	}
	if err := st.StageMove("task-1", "c.txt", "d.txt", sha("orig-c\n"), "0644", []byte("orig-c\n")); err != nil {
		t.Fatal(err)
	}
	if err := st.StagePut("task-1", "e.txt", "", sha("new-e\n"), "0755", []byte("new-e\n")); err != nil {
		t.Fatal(err)
	}

	// Task 2: isolated separate task
	if err := st.StagePut("task-2", "other.txt", "", sha("x\n"), "0644", []byte("x\n")); err != nil {
		t.Fatal(err)
	}

	tasks, err := st.ListTasks()
	if err != nil || len(tasks) != 2 {
		t.Fatalf("expected 2 staged tasks, got %d err=%v", len(tasks), err)
	}

	diffText, _, err := st.DiffTask("task-1")
	if err != nil || !strings.Contains(diffText, "+new-a") || !strings.Contains(diffText, "rename to d.txt") {
		t.Fatalf("unexpected diffText:\n%s", diffText)
	}

	// Base-hash conflict detection: modify a.txt locally before apply
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("local-edit\n"), 0o644)
	if _, err := st.ApplyTask("task-1", nil, false); err == nil {
		t.Fatal("expected ApplyTask to abort when live a.txt drifted from base hash")
	}

	// Restore a.txt -> clean selective apply of just e.txt
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("orig-a\n"), 0o644)
	applied, err := st.ApplyTask("task-1", map[string]bool{"e.txt": true}, false)
	if err != nil || len(applied) != 1 {
		t.Fatalf("selective apply failed: %v %v", applied, err)
	}
	info, err := os.Stat(filepath.Join(root, "e.txt"))
	if err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("e.txt missing or lost exec bit: %v", err)
	}

	// Apply remaining ops in task-1
	applied, err = st.ApplyTask("task-1", nil, false)
	if err != nil || len(applied) != 3 {
		t.Fatalf("remaining apply failed: %v %v", applied, err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(got) != "new-a\n" {
		t.Fatalf("a.txt not updated: %q", string(got))
	}
	if _, err := os.Stat(filepath.Join(root, "b.txt")); !os.IsNotExist(err) {
		t.Fatal("b.txt should be deleted")
	}
	if got, _ := os.ReadFile(filepath.Join(root, "d.txt")); string(got) != "orig-c\n" {
		t.Fatalf("d.txt move failed: %q", string(got))
	}

	// Discard task-2
	if err := st.DiscardTask("task-2"); err != nil {
		t.Fatal(err)
	}
	tasks, _ = st.ListTasks()
	if len(tasks) != 0 {
		t.Fatalf("expected 0 remaining tasks, got %d", len(tasks))
	}
}
