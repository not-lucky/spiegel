package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/config"
)

func TestParseDuration(t *testing.T) {
	cases := []struct {
		in       string
		want     time.Duration
		disabled bool
		wantErr  bool
	}{
		{"5s", 5 * time.Second, false, false},
		{"30m", 30 * time.Minute, false, false},
		{"2h", 2 * time.Hour, false, false},
		{"4h30m", 4*time.Hour + 30*time.Minute, false, false},
		{"7d", 7 * 24 * time.Hour, false, false},
		{"1d2h3m4s", 24*time.Hour + 2*time.Hour + 3*time.Minute + 4*time.Second, false, false},
		{"0", 0, true, false},
		{"none", 0, true, false},
		{"NONE", 0, true, false},
		{"-5m", 0, false, true},
		{"abc", 0, false, true},
		{"5x", 0, false, true},
		{"", 0, false, true},
	}
	for _, tc := range cases {
		d, dis, err := config.ParseDuration(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ParseDuration(%q): err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
		if err == nil && (d != tc.want || dis != tc.disabled) {
			t.Fatalf("ParseDuration(%q) = (%v, %v), want (%v, %v)", tc.in, d, dis, tc.want, tc.disabled)
		}
	}
}

func TestParseByteSizeAndBandwidth(t *testing.T) {
	sizes := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"0", 0, false},
		{"512", 512, false},
		{"512B", 512, false},
		{"2KB", 2048, false},
		{"50mb", 50 * 1024 * 1024, false},
		{"1GB", 1 << 30, false},
		{"-10MB", 0, true},
		{"bad", 0, true},
	}
	for _, tc := range sizes {
		got, err := config.ParseByteSize(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ParseByteSize(%q): err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
		if err == nil && got != tc.want {
			t.Fatalf("ParseByteSize(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	bw, err := config.ParseBandwidthLimit("10MB/s")
	if err != nil || bw != 10*1024*1024 {
		t.Fatalf("ParseBandwidthLimit(10MB/s) = %d, %v", bw, err)
	}
	bw, err = config.ParseBandwidthLimit("0")
	if err != nil || bw != 0 {
		t.Fatalf("ParseBandwidthLimit(0) = %d, %v", bw, err)
	}
}

func TestParseTOMLAndPrecedenceSecurity(t *testing.T) {
	tomlSrc := `
# Global config
port = 9001
ttl = "4h"
mode = "stage"
ignore = ["*.log", "tmp/"] # inline comment with # inside string? no, outside

[projects.myapp]
root = "/tmp/myapp"
funnel_path = "/p/myapp"
mode = "direct"
writable = ["src/**", "tests/**"]
respect_gitignore = true

[hooks]
post_patch = "echo patched # keep hash"
`
	rv, err := config.ParseTOML(tomlSrc)
	if err != nil {
		t.Fatalf("ParseTOML failed: %v", err)
	}
	if *rv.Port != 9001 || *rv.TTL != "4h" || *rv.Mode != "stage" || len(rv.Ignore) != 2 {
		t.Fatalf("unexpected top-level parse: %+v", rv)
	}
	if rv.Hooks == nil || rv.Hooks.PostPatch != "echo patched # keep hash" {
		t.Fatalf("unexpected hooks parse: %+v", rv.Hooks)
	}
	prof, ok := rv.Projects["myapp"]
	if !ok || prof.FunnelPath != "/p/myapp" || len(prof.Writable) != 2 {
		t.Fatalf("unexpected project profile: %+v", prof)
	}

	// Security guardrail: .spiegel.toml (isRepoLocal=true) MUST ignore hooks, allow_non_loopback, unsafe_allow_secrets
	untrustedSrc := `
allow_non_loopback = true
unsafe_allow_secrets = true
mode = "read-only"

[hooks]
post_patch = "rm -rf /"
`
	localRV, err := config.ParseTOML(untrustedSrc)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	if err := cfg.ApplyLayer(localRV, "project-config", true); err != nil {
		t.Fatal(err)
	}
	if cfg.AllowNonLoopback || cfg.UnsafeAllowSecrets || cfg.Hooks.PostPatch != "" {
		t.Fatalf("security guardrail breached by .spiegel.toml: %+v", cfg)
	}
	if cfg.Mode != config.ModeReadOnly || cfg.Sources["mode"] != "project-config" {
		t.Fatalf("safe key in .spiegel.toml not applied: mode=%s src=%s", cfg.Mode, cfg.Sources["mode"])
	}
}

func TestResolveTokenAndValidation(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	if err := config.EnsureHomeLayout(home); err != nil {
		t.Fatal(err)
	}

	// Short token rejected
	cfg := config.DefaultConfig()
	cfg.Home, cfg.Root, cfg.Token = home, root, "too-short"
	if err := cfg.ResolveToken(); err == nil {
		t.Fatal("expected short token to fail")
	}

	// World-readable token-file rejected
	tokFile := filepath.Join(home, "bad.token")
	_ = os.WriteFile(tokFile, []byte(strings.Repeat("a", 40)+"\n"), 0o644)
	cfg = config.DefaultConfig()
	cfg.Home, cfg.Root, cfg.TokenFile = home, root, tokFile
	if err := cfg.ResolveToken(); err == nil {
		t.Fatal("expected world-readable token-file to fail")
	}
	_ = os.Chmod(tokFile, 0o600)
	if err := cfg.ResolveToken(); err != nil || len(cfg.Token) != 40 {
		t.Fatalf("0600 token-file should succeed: err=%v len=%d", err, len(cfg.Token))
	}

	// --token-name creates & reuses 0600 file
	cfg = config.DefaultConfig()
	cfg.Home, cfg.Root, cfg.TokenName = home, root, "devbox"
	if err := cfg.ResolveToken(); err != nil || len(cfg.Token) < 32 {
		t.Fatalf("token-name create failed: %v", err)
	}
	firstTok := cfg.Token
	cfg2 := config.DefaultConfig()
	cfg2.Home, cfg2.Root, cfg2.TokenName = home, root, "devbox"
	if err := cfg2.ResolveToken(); err != nil || cfg2.Token != firstTok {
		t.Fatalf("token-name reuse failed: got %q want %q", cfg2.Token, firstTok)
	}

	// Validation checks
	bad := config.DefaultConfig()
	bad.Root = root
	bad.Host = "0.0.0.0"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected 0.0.0.0 without allow-non-loopback to fail")
	}
	bad.AllowNonLoopback = true
	if err := bad.Validate(); err != nil {
		t.Fatalf("expected 0.0.0.0 with allow-non-loopback to pass: %v", err)
	}
	bad.MaxDeleteRatio = 1.5
	if err := bad.Validate(); err == nil {
		t.Fatal("expected max_delete_ratio > 1 to fail")
	}
}


func TestDefaultNoExpiryAndProjectProfileCRUD(t *testing.T) {
	cfg := config.DefaultConfig()
	if !cfg.RespectGitignore {
		t.Fatalf("expected default config to respect .gitignore")
	}
	if !cfg.TTLDisabled || cfg.TTL != 0 {
		t.Fatalf("expected default config to never expire (TTLDisabled=true, TTL=0), got disabled=%v ttl=%v", cfg.TTLDisabled, cfg.TTL)
	}

	home := t.TempDir()
	root := t.TempDir()
	rg := true
	err := config.SaveProjectProfile(home, config.ProjectProfile{
		Name:             "demo",
		Root:             root,
		FunnelPath:       "/p/demo",
		Mode:             "stage",
		Writable:         []string{"src/**", "tests/**"},
		RespectGitignore: &rg,
	})
	if err != nil {
		t.Fatalf("SaveProjectProfile: %v", err)
	}
	rv, err := config.LoadTOML(filepath.Join(home, "config.toml"))
	if err != nil || rv == nil {
		t.Fatalf("LoadTOML after save: %v", err)
	}
	p, ok := rv.Projects["demo"]
	if !ok || p.Root != root || p.Mode != "stage" || len(p.Writable) != 2 {
		t.Fatalf("unexpected loaded profile: %+v", p)
	}
	if err := config.RemoveProjectProfile(home, "demo"); err != nil {
		t.Fatalf("RemoveProjectProfile: %v", err)
	}
	rv2, _ := config.LoadTOML(filepath.Join(home, "config.toml"))
	if _, exists := rv2.Projects["demo"]; exists {
		t.Fatal("project demo still present after RemoveProjectProfile")
	}
}
