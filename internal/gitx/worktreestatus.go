package gitx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// WorkTreeStatus summarizes `git status --porcelain` for a work tree, listing
// ignored files too. Ignored files are not changes, but deleting a checkout
// removes them just the same; a caller that offers deletion needs to say how
// many there are.
type WorkTreeStatus struct {
	Tracked    int
	Untracked  int
	Changed    []string // status entries, at most maxChanged
	Ignored    int      // ignored files and directories
	IgnoredTop []string // top-level names, at most maxIgnoredTop, "/" kept for directories
	// SharedPaths are verified worktree-local symlinks to the configured main
	// checkout. Removing one loses only the link, never the shared directory.
	SharedPaths []string
	// Digest identifies this exact state: every status entry, and for each
	// changed or untracked file its size, mtime and mode. Another edit to an
	// already-changed file changes it too. Ignored entries count by name only
	// (an ignored directory is not walked).
	Digest string
}

// WorkTreeStatus runs git status in dir. --ignored=matching reports an ignored
// directory once instead of walking it, so node_modules does not become an
// expensive scan. Paths are relative to the work tree root and raw (-z): a
// name with wildcard or multibyte characters is the file's own name.
func ReadWorkTreeStatus(ctx context.Context, dir string, maxChanged, maxIgnoredTop int) (WorkTreeStatus, error) {
	return ReadWorkTreeStatusWithShared(ctx, dir, maxChanged, maxIgnoredTop, nil)
}

// ReadWorkTreeStatusWithShared is ReadWorkTreeStatus with verified shared
// symlinks excluded from disposable-file counts. Their link stamps remain in
// Digest, so removing or replacing one still invalidates a delete confirmation.
func ReadWorkTreeStatusWithShared(ctx context.Context, dir string, maxChanged, maxIgnoredTop int, sharedPaths []string) (WorkTreeStatus, error) {
	shared := make(map[string]bool, len(sharedPaths))
	for _, p := range sharedPaths {
		shared[strings.TrimSuffix(filepath.ToSlash(filepath.Clean(p)), "/")] = true
	}
	out, err := Run(ctx, dir, nil, "status", "--porcelain", "-z", "--untracked-files=all", "--ignored=matching")
	if err != nil {
		return WorkTreeStatus{}, err
	}
	var st WorkTreeStatus
	var lines []string
	fields := strings.Split(string(out), "\x00")
	for i := 0; i < len(fields); i++ {
		entry := fields[i]
		if len(entry) < 4 {
			continue
		}
		code, path := entry[:2], entry[3:]
		// A rename or copy carries its source as the next field.
		if code[0] == 'R' || code[0] == 'C' || code[1] == 'R' || code[1] == 'C' {
			if i+1 < len(fields) {
				i++
				entry += "\x00" + fields[i]
			}
		}
		if (code == "??" || code == "!!") && shared[strings.TrimSuffix(path, "/")] {
			rel := strings.TrimSuffix(path, "/")
			st.SharedPaths = append(st.SharedPaths, rel)
			lines = append(lines, entry+"\x00"+fileStamp(filepath.Join(dir, path)))
			continue
		}
		switch code {
		case "!!":
			st.Ignored++
			top := ignoredTop(path)
			if top != "" && len(st.IgnoredTop) < maxIgnoredTop && !containsString(st.IgnoredTop, top) {
				st.IgnoredTop = append(st.IgnoredTop, top)
			}
			lines = append(lines, entry)
			continue
		case "??":
			st.Untracked++
		default:
			st.Tracked++
		}
		if len(st.Changed) < maxChanged {
			st.Changed = append(st.Changed, path)
		}
		lines = append(lines, entry+"\x00"+fileStamp(filepath.Join(dir, path)))
	}
	sort.Strings(lines)
	sort.Strings(st.SharedPaths)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	st.Digest = hex.EncodeToString(sum[:16])
	return st, nil
}

// fileStamp is a file's size, mtime and mode, or "-" when it is gone.
func fileStamp(path string) string {
	info, err := os.Lstat(path)
	if err != nil {
		return "-"
	}
	return fmt.Sprintf("%d:%d:%o", info.Size(), info.ModTime().UnixNano(), info.Mode())
}

// ignoredTop is the first path element of one ignored entry. An ignored
// directory keeps its trailing slash so the caller can show "node_modules/".
func ignoredTop(path string) string {
	dir := strings.HasSuffix(path, "/")
	path = strings.TrimSuffix(path, "/")
	if i := strings.IndexByte(path, '/'); i >= 0 {
		path = path[:i]
	}
	if path == "" {
		return ""
	}
	if dir {
		return path + "/"
	}
	return path
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ChangedFiles lists every changed path of one work tree: tracked modifications
// (staged or not) and untracked files, relative to the work tree root. Ignored
// paths are not changes. It streams `git status` and stops at StatusLimit+1
// entries, so a checkout with a huge untracked directory costs no more than the
// limit; truncated reports that the set is incomplete. Nothing is written.
func ChangedFiles(ctx context.Context, dir string) (files []string, truncated bool, err error) {
	st, truncated, err := ReadStatusLimit(ctx, dir, StatusLimit)
	if err != nil {
		return nil, false, err
	}
	top, err := TopLevel(ctx, dir)
	if err != nil {
		return nil, false, err
	}
	files = make([]string, 0, len(st.Files))
	for _, f := range st.Files {
		rel, err := filepath.Rel(top, f.Path)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		files = append(files, filepath.ToSlash(rel))
	}
	sort.Strings(files)
	return files, truncated, nil
}
