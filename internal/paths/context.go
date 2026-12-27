package paths

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// CleanParentPath resolves an absolute path through the last ".." before
// Join or Dir can erase a symlink. The suffix may be missing and retains
// ordinary aliases, including a replaceable installation link.
func CleanParentPath(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil || path == "" {
		return "", err
	}
	i := strings.LastIndex(path, "/../")
	if strings.HasSuffix(path, "/..") {
		i = len(path) - 3
	}
	if i < 0 {
		return filepath.Clean(path), nil
	}
	parent, err := EvalSymlinksContext(ctx, path[:i+3])
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, path[i+3:]), nil
}

// ValidatePath checks NULs and component byte limits. A spelling may exceed
// PathMax when symlinks shorten it, so total length is checked only on the
// resolved prefix passed to the OS by EvalSymlinksContext.
func ValidatePath(path string) error {
	var err error
	if strings.ContainsRune(path, 0) {
		err = syscall.EINVAL
	} else {
		for part := range strings.SplitSeq(path, string(filepath.Separator)) {
			if len(part) > unix.NAME_MAX {
				err = syscall.ENAMETOOLONG
				break
			}
		}
	}
	if err != nil {
		return &os.PathError{Op: "resolve", Path: path, Err: err}
	}
	return nil
}

func validatePathPrefix(path string) error {
	if len(path) >= unix.PathMax {
		return &os.PathError{Op: "resolve", Path: path, Err: syscall.ENAMETOOLONG}
	}
	return ValidatePath(path)
}

// CanonicalContext is Canonical for a cancellable metadata query. Missing
// suffixes still resolve through their nearest existing ancestor. Invalid OS
// paths are errors instead of evidence for a recorded native identity.
func CanonicalContext(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil || path == "" {
		return "", err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	root, rest := filepath.Clean(absolute), ""
	for dir := root; ; {
		real, err := EvalSymlinksContext(ctx, dir)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if canceled := ctx.Err(); canceled != nil {
			return "", canceled
		}
		if errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.EINVAL) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return root, nil
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}
