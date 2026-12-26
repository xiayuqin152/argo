// Package artifact serves read-only agent images and deliverables (v1.25).
package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"loom/internal/imageinfo"
	"loom/internal/paths"
)

const MaxBytes = 20 << 20

const errHardlink = "拒绝读取硬链接：工作区外（临时目录）的文件不允许有多个硬链接"

var ErrForbidden = errors.New("拒绝访问：文件不在工作区或 Agent cwd 内，临时文件需在该终端最近十分钟的输出中出现")

type fileError struct {
	status  int
	message string
}

func (e *fileError) Error() string         { return e.message }
func bad(status int, message string) error { return &fileError{status, message} }

// Scope is computed from daemon state, never from client-supplied roots/cwd.
type Scope struct {
	Roots  []string
	CWD    string
	Recent func(path string) (bool, error)
}

type File struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Type string `json:"type"`
	Size int    `json:"size"`
	Data []byte `json:"-"`
	ETag string `json:"-"`
}

// Check is the one answer to "may this absolute path be read": it returns
// the path with every symlink resolved, or ErrForbidden. Workspace roots and
// an Agent's creation-time cwd allow everything below them; anything under
// /tmp, $XDG_RUNTIME_DIR or the uploads directory needs its resolved path in
// the terminal's recent output (Recent). A path that does not exist is os.ErrNotExist only where
// the nearest existing ancestor is allowed, so outside paths stay 403.
func (sc Scope) Check(path string) (string, error) {
	real, _, err := sc.Resolve(path)
	return real, err
}

// Resolve is Check plus whether the file lives under a workspace root or the
// Agent's cwd. Only there may a file have several hard links (git, pnpm and
// build caches create them); a file authorized through recent terminal output
// (temp dirs) must have exactly one, or a hard link to a secret created next
// to it would carry the grant.
func (sc Scope) Resolve(path string) (real string, owned bool, err error) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", false, bad(400, "path 必须是绝对路径")
	}
	// Match workspace.Resolve: follow links before ".." and reject a
	// missing component whose parent cannot be verified.
	lookup, err := paths.CleanParentPath(context.Background(), path)
	if err != nil {
		return "", false, ErrForbidden
	}
	real, err = filepath.EvalSymlinks(lookup)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
		// The first missing component is reported after following links,
		// including a dangling link whose target is outside the workspace.
		var missing *os.PathError
		if errors.As(err, &missing) && sc.inRoots(filepath.Dir(missing.Path)) {
			return "", false, os.ErrNotExist
		}
		return "", false, ErrForbidden
	}
	if sc.inRoots(real) {
		return real, true, nil
	}
	temporary := false
	for _, r := range tempRoots() {
		if within(real, r) {
			temporary = true
		}
	}
	if !temporary || sc.Recent == nil {
		return "", false, ErrForbidden
	}
	// Require the canonical target itself in output: a printed symlink
	// must not grant its unprinted target or arbitrary later retargets.
	allowed, err := sc.Recent(real)
	if err != nil {
		return "", false, err
	}
	if !allowed {
		return "", false, ErrForbidden
	}
	return real, false, nil
}

// tempRoots are the canonical directories whose files a terminal's recent
// output or verified transcript record may grant: /tmp, $XDG_RUNTIME_DIR,
// Argo's uploads directory, and Persona's ~/.persona/uploads directory.
func tempRoots() []string {
	temps := []string{"/tmp", os.Getenv("XDG_RUNTIME_DIR")}
	if uploads, err := paths.UploadsDir(); err == nil {
		temps = append(temps, uploads) // POST /api/upload files (BG7-01)
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		temps = append(temps, filepath.Join(home, ".persona", "uploads"))
	}
	var out []string
	for _, root := range temps {
		if !filepath.IsAbs(root) {
			continue
		}
		if r, e := filepath.EvalSymlinks(root); e == nil {
			out = append(out, r)
		}
	}
	return out
}

// IsTempRoot reports whether a canonical path is one of the temp roots
// itself: a printed "/tmp" grants no directory download of all of it.
func IsTempRoot(real string) bool {
	for _, r := range tempRoots() {
		if real == r {
			return true
		}
	}
	return false
}

func (sc Scope) inRoots(real string) bool {
	for _, root := range append(append([]string(nil), sc.Roots...), sc.CWD) {
		if root == "" {
			continue
		}
		if r, e := filepath.EvalSymlinks(root); e == nil && within(real, r) {
			return true
		}
	}
	return false
}

func within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// openReal walks the already canonical absolute path with descriptor-relative
// O_NOFOLLOW at EVERY component. No symlink replacement between realpath and
// open can redirect a parent directory. O_NONBLOCK avoids blocking on FIFOs.
func openReal(real string) (*os.File, error) {
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimPrefix(real, "/"), "/")
	for i, part := range parts {
		flags := syscall.O_RDONLY | syscall.O_CLOEXEC | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
		if i < len(parts)-1 {
			flags |= syscall.O_DIRECTORY
		}
		next, e := unix.Openat(fd, part, flags, 0)
		syscall.Close(fd)
		if e != nil {
			return nil, e
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), real), nil
}

// Read resolves permissions first, pins the inode, validates its header before
// reading its body, then serves those exact bytes (also used to compute ETag).
func Read(path string, scope Scope, imageOnly bool) (*File, error) {
	return read(path, scope, imageOnly, false)
}

func ReadReport(path string, scope Scope) (*File, error) {
	return read(path, scope, false, true)
}

func read(path string, scope Scope, imageOnly, reportOnly bool) (*File, error) {
	real, owned, err := scope.Resolve(path)
	if err != nil {
		return nil, err
	}
	before, err := os.Lstat(real)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, bad(403, "只允许读取普通文件")
	}
	f, err := openReal(real)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, bad(403, "只允许读取普通文件")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (stat.Nlink != 1 && !owned) {
		return nil, bad(403, errHardlink)
	}
	size := info.Size()
	if size > MaxBytes {
		return nil, bad(413, "文件超过 20 MiB")
	}
	data := make([]byte, size+1)
	headLen := int(min(size, int64(1<<20)))
	headN := 0
	for headN < headLen {
		m, rerr := f.Read(data[headN:headLen])
		headN += m
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return nil, rerr
		}
	}
	head := data[:headN]
	var kind string
	if !reportOnly {
		kind, err = imageinfo.Header(head)
		if err != nil {
			return nil, err
		}
	}
	if kind == "" && imageOnly {
		return nil, bad(415, "不是支持的图片类型")
	}
	totalN := headN
	for totalN < len(data) {
		m, rerr := f.Read(data[totalN:])
		totalN += m
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return nil, rerr
		}
		if m == 0 {
			break
		}
	}
	if totalN > MaxBytes {
		// File grew past MaxBytes while being read.
		return nil, bad(413, "文件超过 20 MiB")
	}
	if totalN == len(data) {
		// File grew since Stat; read any remaining bytes up to MaxBytes+1.
		extra, rerr := io.ReadAll(io.LimitReader(f, int64(MaxBytes+1-totalN)))
		if rerr != nil {
			return nil, rerr
		}
		data = append(data, extra...)
		if len(data) > MaxBytes {
			return nil, bad(413, "文件超过 20 MiB")
		}
	} else {
		data = data[:totalN]
	}
	if reportOnly {
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return nil, bad(415, "report_file must be UTF-8 text without NUL")
		}
		kind = "text/plain; charset=utf-8"
	} else {
		if err := validateSnapshot(data, kind); err != nil {
			return nil, err
		}
		if kind == "" {
			kind, err = documentType(real, data)
			if err != nil {
				return nil, err
			}
		}
	}
	// Check link count again after reading; bytes always remain bounded.
	end, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st, ok := end.Sys().(*syscall.Stat_t); !ok || (st.Nlink != 1 && !owned) {
		return nil, bad(403, errHardlink)
	}
	sum := sha256.Sum256(data)
	return &File{Path: real, Name: filepath.Base(real), Type: kind, Size: len(data), Data: data, ETag: fmt.Sprintf(`"%x"`, sum)}, nil
}

// A writer may change an open inode between the initial header check and
// the bounded read. Validate the exact response bytes too, so an in-place
// change cannot replace a small image with a pixel bomb or another MIME.
func validateSnapshot(data []byte, expected string) error {
	actual, err := imageinfo.Header(data[:min(len(data), 1<<20)])
	if err != nil {
		return err
	}
	if actual != expected {
		return bad(415, "读取时图片类型发生变化，请重试")
	}
	if actual == "image/svg+xml" {
		return imageinfo.ValidateSVG(data)
	}
	return nil
}

func documentType(path string, b []byte) (string, error) {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".md", ".markdown", ".mdx", ".html", ".htm":
		if bytes.IndexByte(b, 0) >= 0 {
			break
		}
		if ext == ".md" || ext == ".markdown" || ext == ".mdx" {
			return "text/markdown; charset=utf-8", nil
		}
		return "text/html; charset=utf-8", nil
	case ".pdf":
		if bytes.HasPrefix(b, []byte("%PDF-")) {
			return "application/pdf", nil
		}
	case ".docx", ".xlsx", ".pptx":
		if bytes.HasPrefix(b, []byte("PK\x03\x04")) {
			return "application/vnd.openxmlformats-officedocument." + map[string]string{".docx": "wordprocessingml.document", ".xlsx": "spreadsheetml.sheet", ".pptx": "presentationml.presentation"}[ext], nil
		}
	case ".doc", ".xls", ".ppt":
		if bytes.HasPrefix(b, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")) {
			return map[string]string{".doc": "application/msword", ".xls": "application/vnd.ms-excel", ".ppt": "application/vnd.ms-powerpoint"}[ext], nil
		}
	}
	return "", bad(415, "不支持这个产物类型")
}
