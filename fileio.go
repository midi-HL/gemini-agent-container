package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	maxFileBytes   = 8 * 1024 * 1024
	maxSearchBytes = 2 * 1024 * 1024
)

var (
	errSensitiveFile = errors.New("blocked: sensitive/internal file")
	errFileConflict  = errors.New("file changed since read; edit conflict")
)

// Resolve existing links, including links to not-yet-created files. Resolving
// the parent is essential for writes and for a symlinked container workspace.
func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return resolveLinks(abs, 0)
}

func resolveLinks(path string, links int) (string, error) {
	if links > 40 {
		return "", fmt.Errorf("too many symbolic links")
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path, nil
	}
	realParent, err := resolveLinks(parent, links)
	if err != nil {
		return "", err
	}
	path = filepath.Join(realParent, filepath.Base(path))
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(realParent, target)
		}
		return resolveLinks(target, links+1)
	}
	return path, nil
}

func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func validateComponent(name string) error {
	if strings.TrimSpace(name) == "" || name == "." || name == ".." ||
		filepath.IsAbs(name) || filepath.VolumeName(name) != "" || strings.ContainsAny(name, "/\\\x00:") ||
		(runtime.GOOS == "windows" && strings.TrimRight(name, " .") != name) {
		return fmt.Errorf("name must be a non-empty single path component (not . or ..)")
	}
	return nil
}

func namedPath(root, name string) (string, error) {
	if err := validateComponent(name); err != nil {
		return "", err
	}
	realRoot, err := canonicalPath(root)
	if err != nil {
		return "", err
	}
	path := filepath.Join(root, name)
	real, err := canonicalPath(path)
	if err != nil {
		return "", err
	}
	if !pathWithin(realRoot, real) || samePath(realRoot, real) {
		return "", fmt.Errorf("named path escapes its parent directory")
	}
	return path, nil // retain the original name for the sensitive-path policy
}

func (s *Server) checkedFilePath(path string) (string, error) {
	real, err := canonicalPath(path)
	if err != nil {
		return "", err
	}
	if s.sensitiveBlocked(path) || s.sensitiveBlocked(real) {
		return "", errSensitiveFile
	}
	return real, nil
}

type fileSnapshot struct {
	path string
	info os.FileInfo // nil means the file did not exist
	hash [sha256.Size]byte
}

func sameVersion(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() &&
		a.ModTime().Equal(b.ModTime()) && a.Mode() == b.Mode()
}

// Callers pass a canonical path. Both a pre-open check and an fd check are
// required: the former avoids special-file opens, the latter detects swaps.
// On Unix the open itself is nonblocking and refuses a final symlink as well.
func readRegularFile(path string, limit int64) ([]byte, *fileSnapshot, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("not a regular file: %s", path)
	}
	if fi.Size() > limit {
		return nil, nil, fmt.Errorf("file too large (%d bytes; maximum %d)", fi.Size(), limit)
	}
	f, err := openRegularFile(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !opened.Mode().IsRegular() || !sameVersion(fi, opened) {
		return nil, nil, errFileConflict
	}
	if opened.Size() > limit {
		return nil, nil, fmt.Errorf("file too large (maximum %d bytes)", limit)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(b)) > limit {
		return nil, nil, fmt.Errorf("file too large (maximum %d bytes)", limit)
	}
	after, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !sameVersion(opened, after) {
		return nil, nil, errFileConflict
	}
	return b, &fileSnapshot{path: path, info: after, hash: sha256.Sum256(b)}, nil
}

func (s *Server) readSafeFile(path string, limit int64) ([]byte, *fileSnapshot, error) {
	real, err := s.checkedFilePath(path)
	if err != nil {
		return nil, nil, err
	}
	b, snapshot, err := readRegularFile(real, limit)
	if err != nil {
		return nil, nil, err
	}
	// Verify that the name still denotes the fd we read before exposing bytes.
	current, err := s.checkedFilePath(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := os.Lstat(current)
	if err != nil {
		return nil, nil, err
	}
	if !samePath(real, current) || !sameVersion(snapshot.info, fi) {
		return nil, nil, errFileConflict
	}
	return b, snapshot, nil
}

// The temp file lives beside its destination, so rename is atomic and never
// exposes a truncated destination. A failed write/close/check leaves it intact.
func atomicWriteFile(path string, data []byte, mode os.FileMode, beforeRename func() error) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".agent-write-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(mode.Perm()); err != nil {
		_ = f.Close()
		return err
	}
	n, writeErr := f.Write(data)
	if writeErr == nil && n != len(data) {
		writeErr = io.ErrShortWrite
	}
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if beforeRename != nil {
		if err := beforeRename(); err != nil {
			return err
		}
	}
	return os.Rename(f.Name(), path)
}

func (s *Server) writeSafeFile(path string, data []byte, expected *fileSnapshot) error {
	real, err := s.checkedFilePath(path)
	if err != nil {
		return err
	}
	if expected != nil && !samePath(real, expected.path) {
		return errFileConflict
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Lstat(real); err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("not a regular file: %s", real)
		}
		mode = fi.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		return err
	}
	return atomicWriteFile(real, data, mode, func() error {
		current, err := s.checkedFilePath(path)
		if err != nil {
			return err
		}
		if !samePath(real, current) {
			return errFileConflict
		}
		fi, err := os.Lstat(real)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil && !fi.Mode().IsRegular() {
			return fmt.Errorf("not a regular file: %s", real)
		}
		if expected == nil {
			return nil
		}
		if expected.info == nil {
			if err == nil {
				return errFileConflict
			}
			return nil
		}
		if err != nil || !sameVersion(expected.info, fi) {
			return errFileConflict
		}
		// Hash catches in-place, same-size edits even when mtime is restored.
		_, now, err := s.readSafeFile(path, maxFileBytes)
		if err != nil {
			return err
		}
		if !sameVersion(expected.info, now.info) || expected.hash != now.hash {
			return errFileConflict
		}
		return nil
	})
}
