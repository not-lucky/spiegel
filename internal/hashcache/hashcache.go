// Package hashcache provides a 32-shard stat-keyed SHA-256 cache and fast
// parallel directory walkers for /manifest and /tree.
package hashcache

import (
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spiegel-sync/spiegel/internal/ignore"
	"github.com/spiegel-sync/spiegel/internal/pool"
	"github.com/spiegel-sync/spiegel/internal/sandbox"
	"golang.org/x/text/unicode/norm"
)

const numShards = 32

type statSig struct {
	size      int64
	mtimeNano int64
	mode      fs.FileMode
}

type cacheEntry struct {
	sig    statSig
	sha256 string
}

type shard struct {
	mu sync.RWMutex
	m  map[string]cacheEntry
}

// CacheStats summarizes hash cache utilization.
type CacheStats struct {
	Entries int   `json:"entries"`
	Hits    int64 `json:"hits"`
	Misses  int64 `json:"misses"`
}

// Cache caches file SHA-256 digests keyed by relative path and (size, mtime, mode).
type Cache struct {
	shards [numShards]shard
	hits   atomic.Int64
	misses atomic.Int64
}

// New creates a sharded hash cache.
func New() *Cache {
	c := &Cache{}
	for i := range numShards {
		c.shards[i].m = make(map[string]cacheEntry, 64)
	}
	return c
}

// Stats returns the current entry count, cache hits, and cache misses.
func (c *Cache) Stats() CacheStats {
	if c == nil {
		return CacheStats{}
	}
	entries := 0
	for i := range numShards {
		c.shards[i].mu.RLock()
		entries += len(c.shards[i].m)
		c.shards[i].mu.RUnlock()
	}
	return CacheStats{
		Entries: entries,
		Hits:    c.hits.Load(),
		Misses:  c.misses.Load(),
	}
}

func (c *Cache) shardFor(key string) *shard {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return &c.shards[h&(numShards-1)]
}

// Get returns the cached SHA-256 if the stat signature matches.
func (c *Cache) Get(relPath string, st os.FileInfo) (string, bool) {
	sig := statSig{size: st.Size(), mtimeNano: st.ModTime().UnixNano(), mode: st.Mode()}
	sh := c.shardFor(relPath)
	sh.mu.RLock()
	e, ok := sh.m[relPath]
	sh.mu.RUnlock()
	if ok && e.sig == sig {
		c.hits.Add(1)
		return e.sha256, true
	}
	c.misses.Add(1)
	return "", false
}

// Set stores a computed SHA-256 for relPath with its stat signature.
func (c *Cache) Set(relPath string, st os.FileInfo, sum string) {
	sig := statSig{size: st.Size(), mtimeNano: st.ModTime().UnixNano(), mode: st.Mode()}
	sh := c.shardFor(relPath)
	sh.mu.Lock()
	if len(sh.m) > 8192 {
		clear(sh.m)
	}
	sh.m[relPath] = cacheEntry{sig: sig, sha256: sum}
	sh.mu.Unlock()
}

// Invalidate removes relPath from the cache.
func (c *Cache) Invalidate(relPath string) {
	sh := c.shardFor(relPath)
	sh.mu.Lock()
	delete(sh.m, relPath)
	sh.mu.Unlock()
}

// HashFile returns the SHA-256 of relPath under rootDir, using the cache when valid.
func (c *Cache) HashFile(rootDir, relPath string, st os.FileInfo) (string, error) {
	if c != nil {
		if sum, ok := c.Get(relPath, st); ok {
			return sum, nil
		}
	}
	f, fst, err := sandbox.OpenRegularFile(rootDir, relPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := pool.GetSHA256()
	defer pool.PutSHA256(h)
	if _, err := pool.Copy(h, f); err != nil {
		return "", err
	}
	var sumBuf [32]byte
	sum := hex.EncodeToString(h.Sum(sumBuf[:0]))
	if c != nil {
		c.Set(relPath, fst, sum)
	}
	return sum, nil
}

// ManifestEntry represents a single file in GET /manifest.
type ManifestEntry struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	Mode      string `json:"mode"`
	Mtime     string `json:"mtime"`
	Oversized bool   `json:"oversized,omitempty"`
}

// TreeEntry represents a single file in GET /tree (no hashing).
type TreeEntry struct {
	Path      string `json:"path"`
	Type      string `json:"type"`
	Size      int64  `json:"size"`
	Mode      string `json:"mode"`
	Mtime     string `json:"mtime"`
	MtimeUnix int64  `json:"-"`
}

// FilterOptions configures prefix, glob, depth, and since filtering.
type FilterOptions struct {
	Prefix      string
	Glob        string
	Depth       int // <= 0 means unlimited
	SinceUnix   int64
	MaxFileSize int64
}

type walkItem struct {
	relPath string
	info    os.FileInfo
}

// WalkTree scans non-ignored regular files without hashing.
func WalkTree(rootDir string, matcher *ignore.Matcher, opts FilterOptions) ([]TreeEntry, int64, error) {
	matcher.ReloadIfNeeded()
	items, err := collectFiles(rootDir, matcher, opts)
	if err != nil {
		return nil, 0, err
	}
	entries := make([]TreeEntry, 0, len(items))
	var totalBytes int64
	var tsBuf [32]byte
	for _, it := range items {
		mt := it.info.ModTime()
		totalBytes += it.info.Size()
		entries = append(entries, TreeEntry{
			Path:      it.relPath,
			Type:      "file",
			Size:      it.info.Size(),
			Mode:      sandbox.FormatMode(it.info.Mode()),
			Mtime:     string(mt.UTC().AppendFormat(tsBuf[:0], time.RFC3339)),
			MtimeUnix: mt.Unix(),
		})
	}
	return entries, totalBytes, nil
}

// WalkManifest scans non-ignored regular files and hashes cache misses in parallel.
// Returns sorted entries (UTF-8 lexicographical order), totalBytes, and canonical manifestSHA256.
func WalkManifest(rootDir string, matcher *ignore.Matcher, cache *Cache, opts FilterOptions) ([]ManifestEntry, int64, string, error) {
	matcher.ReloadIfNeeded()
	items, err := collectFiles(rootDir, matcher, opts)
	if err != nil {
		return nil, 0, "", err
	}

	entries := make([]ManifestEntry, len(items))
	var toHash []int
	var tsBuf [32]byte

	for i, it := range items {
		oversized := opts.MaxFileSize > 0 && it.info.Size() > opts.MaxFileSize
		entries[i] = ManifestEntry{
			Path:      it.relPath,
			Size:      it.info.Size(),
			Mode:      sandbox.FormatMode(it.info.Mode()),
			Mtime:     string(it.info.ModTime().UTC().AppendFormat(tsBuf[:0], time.RFC3339)),
			Oversized: oversized,
		}
		if oversized {
			continue
		}
		if cache != nil {
			if sum, ok := cache.Get(it.relPath, it.info); ok {
				entries[i].SHA256 = sum
				continue
			}
		}
		toHash = append(toHash, i)
	}

	// Hash cache misses concurrently with a bounded worker pool.
	if len(toHash) > 0 {
		workers := min(max(runtime.GOMAXPROCS(0), 2), len(toHash))
		jobs := make(chan int, len(toHash))
		for _, idx := range toHash {
			jobs <- idx
		}
		close(jobs)

		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for idx := range jobs {
					it := items[idx]
					if sum, err := cache.HashFile(rootDir, it.relPath, it.info); err == nil {
						entries[idx].SHA256 = sum
					}
				}
			})
		}
		wg.Wait()
	}

	// Filter out any entries that vanished mid-walk and sort lexicographically.
	out := entries[:0]
	var totalBytes int64
	for _, e := range entries {
		if !e.Oversized && e.SHA256 == "" {
			continue
		}
		totalBytes += e.Size
		out = append(out, e)
	}
	if !slices.IsSortedFunc(out, func(a, b ManifestEntry) int {
		return strings.Compare(a.Path, b.Path)
	}) {
		slices.SortFunc(out, func(a, b ManifestEntry) int {
			return strings.Compare(a.Path, b.Path)
		})
	}

	// Compute canonical manifest SHA-256 over "<sha256> <mode> <path>\n" with pooled hasher & scratch buffer
	mh := pool.GetSHA256()
	defer pool.PutSHA256(mh)
	scratch := make([]byte, 0, 256)
	for _, e := range out {
		scratch = append(scratch[:0], e.SHA256...)
		scratch = append(scratch, ' ')
		scratch = append(scratch, e.Mode...)
		scratch = append(scratch, ' ')
		scratch = append(scratch, e.Path...)
		scratch = append(scratch, '\n')
		_, _ = mh.Write(scratch)
	}
	var sumBuf [32]byte
	return out, totalBytes, hex.EncodeToString(mh.Sum(sumBuf[:0])), nil
}

// isASCII reports whether s consists exclusively of 7-bit ASCII bytes.
// ASCII strings are already in Unicode NFC form, allowing callers to skip norm.NFC.String.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func normalizeSlashPath(rel string) string {
	s := filepath.ToSlash(rel)
	if isASCII(s) {
		return s
	}
	return norm.NFC.String(s)
}

func collectFiles(rootDir string, matcher *ignore.Matcher, opts FilterOptions) ([]walkItem, error) {
	startDir := rootDir
	if opts.Prefix != "" {
		startDir = filepath.Join(rootDir, filepath.FromSlash(opts.Prefix))
		st, err := os.Lstat(startDir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return nil, nil
		}
	}

	items := make([]walkItem, 0, 64)
	prefixDepth := 0
	if opts.Prefix != "" {
		prefixDepth = strings.Count(opts.Prefix, "/") + 1
	}
	rootPrefix := rootDir
	if !strings.HasSuffix(rootPrefix, string(os.PathSeparator)) {
		rootPrefix += string(os.PathSeparator)
	}

	err := filepath.WalkDir(startDir, func(absPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // skip unreadable entries cleanly
		}
		if absPath == rootDir {
			return nil
		}
		var rel string
		if strings.HasPrefix(absPath, rootPrefix) {
			rel = absPath[len(rootPrefix):]
		} else {
			var err error
			rel, err = filepath.Rel(rootDir, absPath)
			if err != nil {
				return nil
			}
		}
		relSlash := normalizeSlashPath(rel)

		// Reject symlinks and special files immediately.
		typ := d.Type()
		if typ&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if matcher.ShouldSkipDir(relSlash) {
				return filepath.SkipDir
			}
			if opts.Depth > 0 {
				depth := strings.Count(relSlash, "/") + 1 - prefixDepth
				if depth >= opts.Depth {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !typ.IsRegular() {
			return nil
		}
		if matcher.IsIgnoredWalk(relSlash, false) {
			return nil
		}
		if opts.Depth > 0 {
			depth := strings.Count(relSlash, "/") + 1 - prefixDepth
			if depth > opts.Depth {
				return nil
			}
		}
		if opts.Glob != "" && !ignore.MatchGlob(opts.Glob, relSlash) {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		if opts.SinceUnix > 0 && info.ModTime().Unix() < opts.SinceUnix {
			return nil
		}
		items = append(items, walkItem{relPath: relSlash, info: info})
		return nil
	})
	return items, err
}
