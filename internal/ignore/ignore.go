// Package ignore implements spiegel's 3-tier ignore engine, @include directive loader,
// dynamic reloader, --writable glob matcher, and ignore-check explainer.
package ignore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

type matchKind uint8

const (
	kindGlob matchKind = iota
	kindExact
	kindSuffix     // *.ext (single leading *, no other meta chars)
	kindPrefix     // foo* (single trailing *, no other meta chars)
	kindDoublestar // contains **
)

// Rule represents a single compiled gitignore-style pattern.
type Rule struct {
	Raw      string
	Pattern  string
	Negated  bool
	DirOnly  bool
	Anchored bool // contains a '/' (other than trailing '/')
	Tier     int  // 1=mandatory, 2=security/default, 3=user
	Security bool // true for Tier 2 security ignores
	Source   string
	Line     int

	// Pre-compiled fast-path matching fields.
	kind     matchKind
	literal  string
	patParts []string
}

// CheckResult gives full provenance for `spiegel ignore-check`.
type CheckResult struct {
	Path      string `json:"path"`
	Ignored   bool   `json:"ignored"`
	Writable  bool   `json:"writable"`
	Protected bool   `json:"protected"`
	Rule      string `json:"rule,omitempty"`
	Source    string `json:"source,omitempty"`
	Line      int    `json:"line,omitempty"`
	Tier      int    `json:"tier,omitempty"`
}

// Options configures the ignore matcher.
type Options struct {
	RootDir            string
	TrashDir           string
	CLIIgnores         []string
	WritableGlobs      []string
	RespectGitignore   bool
	NoDefaultIgnores   bool
	UnsafeAllowSecrets bool
}

// Matcher evaluates Tier 1, Tier 2, Tier 3 ignore rules and --writable globs.
// It is safe for concurrent use and dynamically reloads .spiegelignore / @include files.
type Matcher struct {
	opts          Options
	tier1         []Rule
	tier2Security []Rule
	tier2Default  []Rule
	cliRules      []Rule
	writableGlobs []string

	mu           sync.RWMutex
	fileRules    []Rule
	watchedFiles []watchedFile
	hasNegations bool
}

type watchedFile struct {
	path  string
	mtime int64
	size  int64
	hash  string
}

var (
	mandatoryPatterns = []string{
		".spiegel-tmp/",
		".spiegel-trash/",
		".*.spiegel.tmp",
	}

	securityPatterns = []string{
		".git/",
		".hg/",
		".svn/",
		".env",
		".env.*",
		"!.env.example",
		"!.env.template",
		"!.env.sample",
		"*.pem",
		"*.key",
		"id_rsa*",
		"id_ed25519*",
	}

	defaultPatterns = []string{
		"node_modules/",
		"__pycache__/",
		"*.pyc",
		".venv/",
		"venv/",
		"target/",
		"dist/",
		"build/",
		".next/",
		".cache/",
		".DS_Store",
		"Thumbs.db",
		"*.swp",
		"*.swo",
		"*~",
	}
)

// IsProtectedFile returns true if relPath is a remote-read-only control file.
func IsProtectedFile(relPath string) bool {
	switch relPath {
	case ".spiegelignore", ".syncignore", ".spiegel.toml":
		return true
	default:
		return false
	}
}

// New creates and initializes a Matcher.
func New(opts Options) *Matcher {
	m := &Matcher{
		opts:          opts,
		writableGlobs: append([]string(nil), opts.WritableGlobs...),
	}

	// Tier 1: mandatory internal ignores
	for i, p := range mandatoryPatterns {
		m.tier1 = append(m.tier1, compileRule(p, 1, false, "tier1:mandatory", i+1))
	}
	if opts.TrashDir != "" && opts.RootDir != "" {
		if rel, err := filepath.Rel(opts.RootDir, opts.TrashDir); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			relSlash := filepath.ToSlash(rel)
			if !strings.HasSuffix(relSlash, "/") {
				relSlash += "/"
			}
			m.tier1 = append(m.tier1, compileRule(relSlash, 1, false, "tier1:trash-dir", 0))
		}
	}

	// Tier 2: security ignores
	if !opts.UnsafeAllowSecrets {
		for i, p := range securityPatterns {
			m.tier2Security = append(m.tier2Security, compileRule(p, 2, true, "tier2:security", i+1))
		}
	}

	// Tier 2: non-security defaults
	if !opts.NoDefaultIgnores {
		for i, p := range defaultPatterns {
			m.tier2Default = append(m.tier2Default, compileRule(p, 2, false, "tier2:default", i+1))
		}
	}

	// Tier 3: CLI/Config ignores
	for i, p := range opts.CLIIgnores {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "#") {
			continue
		}
		m.cliRules = append(m.cliRules, compileRule(p, 3, false, "cli/config", i+1))
	}

	m.ReloadIfNeeded()
	return m
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[\\")
}

func compileRule(raw string, tier int, security bool, source string, line int) Rule {
	r := Rule{
		Raw:      raw,
		Tier:     tier,
		Security: security,
		Source:   source,
		Line:     line,
	}
	pat := strings.TrimRight(raw, "\r")
	if strings.HasPrefix(pat, "!") {
		r.Negated = true
		pat = pat[1:]
	} else if strings.HasPrefix(pat, `\!`) || strings.HasPrefix(pat, `\#`) {
		pat = pat[1:]
	}
	if strings.HasSuffix(pat, "/") {
		r.DirOnly = true
		pat = strings.TrimSuffix(pat, "/")
	}
	if strings.HasPrefix(pat, "/") {
		r.Anchored = true
		pat = strings.TrimPrefix(pat, "/")
	} else if strings.Contains(pat, "/") {
		r.Anchored = true
	}
	pat = strings.TrimPrefix(pat, "./")
	r.Pattern = pat

	switch {
	case strings.Contains(pat, "**"):
		r.kind = kindDoublestar
		r.patParts = collapseDoublestar(strings.Split(pat, "/"))
	case !hasGlobMeta(pat):
		r.kind = kindExact
		r.literal = pat
	case strings.HasPrefix(pat, "*") && !hasGlobMeta(pat[1:]) && !strings.Contains(pat[1:], "/"):
		r.kind = kindSuffix
		r.literal = pat[1:]
	case strings.HasSuffix(pat, "*") && !hasGlobMeta(pat[:len(pat)-1]) && !strings.Contains(pat[:len(pat)-1], "/"):
		r.kind = kindPrefix
		r.literal = pat[:len(pat)-1]
	default:
		r.kind = kindGlob
	}
	return r
}

func collapseDoublestar(parts []string) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "**" && len(out) > 0 && out[len(out)-1] == "**" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// ReloadIfNeeded checks whether .spiegelignore / .syncignore / @include files changed and reloads them.
func (m *Matcher) ReloadIfNeeded() {
	if m.opts.RootDir == "" {
		return
	}
	m.mu.RLock()
	changed := m.filesChangedLocked()
	m.mu.RUnlock()
	if !changed {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.filesChangedLocked() {
		return
	}

	var rules []Rule
	var watched []watchedFile
	visited := make(map[string]bool)

	if m.opts.RespectGitignore {
		m.loadIgnoreFile(".gitignore", 0, visited, &rules, &watched)
	}

	// Prefer .spiegelignore; fallback to .syncignore if absent.
	if _, err := os.Lstat(filepath.Join(m.opts.RootDir, ".spiegelignore")); err == nil {
		m.loadIgnoreFile(".spiegelignore", 0, visited, &rules, &watched)
	} else {
		// Record .spiegelignore as absent so if it gets created later, we detect it.
		watched = append(watched, watchedFile{path: filepath.Join(m.opts.RootDir, ".spiegelignore"), mtime: -1, size: -1})
		if _, err := os.Lstat(filepath.Join(m.opts.RootDir, ".syncignore")); err == nil {
			m.loadIgnoreFile(".syncignore", 0, visited, &rules, &watched)
		} else {
			watched = append(watched, watchedFile{path: filepath.Join(m.opts.RootDir, ".syncignore"), mtime: -1, size: -1})
		}
	}

	hasNeg := false
	for _, r := range m.cliRules {
		if r.Negated {
			hasNeg = true
			break
		}
	}
	if !hasNeg {
		for _, r := range rules {
			if r.Negated {
				hasNeg = true
				break
			}
		}
	}

	m.fileRules = rules
	m.watchedFiles = watched
	m.hasNegations = hasNeg
}

func (m *Matcher) filesChangedLocked() bool {
	if m.watchedFiles == nil {
		return true
	}
	for _, wf := range m.watchedFiles {
		st, err := os.Lstat(wf.path)
		if err != nil {
			if wf.mtime != -1 {
				return true
			}
			continue
		}
		if wf.mtime == -1 || st.ModTime().UnixNano() != wf.mtime || st.Size() != wf.size {
			return true
		}
	}
	return false
}

func (m *Matcher) loadIgnoreFile(relPath string, depth int, visited map[string]bool, rules *[]Rule, watched *[]watchedFile) {
	if depth > 4 {
		return
	}
	clean := path.Clean(filepath.ToSlash(relPath))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || strings.Contains(clean, `\`) {
		return
	}
	if visited[clean] {
		return
	}
	visited[clean] = true

	fullPath := filepath.Join(m.opts.RootDir, filepath.FromSlash(clean))
	f, err := openNoFollow(fullPath)
	if err != nil {
		*watched = append(*watched, watchedFile{path: fullPath, mtime: -1, size: -1})
		return
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 {
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return
	}
	sum := sha256.Sum256(data)
	*watched = append(*watched, watchedFile{
		path:  fullPath,
		mtime: st.ModTime().UnixNano(),
		size:  st.Size(),
		hash:  hex.EncodeToString(sum[:]),
	})

	lineNo := 0
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		lineNo++
		line := strings.TrimSpace(strings.TrimRight(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "@include ") {
			inc := strings.TrimSpace(strings.TrimPrefix(line, "@include "))
			if inc != "" {
				m.loadIgnoreFile(inc, depth+1, visited, rules, watched)
			}
			continue
		}
		*rules = append(*rules, compileRule(line, 3, false, clean, lineNo))
	}
}

func openNoFollow(fullPath string) (*os.File, error) {
	fd, err := syscall.Open(fullPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), fullPath), nil
}

// IsIgnored returns true if relPath (POSIX slash-separated, no leading slash) is ignored.
func (m *Matcher) IsIgnored(relPath string, isDir bool) bool {
	relPath = cleanRelPath(relPath)
	if matchAnyWithAncestors(m.tier1, relPath, isDir) != nil {
		return true
	}
	if matchSecurityWithAncestors(m.tier2Security, relPath, isDir) != nil {
		return true
	}
	m.mu.RLock()
	fileRules := m.fileRules
	m.mu.RUnlock()

	var matched *Rule
	for i := range m.tier2Default {
		if ruleMatchesPathOrAncestor(&m.tier2Default[i], relPath, isDir) {
			matched = &m.tier2Default[i]
		}
	}
	for i := range m.cliRules {
		if ruleMatchesPathOrAncestor(&m.cliRules[i], relPath, isDir) {
			matched = &m.cliRules[i]
		}
	}
	for i := range fileRules {
		if ruleMatchesPathOrAncestor(&fileRules[i], relPath, isDir) {
			matched = &fileRules[i]
		}
	}
	return matched != nil && !matched.Negated
}

// IsIgnoredWalk is a zero-allocation fast path for directory walkers where
// relPath is already clean POSIX and ancestor directories have already been
// pruned via ShouldSkipDir.
func (m *Matcher) IsIgnoredWalk(relPath string, isDir bool) bool {
	m.mu.RLock()
	fileRules := m.fileRules
	hasNeg := m.hasNegations
	m.mu.RUnlock()

	if hasNeg {
		// Ancestors were not pruned when negations exist, so evaluate ancestors too.
		if matchAnyWithAncestors(m.tier1, relPath, isDir) != nil {
			return true
		}
		if matchSecurityWithAncestors(m.tier2Security, relPath, isDir) != nil {
			return true
		}
		var matched *Rule
		for i := range m.tier2Default {
			if ruleMatchesPathOrAncestor(&m.tier2Default[i], relPath, isDir) {
				matched = &m.tier2Default[i]
			}
		}
		for i := range m.cliRules {
			if ruleMatchesPathOrAncestor(&m.cliRules[i], relPath, isDir) {
				matched = &m.cliRules[i]
			}
		}
		for i := range fileRules {
			if ruleMatchesPathOrAncestor(&fileRules[i], relPath, isDir) {
				matched = &fileRules[i]
			}
		}
		return matched != nil && !matched.Negated
	}

	// Fast path: no negations, ancestors already pruned by ShouldSkipDir.
	if matchAny(m.tier1, relPath, isDir) != nil {
		return true
	}
	if matchSecurity(m.tier2Security, relPath, isDir) != nil {
		return true
	}
	if matchAny(m.tier2Default, relPath, isDir) != nil {
		return true
	}
	if matchAny(m.cliRules, relPath, isDir) != nil {
		return true
	}
	return matchAny(fileRules, relPath, isDir) != nil
}

// ShouldSkipDir returns true if an entire directory subtree can be skipped safely during walking.
func (m *Matcher) ShouldSkipDir(relPath string) bool {
	if relPath == "" || relPath == "." {
		return false
	}
	if matchAny(m.tier1, relPath, true) != nil {
		return true
	}
	if matchSecurity(m.tier2Security, relPath, true) != nil {
		return true
	}
	m.mu.RLock()
	hasNeg := m.hasNegations
	fileRules := m.fileRules
	m.mu.RUnlock()
	if hasNeg {
		// Negations might re-include a child inside this directory.
		return false
	}
	if matchAny(m.tier2Default, relPath, true) != nil {
		return true
	}
	if matchAny(m.cliRules, relPath, true) != nil {
		return true
	}
	return matchAny(fileRules, relPath, true) != nil
}

// IsWritable returns true if relPath is permitted by --writable globs (or if no globs are configured).
func (m *Matcher) IsWritable(relPath string) bool {
	if len(m.writableGlobs) == 0 {
		return true
	}
	for _, g := range m.writableGlobs {
		if MatchGlob(g, relPath) {
			return true
		}
	}
	return false
}

// WritableGlobs returns a copy of the configured --writable globs.
func (m *Matcher) WritableGlobs() []string {
	if len(m.writableGlobs) == 0 {
		return nil
	}
	return append([]string(nil), m.writableGlobs...)
}

// Explain evaluates a path against all ignore tiers, --writable globs, and protected rules.
func (m *Matcher) Explain(relPath string, isDir bool) CheckResult {
	relPath = cleanRelPath(relPath)
	res := CheckResult{
		Path:      relPath,
		Protected: IsProtectedFile(relPath),
		Writable:  m.IsWritable(relPath),
	}

	// Check every ancestor directory too (if parent dir is ignored, child is ignored).
	// Tier 1: Mandatory (cannot be negated)
	if r := matchAnyWithAncestors(m.tier1, relPath, isDir); r != nil {
		res.Ignored = true
		res.Rule = r.Raw
		res.Source = r.Source
		res.Line = r.Line
		res.Tier = 1
		return res
	}

	// Tier 2 Security: cannot be negated by Tier 3 (unless UnsafeAllowSecrets disabled tier2Security)
	if r := matchSecurityWithAncestors(m.tier2Security, relPath, isDir); r != nil {
		res.Ignored = true
		res.Rule = r.Raw
		res.Source = r.Source
		res.Line = r.Line
		res.Tier = 2
		return res
	}

	// Tier 2 Non-Security Defaults + Tier 3 CLI/Config + .spiegelignore (last matching rule wins)
	m.mu.RLock()
	fileRules := m.fileRules
	m.mu.RUnlock()

	var matched *Rule
	for i := range m.tier2Default {
		if ruleMatchesPathOrAncestor(&m.tier2Default[i], relPath, isDir) {
			matched = &m.tier2Default[i]
		}
	}
	for i := range m.cliRules {
		if ruleMatchesPathOrAncestor(&m.cliRules[i], relPath, isDir) {
			matched = &m.cliRules[i]
		}
	}
	for i := range fileRules {
		if ruleMatchesPathOrAncestor(&fileRules[i], relPath, isDir) {
			matched = &fileRules[i]
		}
	}

	if matched != nil && !matched.Negated {
		res.Ignored = true
		res.Rule = matched.Raw
		res.Source = matched.Source
		res.Line = matched.Line
		res.Tier = matched.Tier
	} else if matched != nil && matched.Negated {
		res.Ignored = false
		res.Rule = matched.Raw
		res.Source = matched.Source
		res.Line = matched.Line
		res.Tier = matched.Tier
	}
	return res
}

func cleanRelPath(relPath string) string {
	if relPath == "" {
		return ""
	}
	// Fast path: already clean POSIX path without backslashes, leading ./, //, or ..
	if !strings.HasPrefix(relPath, "./") && !strings.HasPrefix(relPath, "/") &&
		!strings.HasSuffix(relPath, "/") && !strings.Contains(relPath, "\\") &&
		!strings.Contains(relPath, "//") && !strings.Contains(relPath, "/.") {
		return relPath
	}
	return strings.TrimPrefix(path.Clean(filepath.ToSlash(relPath)), "./")
}

func fastBase(relPath string) string {
	if idx := strings.LastIndexByte(relPath, '/'); idx >= 0 {
		return relPath[idx+1:]
	}
	return relPath
}

func matchAny(rules []Rule, relPath string, isDir bool) *Rule {
	for i := range rules {
		if ruleMatches(&rules[i], relPath, isDir) {
			return &rules[i]
		}
	}
	return nil
}

func matchAnyWithAncestors(rules []Rule, relPath string, isDir bool) *Rule {
	for i := range rules {
		if ruleMatchesPathOrAncestor(&rules[i], relPath, isDir) {
			return &rules[i]
		}
	}
	return nil
}

func matchSecurity(rules []Rule, relPath string, isDir bool) *Rule {
	var matched *Rule
	for i := range rules {
		if ruleMatches(&rules[i], relPath, isDir) {
			matched = &rules[i]
		}
	}
	if matched != nil && !matched.Negated {
		return matched
	}
	return nil
}

func matchSecurityWithAncestors(rules []Rule, relPath string, isDir bool) *Rule {
	var matched *Rule
	for i := range rules {
		if ruleMatchesPathOrAncestor(&rules[i], relPath, isDir) {
			matched = &rules[i]
		}
	}
	if matched != nil && !matched.Negated {
		return matched
	}
	return nil
}

func ruleMatchesPathOrAncestor(r *Rule, relPath string, isDir bool) bool {
	if ruleMatches(r, relPath, isDir) {
		return true
	}
	// Check ancestor directory segments for non-negated rules (and dir-only rules).
	idx := 0
	for {
		slash := strings.IndexByte(relPath[idx:], '/')
		if slash < 0 {
			break
		}
		ancestor := relPath[:idx+slash]
		if ruleMatches(r, ancestor, true) {
			return true
		}
		idx += slash + 1
	}
	return false
}

func ruleMatches(r *Rule, relPath string, isDir bool) bool {
	if r.DirOnly && !isDir {
		return false
	}
	if r.Anchored {
		return matchCompiled(r, relPath)
	}
	// Unanchored: match against basename OR full path (if pattern has **).
	base := fastBase(relPath)
	if matchCompiled(r, base) {
		return true
	}
	if r.kind == kindDoublestar {
		return matchCompiled(r, relPath)
	}
	return false
}

func matchCompiled(r *Rule, target string) bool {
	switch r.kind {
	case kindExact:
		return target == r.literal
	case kindSuffix:
		return strings.HasSuffix(target, r.literal) && !strings.ContainsRune(target, '/')
	case kindPrefix:
		return strings.HasPrefix(target, r.literal) && !strings.ContainsRune(target, '/')
	case kindDoublestar:
		return matchDoublestar(r.patParts, strings.Split(target, "/"))
	default:
		ok, err := path.Match(r.Pattern, target)
		return err == nil && ok
	}
}

// MatchGlob matches a POSIX slash-separated path against a glob pattern supporting *, ?, and **.
func MatchGlob(pattern, name string) bool {
	pattern = strings.TrimPrefix(pattern, "./")
	name = strings.TrimPrefix(name, "./")
	if pattern == "" {
		return name == ""
	}
	if !strings.Contains(pattern, "**") {
		if !hasGlobMeta(pattern) {
			return pattern == name
		}
		if strings.HasPrefix(pattern, "*") && !hasGlobMeta(pattern[1:]) && !strings.ContainsRune(pattern[1:], '/') {
			return strings.HasSuffix(name, pattern[1:]) && !strings.ContainsRune(name, '/')
		}
		if strings.HasSuffix(pattern, "*") && !hasGlobMeta(pattern[:len(pattern)-1]) && !strings.ContainsRune(pattern[:len(pattern)-1], '/') {
			return strings.HasPrefix(name, pattern[:len(pattern)-1]) && !strings.ContainsRune(name, '/')
		}
		ok, err := path.Match(pattern, name)
		return err == nil && ok
	}
	return matchDoublestar(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchDoublestar(patParts, nameParts []string) bool {
	pi, ni := 0, 0
	for pi < len(patParts) {
		if patParts[pi] == "**" {
			// Collapse consecutive **
			for pi+1 < len(patParts) && patParts[pi+1] == "**" {
				pi++
			}
			if pi == len(patParts)-1 {
				return true
			}
			for k := ni; k <= len(nameParts); k++ {
				if matchDoublestar(patParts[pi+1:], nameParts[k:]) {
					return true
				}
			}
			return false
		}
		if ni >= len(nameParts) {
			return false
		}
		ok, err := path.Match(patParts[pi], nameParts[ni])
		if err != nil || !ok {
			return false
		}
		pi++
		ni++
	}
	return ni == len(nameParts)
}

// ValidateIgnoreSyntax checks .spiegelignore and @include targets for doctor diagnostics.
func ValidateIgnoreSyntax(rootDir string) []error {
	var errs []error
	p := filepath.Join(rootDir, ".spiegelignore")
	data, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	visited := map[string]bool{".spiegelignore": true}
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimRight(rawLine, "\r"))
		if strings.HasPrefix(line, "@include ") {
			inc := strings.TrimSpace(strings.TrimPrefix(line, "@include "))
			clean := path.Clean(filepath.ToSlash(inc))
			if strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "..") || strings.Contains(clean, `\`) {
				errs = append(errs, errors.New("invalid @include path outside root: "+inc))
				continue
			}
			if visited[clean] {
				errs = append(errs, errors.New("cyclic @include detected: "+inc))
				continue
			}
			visited[clean] = true
			st, serr := os.Lstat(filepath.Join(rootDir, filepath.FromSlash(clean)))
			if serr != nil {
				errs = append(errs, errors.New("@include target missing: "+inc))
			} else if st.Mode()&os.ModeSymlink != 0 {
				errs = append(errs, errors.New("@include target is a symlink (forbidden): "+inc))
			}
		}
	}
	return errs
}
