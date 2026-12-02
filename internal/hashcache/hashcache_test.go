package hashcache_test

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/hashcache"
	"github.com/spiegel-sync/spiegel/internal/ignore"
	"golang.org/x/text/unicode/norm"
)

func TestHashCacheAndParallelWalk(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "a/b"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "node_modules/x"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "a/b/c.txt"), []byte("ccc"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "a/d.go"), []byte("package a"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "big.bin"), make([]byte, 2048), 0o644)
	_ = os.WriteFile(filepath.Join(root, "node_modules/x/y.js"), []byte("ignored"), 0o644)
	_ = os.Symlink("/etc/hosts", filepath.Join(root, "sym"))

	m := ignore.New(ignore.Options{RootDir: root})
	cache := hashcache.New()

	entries, total, msha1, err := hashcache.WalkManifest(root, m, cache, hashcache.FilterOptions{MaxFileSize: 1024})
	if err != nil {
		t.Fatalf("WalkManifest: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries (2 normal + 1 oversized), got %d: %+v", len(entries), entries)
	}
	if entries[0].Path != "a/b/c.txt" || entries[1].Path != "a/d.go" || entries[2].Path != "big.bin" || !entries[2].Oversized {
		t.Fatalf("unexpected ordering or oversized flag: %+v", entries)
	}
	if total != 3+9+2048 {
		t.Fatalf("unexpected totalBytes: %d", total)
	}
	st1 := cache.Stats()
	if st1.Entries != 2 || st1.Misses == 0 {
		t.Fatalf("unexpected initial cache stats: %+v", st1)
	}

	// Second walk hits cache identically and increments hit counter
	_, _, msha2, err := hashcache.WalkManifest(root, m, cache, hashcache.FilterOptions{MaxFileSize: 1024})
	if err != nil || msha1 != msha2 {
		t.Fatalf("manifest SHA mismatch on cached walk: %s vs %s", msha1, msha2)
	}
	st2 := cache.Stats()
	if st2.Hits < 2 {
		t.Fatalf("expected >=2 cache hits on second walk, got %+v", st2)
	}

	// Explicit Invalidate removes entry
	cache.Invalidate("a/d.go")
	if got := cache.Stats().Entries; got != 1 {
		t.Fatalf("expected 1 cache entry after Invalidate, got %d", got)
	}

	// Modifying file invalidates stat signature automatically
	time.Sleep(15 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(root, "a/d.go"), []byte("package a_v2"), 0o644)
	_, _, msha3, err := hashcache.WalkManifest(root, m, cache, hashcache.FilterOptions{MaxFileSize: 1024})
	if err != nil || msha3 == msha1 {
		t.Fatal("expected manifest SHA to change after file edit")
	}

	// WalkTree depth=1 returns only top-level file (big.bin)
	tree, _, err := hashcache.WalkTree(root, m, hashcache.FilterOptions{Depth: 1})
	if err != nil || len(tree) != 1 || tree[0].Path != "big.bin" {
		t.Fatalf("WalkTree depth=1 unexpected: %+v err=%v", tree, err)
	}

	// Prefix + Glob + Nonexistent prefix filtering
	sub, _, err := hashcache.WalkTree(root, m, hashcache.FilterOptions{Prefix: "a", Glob: "**/*.go"})
	if err != nil || len(sub) != 1 || sub[0].Path != "a/d.go" {
		t.Fatalf("WalkTree prefix+glob unexpected: %+v err=%v", sub, err)
	}
	missing, _, err := hashcache.WalkTree(root, m, hashcache.FilterOptions{Prefix: "does-not-exist"})
	if err != nil || len(missing) != 0 {
		t.Fatalf("WalkTree nonexistent prefix unexpected: %+v err=%v", missing, err)
	}

	// Concurrent cache access under -race
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _, _, _ = hashcache.WalkManifest(root, m, cache, hashcache.FilterOptions{})
		})
	}
	wg.Wait()
}

func TestUnicodeNFCAndNilCache(t *testing.T) {
	root := t.TempDir()
	// NFD-encoded "cafe\u0301.txt" should normalize to NFC "café.txt"
	nfcName := norm.NFC.String("café.txt")
	_ = os.WriteFile(filepath.Join(root, nfcName), []byte("espresso"), 0o644)

	m := ignore.New(ignore.Options{RootDir: root})
	entries, _, sha, err := hashcache.WalkManifest(root, m, nil, hashcache.FilterOptions{})
	if err != nil {
		t.Fatalf("WalkManifest nil cache: %v", err)
	}
	if len(entries) != 1 || entries[0].Path != nfcName || sha == "" {
		t.Fatalf("expected NFC normalized path %q, got %+v", nfcName, entries)
	}

	var nilCache *hashcache.Cache
	if cs := nilCache.Stats(); cs.Entries != 0 || cs.Hits != 0 {
		t.Fatalf("nil cache stats should be zero, got %+v", cs)
	}
}
