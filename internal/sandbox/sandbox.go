// Package sandbox provides canonical path validation (RFC 3986, UTF-8 NFC),
// segment-by-segment O_NOFOLLOW traversal, case-insensitive collision detection,
// same-filesystem atomic staging, and cross-filesystem trash support.
package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spiegel-sync/spiegel/internal/pool"
	"golang.org/x/text/unicode/norm"
)

const MaxPathDepth = 32

var (
	ErrInvalidPath       = errors.New("invalid path")
	ErrForbiddenFileType = errors.New("forbidden file type")
	ErrPathConflict      = errors.New("path conflict")
	ErrNotFound          = errors.New("not found")
)

// DecodeAndValidateURLPath percent-decodes raw once per RFC 3986 and validates it as a relative POSIX path.
func DecodeAndValidateURLPath(raw string) (string, error) {
	if strings.Contains(raw, "%00") || strings.Contains(strings.ToLower(raw), "%5c") {
		return "", fmt.Errorf("%w: forbidden encoded byte", ErrInvalidPath)
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidPath, err)
	}
	return ValidateRelPath(decoded, false)
}

// ValidateRelPath validates and NFC-normalizes a relative POSIX path.
// If allowEmpty is true, empty string or "." returns "".
func ValidateRelPath(p string, allowTrailingSlash bool) (string, error) {
	if !utf8.ValidString(p) {
		return "", fmt.Errorf("%w: invalid UTF-8", ErrInvalidPath)
	}
	if allowTrailingSlash && strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	if p == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidPath)
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return "", fmt.Errorf("%w: leading or trailing slash", ErrInvalidPath)
	}
	for i := range len(p) {
		c := p[i]
		if c == 0 || c == '\\' || c < 0x20 || c == 0x7f {
			return "", fmt.Errorf("%w: forbidden character 0x%02x", ErrInvalidPath, c)
		}
	}
	normalized := norm.NFC.String(p)
	parts := strings.Split(normalized, "/")
	if len(parts) > MaxPathDepth {
		return "", fmt.Errorf("%w: path depth %d exceeds %d", ErrInvalidPath, len(parts), MaxPathDepth)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: illegal segment %q", ErrInvalidPath, seg)
		}
	}
	return normalized, nil
}

// ValidatePrefix validates an optional ?prefix= query parameter (empty allowed).
func ValidatePrefix(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	return ValidateRelPath(p, true)
}

// ValidateTaskID validates an X-Spiegel-Task-Id slug: ^[a-zA-Z0-9._-]{1,64}$
func ValidateTaskID(s string) bool {
	if len(s) == 0 || len(s) > 64 || s == "." || s == ".." {
		return false
	}
	for i := range len(s) {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// CheckCaseCollision inspects parentDir for any existing entry whose case-folded name
// equals leafName with different exact casing (e.g., "App.go" vs "app.go").
func CheckCaseCollision(rootDir, relPath string) error {
	parts := strings.Split(relPath, "/")
	curDir := rootDir
	for i, seg := range parts {
		entries, err := os.ReadDir(curDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		var exactMatch bool
		for _, e := range entries {
			name := norm.NFC.String(e.Name())
			if name == seg {
				exactMatch = true
				break
			}
			if strings.EqualFold(name, seg) {
				return fmt.Errorf("%w: case-insensitive collision between %q and existing %q", ErrPathConflict, seg, name)
			}
		}
		if !exactMatch {
			// Remaining segments do not exist yet, so no collision possible below.
			return nil
		}
		if i < len(parts)-1 {
			curDir = filepath.Join(curDir, seg)
		}
	}
	return nil
}

// PruneEmptyParents removes empty parent directories upward, stopping strictly below rootDir.
func PruneEmptyParents(rootDir, relPath string) {
	dir := filepath.Dir(filepath.FromSlash(relPath))
	for dir != "." && dir != "" && dir != string(filepath.Separator) {
		abs := filepath.Join(rootDir, dir)
		if abs == rootDir || !strings.HasPrefix(abs, rootDir+string(filepath.Separator)) {
			break
		}
		if err := os.Remove(abs); err != nil {
			break // non-empty or error
		}
		dir = filepath.Dir(dir)
	}
}

// MoveToTrash moves srcAbs into trashDir/<UTC-YYYYMMDDTHHMMSSZ>/<relPath>,
// handling EXDEV cross-filesystem moves safely via copy + fsync + atomic rename + unlink.
// Returns the absolute trash path.
func MoveToTrash(srcAbs, trashDir, relPath string) (string, error) {
	ts := time.Now().UTC().Format("20060102T150405Z")
	dst := filepath.Join(trashDir, ts, filepath.FromSlash(relPath))
	if _, err := os.Lstat(dst); err == nil {
		// Same-second collision: append random suffix.
		var b [2]byte
		_, _ = rand.Read(b[:])
		dst = filepath.Join(trashDir, ts+"-"+hex.EncodeToString(b[:]), filepath.FromSlash(relPath))
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	if err := os.Rename(srcAbs, dst); err == nil {
		return dst, nil
	}
	// Cross-filesystem fallback: copy to temp file in dst dir, fsync, atomic rename, unlink src.
	if err := CopyToTrash(srcAbs, dst); err != nil {
		return "", err
	}
	if err := os.Remove(srcAbs); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return dst, nil
}

// CopyToTrash copies srcAbs into dst (used for backup before overwrite or EXDEV fallback).
func CopyToTrash(srcAbs, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(srcAbs)
	if err != nil {
		return err
	}
	defer in.Close()

	st, err := in.Stat()
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".trash-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := pool.Copy(tmp, in); err != nil {
		return err
	}
	if err := tmp.Chmod(NormalizeMode(st.Mode())); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	success = true
	return nil
}

// BackupToTrash copies srcAbs into trashDir/<UTC-YYYYMMDDTHHMMSSZ>/<relPath> without removing srcAbs.
func BackupToTrash(srcAbs, trashDir, relPath string) (string, error) {
	ts := time.Now().UTC().Format("20060102T150405Z")
	dst := filepath.Join(trashDir, ts, filepath.FromSlash(relPath))
	if _, err := os.Lstat(dst); err == nil {
		var b [2]byte
		_, _ = rand.Read(b[:])
		dst = filepath.Join(trashDir, ts+"-"+hex.EncodeToString(b[:]), filepath.FromSlash(relPath))
	}
	if err := CopyToTrash(srcAbs, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// NormalizeMode strips everything except owner exec bit -> 0755 or 0644.
func NormalizeMode(m os.FileMode) os.FileMode {
	if m&0o100 != 0 {
		return 0o755
	}
	return 0o644
}

// ParseModeHeader parses X-Spiegel-Mode ("0755" or "0644", stripping non-owner-exec bits).
func ParseModeHeader(h string) os.FileMode {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0o644
	}
	var val uint32
	if _, err := fmt.Sscanf(h, "%o", &val); err != nil {
		return 0o644
	}
	return NormalizeMode(os.FileMode(val))
}

// FormatMode formats a file mode as "0755" or "0644".
func FormatMode(m os.FileMode) string {
	if m&0o100 != 0 {
		return "0755"
	}
	return "0644"
}

// StagingDir returns the optimal same-filesystem staging directory for atomic renames.
// Uses ~/.spiegel/tmp/<session-id>/ if on the same FS as rootDir, else <rootDir>/.spiegel-tmp/.
func StagingDir(homeDir, rootDir, sessionID string) (string, error) {
	homeTmp := filepath.Join(homeDir, "tmp", sessionID)
	if err := os.MkdirAll(homeTmp, 0o700); err == nil {
		if SameFilesystem(homeTmp, rootDir) {
			return homeTmp, nil
		}
		_ = os.RemoveAll(homeTmp)
	}
	rootTmp := filepath.Join(rootDir, ".spiegel-tmp")
	if err := os.MkdirAll(rootTmp, 0o700); err != nil {
		return "", err
	}
	return rootTmp, nil
}

// CopyFileAtomic writes src reader to dst via staging temp file, fsync, and atomic rename.
func CopyFileAtomic(stagingDir, dstAbs string, r io.Reader, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dstAbs), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stagingDir, ".put-*.spiegel.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := pool.Copy(tmp, r); err != nil {
		return err
	}
	if err := tmp.Chmod(NormalizeMode(mode)); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dstAbs); err != nil {
		return err
	}
	ok = true
	return nil
}
