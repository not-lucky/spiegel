package hashcache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/ignore"
)

func TestWalkManifestFiltersAndOversized(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "sub", "deep"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("small"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "sub", "b.go"), []byte("package sub\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "sub", "deep", "big.bin"), make([]byte, 1024), 0o644)

	m := ignore.New(ignore.Options{RootDir: root})
	c := New()

	// Prefix + MaxFileSize marks big.bin oversized without hashing it
	entries, total, sha1, err := WalkManifest(root, m, c, FilterOptions{
		Prefix:      "sub",
		MaxFileSize: 512,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || total < 1024 || sha1 == "" {
		t.Fatalf("unexpected manifest: entries=%d total=%d sha=%q", len(entries), total, sha1)
	}
	foundOversized := false
	for _, e := range entries {
		if e.Path == "sub/deep/big.bin" && e.Oversized && e.SHA256 == "" {
			foundOversized = true
		}
	}
	if !foundOversized {
		t.Fatalf("expected sub/deep/big.bin marked oversized: %+v", entries)
	}

	// Second walk hits cache
	_, _, sha2, err := WalkManifest(root, m, c, FilterOptions{
		Prefix:      "sub",
		MaxFileSize: 512,
	})
	if err != nil || sha1 != sha2 {
		t.Fatalf("manifest SHA mismatch on cached walk: %q vs %q (err=%v)", sha1, sha2, err)
	}
	st := c.Stats()
	if st.Hits == 0 {
		t.Fatalf("expected cache hits > 0, got %+v", st)
	}

	// WalkTree with depth limit
	tree, _, err := WalkTree(root, m, FilterOptions{Depth: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(tree) != 1 || tree[0].Path != "a.txt" {
		t.Fatalf("expected only depth-1 a.txt, got %+v", tree)
	}

	// SinceUnix in the future returns empty
	future, _, err := WalkTree(root, m, FilterOptions{SinceUnix: time.Now().Add(time.Hour).Unix()})
	if err != nil || len(future) != 0 {
		t.Fatalf("expected 0 future entries, got %d (err=%v)", len(future), err)
	}
}
