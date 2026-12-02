//go:build unix

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// OpenRegularFile traverses rootDir segment-by-segment using openat(..., O_NOFOLLOW|O_DIRECTORY)
// and opens the leaf file with O_NOFOLLOW, guaranteeing zero symlink traversal and rejecting
// directories, FIFOs, sockets, and device nodes.
func OpenRegularFile(rootDir, relPath string) (*os.File, os.FileInfo, error) {
	parts := strings.Split(relPath, "/")
	dirFD, err := unix.Open(rootDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}

	for i := range len(parts) - 1 {
		nextFD, oerr := unix.Openat(dirFD, parts[i], unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if oerr != nil {
			mapped := mapDirOpenErr(dirFD, parts[i], oerr)
			_ = unix.Close(dirFD)
			return nil, nil, mapped
		}
		_ = unix.Close(dirFD)
		dirFD = nextFD
	}

	leaf := parts[len(parts)-1]
	fileFD, err := unix.Openat(dirFD, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	_ = unix.Close(dirFD)
	if err != nil {
		return nil, nil, mapOpenatErr(err, false)
	}

	f := os.NewFile(uintptr(fileFD), filepath.Join(rootDir, filepath.FromSlash(relPath)))
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if st.IsDir() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: target is a directory", ErrPathConflict)
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: non-regular file", ErrForbiddenFileType)
	}
	return f, st, nil
}

// InspectTarget checks an existing target path (and all its parent segments) using O_NOFOLLOW.
// Returns (nil, nil) if the leaf does not exist yet (while all existing parents are real dirs).
func InspectTarget(rootDir, relPath string) (os.FileInfo, error) {
	parts := strings.Split(relPath, "/")
	dirFD, err := unix.Open(rootDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	for i := range len(parts) - 1 {
		nextFD, oerr := unix.Openat(dirFD, parts[i], unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if oerr != nil {
			if errors.Is(oerr, syscall.ENOENT) {
				_ = unix.Close(dirFD)
				return nil, nil // parent does not exist yet
			}
			mapped := mapDirOpenErr(dirFD, parts[i], oerr)
			_ = unix.Close(dirFD)
			return nil, mapped
		}
		_ = unix.Close(dirFD)
		dirFD = nextFD
	}

	leaf := parts[len(parts)-1]
	var st unix.Stat_t
	err = unix.Fstatat(dirFD, leaf, &st, unix.AT_SYMLINK_NOFOLLOW)
	_ = unix.Close(dirFD)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil, nil
		}
		return nil, err
	}

	mode := st.Mode & unix.S_IFMT
	switch mode {
	case unix.S_IFREG:
		return os.Lstat(filepath.Join(rootDir, filepath.FromSlash(relPath)))
	case unix.S_IFDIR:
		return nil, fmt.Errorf("%w: target is an existing directory", ErrPathConflict)
	case unix.S_IFLNK:
		return nil, fmt.Errorf("%w: target is a symlink", ErrForbiddenFileType)
	default:
		return nil, fmt.Errorf("%w: forbidden special file type", ErrForbiddenFileType)
	}
}

// EnsureParentDirs safely creates parent directories for relPath under rootDir,
// verifying no existing parent segment is a symlink or regular file.
func EnsureParentDirs(rootDir, relPath string) error {
	parts := strings.Split(relPath, "/")
	if len(parts) <= 1 {
		return nil
	}
	dirFD, err := unix.Open(rootDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}

	for i := range len(parts) - 1 {
		seg := parts[i]
		nextFD, oerr := unix.Openat(dirFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if oerr != nil {
			if errors.Is(oerr, syscall.ENOENT) {
				if merr := unix.Mkdirat(dirFD, seg, 0o755); merr != nil && !errors.Is(merr, syscall.EEXIST) {
					_ = unix.Close(dirFD)
					return merr
				}
				nextFD, oerr = unix.Openat(dirFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			}
			if oerr != nil {
				mapped := mapDirOpenErr(dirFD, seg, oerr)
				_ = unix.Close(dirFD)
				return mapped
			}
		}
		_ = unix.Close(dirFD)
		dirFD = nextFD
	}
	_ = unix.Close(dirFD)
	return nil
}

// SameFilesystem returns true if pathA and pathB reside on the same filesystem device (st_dev).
func SameFilesystem(pathA, pathB string) bool {
	var a, b unix.Stat_t
	if err := unix.Stat(pathA, &a); err != nil {
		return false
	}
	if err := unix.Stat(pathB, &b); err != nil {
		return false
	}
	return a.Dev == b.Dev
}

// IsNoSpace returns true if err represents ENOSPC.
func IsNoSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC)
}

// mapDirOpenErr disambiguates Linux ENOTDIR on O_DIRECTORY|O_NOFOLLOW when seg is a symlink.
func mapDirOpenErr(dirFD int, seg string, err error) error {
	if errors.Is(err, syscall.ENOTDIR) {
		var st unix.Stat_t
		if unix.Fstatat(dirFD, seg, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && (st.Mode&unix.S_IFMT) == unix.S_IFLNK {
			return fmt.Errorf("%w: parent component is a symlink", ErrForbiddenFileType)
		}
	}
	return mapOpenatErr(err, true)
}

func mapOpenatErr(err error, isParent bool) error {
	switch {
	case errors.Is(err, syscall.ENOENT):
		return ErrNotFound
	case errors.Is(err, syscall.ELOOP):
		return fmt.Errorf("%w: symlink encountered", ErrForbiddenFileType)
	case errors.Is(err, syscall.ENOTDIR):
		if isParent {
			return fmt.Errorf("%w: parent component is not a directory", ErrPathConflict)
		}
		return fmt.Errorf("%w: not a directory", ErrPathConflict)
	case errors.Is(err, syscall.EISDIR):
		return fmt.Errorf("%w: target is a directory", ErrPathConflict)
	default:
		return err
	}
}
