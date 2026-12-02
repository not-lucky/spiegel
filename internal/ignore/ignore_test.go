package ignore_test

import (
	"os"
	"strings"
	"path/filepath"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/ignore"
)

func TestIgnoreTiersAndNegationSafety(t *testing.T) {
	root := t.TempDir()
	// Attempt to un-ignore Tier 1, Tier 2 security, and Tier 2 default in .spiegelignore
	_ = os.WriteFile(filepath.Join(root, ".spiegelignore"), []byte(
		"!.spiegel-tmp/x\n"+
			"!.env\n"+
			"!.git/config\n"+
			"!dist/\n"+
			"!dist/bundle.js\n"+
			"*.tmp\n"+
			"!keep.tmp\n",
	), 0o644)

	m := ignore.New(ignore.Options{RootDir: root})

	// Tier 1 mandatory CANNOT be negated
	if !m.IsIgnored(".spiegel-tmp/x", false) {
		t.Fatal("Tier 1 .spiegel-tmp/x was un-ignored!")
	}
	// Tier 2 security CANNOT be negated
	for _, sec := range []string{".env", ".env.production", ".git/config", "certs/server.key", "id_rsa", "id_ed25519.pub"} {
		if !m.IsIgnored(sec, false) {
			t.Fatalf("Tier 2 security path %s should be ignored", sec)
		}
	}
	// Allowed .env templates
	for _, ok := range []string{".env.example", ".env.template", ".env.sample"} {
		if m.IsIgnored(ok, false) {
			t.Fatalf("%s should NOT be ignored", ok)
		}
	}
	// Tier 2 non-security CAN be negated
	if m.IsIgnored("dist/bundle.js", false) {
		t.Fatal("!dist/bundle.js should re-include Tier 2 default")
	}
	if !m.IsIgnored("node_modules/pkg/index.js", false) {
		t.Fatal("node_modules should be ignored by default")
	}
	// Tier 3 rule + negation
	if !m.IsIgnored("foo.tmp", false) {
		t.Fatal("foo.tmp should be ignored by .spiegelignore")
	}
	if m.IsIgnored("keep.tmp", false) {
		t.Fatal("keep.tmp should be re-included by !keep.tmp")
	}
	// Protected files
	for _, pf := range []string{".spiegelignore", ".syncignore", ".spiegel.toml"} {
		if !ignore.IsProtectedFile(pf) {
			t.Fatalf("%s should be protected", pf)
		}
	}
}

func TestIgnoreIncludeCyclesSymlinksAndDynamicReload(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, ".gitignore"), []byte("generated/\n@include .spiegelignore\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, ".spiegelignore"), []byte("@include .gitignore\n*.bak\n"), 0o644)

	m := ignore.New(ignore.Options{RootDir: root})
	if !m.IsIgnored("generated/out.go", false) {
		t.Fatal("@include .gitignore rule not applied")
	}
	if !m.IsIgnored("a.bak", false) {
		t.Fatal(".spiegelignore *.bak not applied")
	}
	if m.IsIgnored("notes.txt", false) {
		t.Fatal("notes.txt should not be ignored yet")
	}

	// Dynamic reload without restart
	time.Sleep(15 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(root, ".spiegelignore"), []byte("@include .gitignore\n*.bak\nnotes.txt\n"), 0o644)
	m.ReloadIfNeeded()
	res := m.Explain("notes.txt", false)
	if !res.Ignored || res.Source != ".spiegelignore" || res.Line != 3 {
		t.Fatalf("dynamic reload failed: %+v", res)
	}

	// ValidateIgnoreSyntax detects symlink @include and traversal @include
	_ = os.Symlink("/etc/hosts", filepath.Join(root, "link.ignore"))
	_ = os.WriteFile(filepath.Join(root, ".spiegelignore"), []byte("@include link.ignore\n@include ../outside\n"), 0o644)
	errs := ignore.ValidateIgnoreSyntax(root)
	if len(errs) != 2 {
		t.Fatalf("expected 2 syntax warnings, got %v", errs)
	}
}

func TestMatchGlobAndWritable(t *testing.T) {
	m := ignore.New(ignore.Options{
		RootDir:       t.TempDir(),
		WritableGlobs: []string{"src/**", "docs/*.md"},
	})
	if !m.IsWritable("src/a/b/c.go") || !m.IsWritable("docs/readme.md") {
		t.Fatal("expected matching writable paths to be allowed")
	}
	if m.IsWritable("README.md") || m.IsWritable("docs/sub/a.md") {
		t.Fatal("expected non-matching paths to be rejected")
	}
}

func TestIsIgnoredWalkParityAndCompiledKinds(t *testing.T) {
	root := t.TempDir()
	ignoreBody := strings.Join([]string{
		"*.log",
		"secret_*",
		"exact.txt",
		"docs/**/*.tmp",
		"build_out/",
		"foo/bar.gen",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(root, ".spiegelignore"), []byte(ignoreBody), 0o644); err != nil {
		t.Fatal(err)
	}
	m := ignore.New(ignore.Options{RootDir: root})
	cases := []struct {
		path    string
		isDir   bool
		ignored bool
	}{
		{"app.log", false, true},
		{"nested/app.log", false, true},
		{"secret_token.txt", false, true},
		{"sub/secret_123", false, true},
		{"exact.txt", false, true},
		{"sub/exact.txt", false, true},
		{"docs/a/b/c.tmp", false, true},
		{"docs/c.tmp", false, true},
		{"foo/bar.gen", false, true},
		{"other/foo/bar.gen", false, false},
		{".env", false, true},
		{".env.example", false, false},
		{"src/main.go", false, false},
		{"build_out", true, true},
		{"build_out", false, false},
	}
	for _, tc := range cases {
		gotWalk := m.IsIgnoredWalk(tc.path, tc.isDir)
		gotFull := m.IsIgnored(tc.path, tc.isDir)
		if gotWalk != tc.ignored || gotFull != tc.ignored {
			t.Errorf("path=%q isDir=%v: IsIgnoredWalk=%v IsIgnored=%v want=%v", tc.path, tc.isDir, gotWalk, gotFull, tc.ignored)
		}
	}

	// Verify negation fallback in IsIgnoredWalk matches IsIgnored
	if err := os.WriteFile(filepath.Join(root, ".spiegelignore"), []byte("*.log\n!important.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.ReloadIfNeeded()
	if m.IsIgnoredWalk("important.log", false) || m.IsIgnored("important.log", false) {
		t.Fatal("expected negated important.log to be synced")
	}
	if !m.IsIgnoredWalk("debug.log", false) || !m.IsIgnored("debug.log", false) {
		t.Fatal("expected debug.log to be ignored")
	}
}

func BenchmarkMatcherWalk(b *testing.B) {
	root := b.TempDir()
	_ = os.WriteFile(filepath.Join(root, ".spiegelignore"), []byte("*.log\nsecret_*\ndocs/**/*.tmp\nbuild_out/\n"), 0o644)
	m := ignore.New(ignore.Options{RootDir: root})
	paths := []string{"src/app/main.go", "internal/server/handlers_read.go", "README.md", "debug.log", "docs/a/b/c.tmp", ".env", "pkg/util/helper.go"}
	b.ResetTimer()
	for b.Loop() {
		for _, p := range paths {
			_ = m.IsIgnoredWalk(p, false)
		}
	}
}

func BenchmarkMatcherExplain(b *testing.B) {
	root := b.TempDir()
	_ = os.WriteFile(filepath.Join(root, ".spiegelignore"), []byte("*.log\nsecret_*\ndocs/**/*.tmp\n"), 0o644)
	m := ignore.New(ignore.Options{RootDir: root, WritableGlobs: []string{"src/**", "internal/**"}})
	b.ResetTimer()
	for b.Loop() {
		_ = m.Explain("internal/server/handlers_read.go", false)
	}
}
