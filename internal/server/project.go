package server

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spiegel-sync/spiegel/internal/config"
	"github.com/spiegel-sync/spiegel/internal/events"
	"github.com/spiegel-sync/spiegel/internal/hashcache"
	"github.com/spiegel-sync/spiegel/internal/ignore"
	"github.com/spiegel-sync/spiegel/internal/lock"
	"github.com/spiegel-sync/spiegel/internal/sandbox"
	"github.com/spiegel-sync/spiegel/internal/stage"
)

// Project encapsulates all isolated state for one exposed <ROOT_DIR>.
type Project struct {
	Name            string
	Alias           string // non-empty in multi-project hub mode
	RootDir         string
	Mode            config.Mode
	TrashDir        string
	StagingDir      string
	HardDelete      bool
	GitCheckpoint   bool
	IsGit           bool
	MaxFileSize     int64
	MaxArchiveSize  int64
	MaxArchiveFiles int
	MaxDeleteRatio  float64
	Hooks           config.Hooks

	Ignore *ignore.Matcher
	Cache  *hashcache.Cache
	Locks  *lock.Manager
	Stage  *stage.Store
	Events *events.Hub
}

// NewProject initializes an isolated Project instance from resolved config.
func NewProject(cfg *config.Config, sessionID, alias string) (*Project, error) {
	if cfg.RequireCleanGit && cfg.Mode == config.ModeDirect && isGitRepo(cfg.Root) {
		dirty, err := isGitDirty(cfg.Root)
		if err != nil {
			return nil, fmt.Errorf("check git status: %w", err)
		}
		if dirty {
			return nil, fmt.Errorf("refusing to start in direct mode with uncommitted git changes in %s (--require-clean-git)", cfg.Root)
		}
	}

	stagingDir, err := sandbox.StagingDir(cfg.Home, cfg.Root, sessionID+"-"+config.ProjectSlug(cfg.Root))
	if err != nil {
		return nil, fmt.Errorf("init staging dir: %w", err)
	}
	// Clean any stale staging temp files on startup.
	cleanStaleStaging(stagingDir)

	if cfg.TrashRetention > 0 && cfg.TrashDir != "" {
		_, _ = PruneTrash(cfg.TrashDir, cfg.TrashRetention, false)
	}

	matcher := ignore.New(ignore.Options{
		RootDir:            cfg.Root,
		TrashDir:           cfg.TrashDir,
		CLIIgnores:         cfg.Ignore,
		WritableGlobs:      cfg.Writable,
		RespectGitignore:   cfg.RespectGitignore,
		NoDefaultIgnores:   cfg.NoDefaultIgnores,
		UnsafeAllowSecrets: cfg.UnsafeAllowSecrets,
	})

	return &Project{
		Name:            cfg.ProjectName,
		Alias:           alias,
		RootDir:         cfg.Root,
		Mode:            cfg.Mode,
		TrashDir:        cfg.TrashDir,
		StagingDir:      stagingDir,
		HardDelete:      cfg.HardDelete,
		GitCheckpoint:   cfg.GitCheckpoint,
		IsGit:           isGitRepo(cfg.Root),
		MaxFileSize:     cfg.MaxFileSize,
		MaxArchiveSize:  cfg.MaxArchiveSize,
		MaxArchiveFiles: cfg.MaxArchiveFiles,
		MaxDeleteRatio:  cfg.MaxDeleteRatio,
		Hooks:           cfg.Hooks,
		Ignore:          matcher,
		Cache:           hashcache.New(),
		Locks:           lock.New(lock.DefaultTimeout),
		Stage:           stage.NewStore(cfg.Home, cfg.Root, cfg.ProjectName, cfg.TrashDir),
		Events:          events.NewHub(events.DefaultDebounce),
	}, nil
}

// Cleanup removes ephemeral staging temp files.
func (p *Project) Cleanup() {
	cleanStaleStaging(p.StagingDir)
}

func cleanStaleStaging(dir string) {
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

func isGitRepo(rootDir string) bool {
	_, err := os.Stat(filepath.Join(rootDir, ".git"))
	return err == nil
}

func isGitDirty(rootDir string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", rootDir, "status", "--porcelain")
	out, err := cmd.Output()
	if err != nil {
		return false, err
	}
	return len(bytes.TrimSpace(out)) > 0, nil
}

// CreateGitCheckpoint runs non-destructive `git stash create` and returns the ref hash (or "").
func (p *Project) CreateGitCheckpoint(ctx context.Context) string {
	if !p.GitCheckpoint || !p.IsGit {
		return ""
	}
	gctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(gctx, "git", "-C", p.RootDir, "stash", "create", "spiegel-checkpoint")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// RunHook executes a configured local shell hook asynchronously with bounded timeout.
func (p *Project) RunHook(event, txID string, paths []string) {
	var cmdStr string
	switch event {
	case "post_patch":
		cmdStr = p.Hooks.PostPatch
	case "post_push":
		cmdStr = p.Hooks.PostPush
	case "on_conflict":
		cmdStr = p.Hooks.OnConflict
	}
	if strings.TrimSpace(cmdStr) == "" {
		return
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, shell, "-c", cmdStr)
		cmd.Dir = p.RootDir
		cmd.Env = append(os.Environ(),
			"SPIEGEL_EVENT="+event,
			"SPIEGEL_ROOT="+p.RootDir,
			"SPIEGEL_PATHS="+strings.Join(paths, ","),
			"SPIEGEL_TX_ID="+txID,
		)
		_ = cmd.Run()
	}()
}

// PruneTrash deletes timestamped trash snapshot directories older than retention.
func PruneTrash(trashDir string, retention time.Duration, dryRun bool) (int, error) {
	entries, err := os.ReadDir(trashDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	cutoff := time.Now().Add(-retention)
	removed := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err == nil && info.ModTime().Before(cutoff) {
			removed++
			if !dryRun {
				_ = os.RemoveAll(filepath.Join(trashDir, e.Name()))
			}
		}
	}
	return removed, nil
}
