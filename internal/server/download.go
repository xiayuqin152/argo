package server

import (
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"loom/internal/artifact"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/workspace"
)

const downloadMaxFile = 200 << 20

func init() { Capabilities = append(Capabilities, "files.transfer") }

// GET /api/download?ws=&path=&terminal= is v1.26's attachment download.
// terminal is optional for workspace files; outside the roots it identifies
// the agent cwd or the terminal whose actual output authorizes a temp file.
// Unlike /api/image this never renders content, so any regular file is safe
// to serve as an octet-stream attachment (including HTML/SVG/Office files).
func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	path := q.Get("path")
	if !filepath.IsAbs(path) || len(path) > 4096 || strings.ContainsAny(path, "\x00\r\n") {
		fail(w, workspace.ErrForbidden)
		return
	}
	real, owned, err := s.downloadPath(ws, path, q.Get("terminal"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if msg := notCheckedOutHint(path); msg != "" {
				writeError(w, http.StatusNotFound, errors.New(msg))
				return
			}
		}
		fail(w, err)
		return
	}
	f, err := openDownload(real, owned)
	if err != nil {
		failText(w, err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fail(w, err)
		return
	}
	if st.Size() > downloadMaxFile {
		writeError(w, http.StatusRequestEntityTooLarge, errors.New("文件超过 200 MiB"))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": paths.FileName(filepath.Base(path))}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Loom-File-Stamp", previewStamp(st))
	// Pin the length so a growing file cannot bypass the limit. A replacement
	// can share the same HTTP date, so don't validate cached bytes or ranges
	// with the file's modification time.
	artifact.ServeContent(w, r, st.Name(), f, st.Size())
}

func (s *Server) downloadPath(ws workspace.Workspace, path, terminal string) (string, bool, error) {
	return s.downloadPathFor(ws, path, terminal, false)
}

// notCheckedOutHint explains a missing file that is part of a partial
// (sparse) checkout: the repository tracks it, but this worktree does not
// materialise it (its index entry carries the skip-worktree bit). A normal
// missing file, a full checkout or an unreadable state answers "" and the
// caller keeps its own 404.
func notCheckedOutHint(path string) string {
	ctx := context.Background()
	start := filepath.Dir(path)
	for {
		if fi, err := os.Stat(start); err == nil && fi.IsDir() {
			break
		}
		parent := filepath.Dir(start)
		if parent == start {
			return ""
		}
		start = parent
	}
	top, err := gitx.TopLevel(ctx, start)
	if err != nil || top == "" {
		return ""
	}
	rel, err := filepath.Rel(top, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	sparse, err := gitx.SparseDirs(ctx, top)
	if err != nil || len(sparse) == 0 {
		return ""
	}
	rel = filepath.ToSlash(rel)
	out, err := gitx.Run(ctx, top, nil, "ls-files", "-t", "-z", "--", ":(literal)"+rel)
	if err != nil {
		return ""
	}
	for _, entry := range strings.Split(string(out), "\x00") {
		if strings.HasPrefix(entry, "S ") && strings.TrimPrefix(entry, "S ") == rel {
			return fmt.Sprintf("文件未检出：这个工作树是部分检出，%s 不在目录集里（部分检出：%s）", rel, strings.Join(sparse, "、"))
		}
	}
	return ""
}

// downloadPathFor with dir also accepts a temp directory printed with a
// trailing slash (「结果在 /tmp/perf/ 里」, FT131-03); a printed file below
// it never grants the directory.
func (s *Server) downloadPathFor(ws workspace.Workspace, path, terminal string, dir bool) (string, bool, error) {
	// Workspace files need no terminal; it only widens the scope.
	base, _ := artifact.NewScope(ws, nil, nil)
	real, owned, err := base.Resolve(path)
	if !errors.Is(err, artifact.ErrForbidden) || terminal == "" {
		if errors.Is(err, artifact.ErrForbidden) {
			return "", false, workspace.ErrForbidden
		}
		return real, owned, err
	}
	info, err := s.PTY.Get(terminal)
	if err != nil {
		return "", false, err
	}
	info = s.resolveExternalTerminal(info, ws.ID)
	scope, err := artifact.NewScope(ws, &info, func(p string) (bool, error) {
		ok, err := s.PTY.FileInRecentOutput(terminal, p)
		if !ok && err == nil && dir {
			return s.PTY.FileInRecentOutput(terminal, p+"/")
		}
		return ok, err
	})
	if err != nil {
		return "", false, workspace.ErrForbidden
	}
	real, owned, err = scope.Resolve(path)
	if errors.Is(err, artifact.ErrForbidden) {
		return "", false, workspace.ErrForbidden
	}
	return real, owned, err
}

// Open the canonical path one component at a time with O_NOFOLLOW. This
// closes the realpath/open race for ancestors as well as the final file.
// O_NONBLOCK avoids hanging on a FIFO before fstat can reject it.
func openDownload(real string, allowLinks bool) (*os.File, error) {
	f, err := openCanonicalPath(real)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, workspace.ErrForbidden
	}
	links := st.Sys().(*syscall.Stat_t).Nlink
	if links != 1 && !allowLinks {
		f.Close()
		return nil, fmt.Errorf("%w: 工作区外（临时目录）的文件不允许有多个硬链接", workspace.ErrForbidden)
	}
	// installLinkedText edits the inode in place. Keep its aliases on one
	// revision until Close, including across streamed download chunks.
	if links > 1 {
		if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
			f.Close()
			return nil, fmt.Errorf("无法锁定文件，请稍后读取：%w", err)
		}
	}
	return f, nil
}

func openCanonicalPath(real string) (*os.File, error) {
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	parts := strings.FieldsFunc(real, func(r rune) bool { return r == '/' })
	for i, part := range parts {
		flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
		if i < len(parts)-1 {
			flags |= syscall.O_DIRECTORY
		}
		next, err := unix.Openat(fd, part, flags, 0)
		syscall.Close(fd)
		if err != nil {
			if errors.Is(err, syscall.ENOENT) {
				return nil, os.ErrNotExist
			}
			return nil, fmt.Errorf("%w: %v", workspace.ErrForbidden, err)
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), real), nil
}
