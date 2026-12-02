package sandbox_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/spiegel-sync/spiegel/internal/sandbox"
)

func TestPathValidationAndNFC(t *testing.T) {
	// Valid paths + NFD -> NFC normalization ("e\u0301" -> "\u00e9")
	got, err := sandbox.ValidateRelPath("dir/cafe\u0301.txt", false)
	if err != nil || got != "dir/caf\u00e9.txt" {
		t.Fatalf("NFC normalization failed: got=%q err=%v", got, err)
	}

	// Depth 32 allowed, 33 rejected
	d32 := strings.Repeat("a/", 31) + "b"
	if _, err := sandbox.ValidateRelPath(d32, false); err != nil {
		t.Fatalf("depth 32 should be valid: %v", err)
	}
	d33 := strings.Repeat("a/", 32) + "b"
	if _, err := sandbox.ValidateRelPath(d33, false); !errors.Is(err, sandbox.ErrInvalidPath) {
		t.Fatalf("depth 33 should fail with ErrInvalidPath, got %v", err)
	}

	invalid := []string{
		"", "/abs", "trailing/", "a//b", ".", "..", "a/../b", "a/./b",
		`a\b`, "a\x00b", "a\nb", "a\x1fb", string([]byte{0xff, 0xfe}),
	}
	for _, p := range invalid {
		if _, err := sandbox.ValidateRelPath(p, false); !errors.Is(err, sandbox.ErrInvalidPath) {
			t.Fatalf("ValidateRelPath(%q): expected ErrInvalidPath, got %v", p, err)
		}
	}

	// Single RFC 3986 decode rejects %2e%2e%2f and %00 and %5c
	for _, raw := range []string{"%2e%2e/etc/passwd", "a%00b", "a%5cb"} {
		if _, err := sandbox.DecodeAndValidateURLPath(raw); !errors.Is(err, sandbox.ErrInvalidPath) {
			t.Fatalf("DecodeAndValidateURLPath(%q): expected ErrInvalidPath, got %v", raw, err)
		}
	}

	// Task ID validation
	if !sandbox.ValidateTaskID("fix-auth_1.2") {
		t.Fatal("valid task ID rejected")
	}
	for _, bad := range []string{"", ".", "..", "a/b", "has space", strings.Repeat("x", 65)} {
		if sandbox.ValidateTaskID(bad) {
			t.Fatalf("invalid task ID %q accepted", bad)
		}
	}
}

func TestOpenRegularFileAndSpecialTypes(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "sub/ok.txt"), []byte("hello"), 0o644)
	_ = os.Symlink("/etc/hosts", filepath.Join(root, "leaf_link"))
	_ = os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "dir_link"))
	_ = syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644)

	// Regular file succeeds
	f, st, err := sandbox.OpenRegularFile(root, "sub/ok.txt")
	if err != nil || st.Size() != 5 {
		t.Fatalf("OpenRegularFile ok.txt failed: %v", err)
	}
	_ = f.Close()

	// Leaf symlink -> ErrForbiddenFileType
	if _, _, err := sandbox.OpenRegularFile(root, "leaf_link"); !errors.Is(err, sandbox.ErrForbiddenFileType) {
		t.Fatalf("leaf symlink: expected ErrForbiddenFileType, got %v", err)
	}
	// Intermediate dir symlink -> ErrForbiddenFileType
	if _, _, err := sandbox.OpenRegularFile(root, "dir_link/ok.txt"); !errors.Is(err, sandbox.ErrForbiddenFileType) {
		t.Fatalf("dir symlink: expected ErrForbiddenFileType, got %v", err)
	}
	// Directory -> ErrPathConflict
	if _, _, err := sandbox.OpenRegularFile(root, "sub"); !errors.Is(err, sandbox.ErrPathConflict) {
		t.Fatalf("directory: expected ErrPathConflict, got %v", err)
	}
	// FIFO -> ErrForbiddenFileType
	if _, _, err := sandbox.OpenRegularFile(root, "pipe"); !errors.Is(err, sandbox.ErrForbiddenFileType) {
		t.Fatalf("FIFO: expected ErrForbiddenFileType, got %v", err)
	}
	// Missing -> ErrNotFound
	if _, _, err := sandbox.OpenRegularFile(root, "nope.txt"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("missing: expected ErrNotFound, got %v", err)
	}
}

func TestCaseCollisionParentDirsPruneAndTrash(t *testing.T) {
	root := t.TempDir()
	trash := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "app.go"), []byte("package main"), 0o644)

	if err := sandbox.CheckCaseCollision(root, "App.go"); !errors.Is(err, sandbox.ErrPathConflict) {
		t.Fatalf("expected case collision ErrPathConflict, got %v", err)
	}
	if err := sandbox.CheckCaseCollision(root, "app.go"); err != nil {
		t.Fatalf("exact case match should succeed: %v", err)
	}

	// EnsureParentDirs rejects regular file as parent
	if err := sandbox.EnsureParentDirs(root, "app.go/child.txt"); !errors.Is(err, sandbox.ErrPathConflict) {
		t.Fatalf("file-as-parent expected ErrPathConflict, got %v", err)
	}

	// MoveToTrash + PruneEmptyParents
	if err := sandbox.EnsureParentDirs(root, "a/b/c/file.txt"); err != nil {
		t.Fatal(err)
	}
	fp := filepath.Join(root, "a/b/c/file.txt")
	_ = os.WriteFile(fp, []byte("bye"), 0o644)
	tp, err := sandbox.MoveToTrash(fp, trash, "a/b/c/file.txt")
	if err != nil {
		t.Fatalf("MoveToTrash failed: %v", err)
	}
	if _, err := os.Stat(tp); err != nil {
		t.Fatalf("trashed file missing at %s", tp)
	}
	sandbox.PruneEmptyParents(root, "a/b/c/file.txt")
	if _, err := os.Stat(filepath.Join(root, "a")); !os.IsNotExist(err) {
		t.Fatal("expected empty parent 'a' to be pruned")
	}
	// Root dir itself must remain intact
	if _, err := os.Stat(root); err != nil {
		t.Fatal("rootDir was deleted by PruneEmptyParents!")
	}
}
