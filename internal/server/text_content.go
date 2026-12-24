package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"loom/internal/gitx"
	"loom/internal/review"
	"loom/internal/workspace"
)

const textMaxBytes = 1 << 20

// A file has one save transaction at a time, including through different
// workspace aliases. External writers are checked again after staging bytes.
var textSaveMu sync.Mutex

type textSnapshot struct {
	Text     string `json:"text"`
	Revision string `json:"revision"`
}

func textRevision(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Both routes use the same snapshots, save lock and install transaction.
// Only the file types accepted by the route differ.
type fileEditor struct {
	server       *Server
	markdownOnly bool
}

func (e fileEditor) checkPath(p string) error {
	// A worktree's .git can itself be a regular text file.
	for part := range strings.SplitSeq(p, string(filepath.Separator)) {
		if strings.EqualFold(part, ".git") {
			return workspace.ErrForbidden
		}
	}
	if e.markdownOnly {
		ext := strings.ToLower(filepath.Ext(p))
		if ext != ".md" && ext != ".markdown" && ext != ".mdx" {
			return invalid("只支持工作区内的 Markdown 文件")
		}
	}
	return nil
}

func (e fileEditor) resolve(r *http.Request) (workspace.Resolved, error) {
	q := r.URL.Query()
	ws, err := e.server.workspaceOf(q.Get("ws"))
	if err != nil {
		return workspace.Resolved{}, err
	}
	p := q.Get("path")
	if !filepath.IsAbs(p) || len(p) > 4096 || strings.ContainsAny(p, "\x00\r\n") {
		return workspace.Resolved{}, invalid("需要工作区内的绝对文件路径")
	}
	if err := e.checkPath(p); err != nil {
		return workspace.Resolved{}, err
	}
	res, err := ws.Resolve(p)
	if err != nil {
		return workspace.Resolved{}, err
	}
	if res.Real != p {
		if err := e.checkPath(res.Real); err != nil {
			return workspace.Resolved{}, err
		}
	}
	// Bare repositories and separate Git directories need not be named .git.
	for dir := res.Real; dir != res.Root; {
		dir = filepath.Dir(dir)
		if gitx.IsGitDir(dir, dir) {
			return workspace.Resolved{}, workspace.ErrForbidden
		}
	}
	return res, nil
}

type textReader interface {
	io.ReaderAt
	Stat() (os.FileInfo, error)
}

var errTextChanging = errors.New("文件在读取期间持续变化，请重试")

func readText(f textReader) (textSnapshot, os.FileInfo, error) {
	st, err := f.Stat()
	if err != nil {
		return textSnapshot{}, nil, err
	}
	if !st.Mode().IsRegular() {
		return textSnapshot{}, nil, workspace.ErrForbidden
	}
	// An in-place edit can mix bytes from two revisions, even at the same
	// length. Retry once on the same descriptor before reporting a conflict.
	for range 2 {
		if st.Size() > textMaxBytes {
			return textSnapshot{}, nil, invalid("文本编辑上限为 1 MiB")
		}
		b := make([]byte, st.Size()+1)
		n, err := f.ReadAt(b, 0)
		if err != nil && err != io.EOF {
			return textSnapshot{}, nil, err
		}
		after, err := f.Stat()
		if err != nil {
			return textSnapshot{}, nil, err
		}
		if int64(n) != st.Size() || stampFromInfo(st) != stampFromInfo(after) {
			st = after
			continue
		}
		b = b[:n]
		if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
			return textSnapshot{}, nil, invalid("只支持不超过 1 MiB 的 UTF-8 文本")
		}
		return textSnapshot{Text: string(b), Revision: textRevision(b)}, after, nil
	}
	return textSnapshot{}, nil, errTextChanging
}

func (e fileEditor) content(w http.ResponseWriter, r *http.Request) {
	res, err := e.resolve(r)
	if err != nil {
		fail(w, err)
		return
	}
	// Only the existing Markdown editor supports in-place edits of linked
	// files. An arbitrary text file can share its inode with Git or an
	// out-of-workspace name that resolving this path cannot check.
	f, err := openDownload(res.Real, e.markdownOnly)
	if err != nil {
		failText(w, err)
		return
	}
	current, _, err := readText(f)
	f.Close() // Release the shared lock before sending the snapshot.
	if err != nil {
		failText(w, err)
		return
	}
	writeConditionalJSON(w, r, current)
}

// readTextAt never follows a swapped final symlink. The parent directory
// descriptor was opened component-by-component with O_NOFOLLOW.
func readTextAt(parent *os.File, name string) (textSnapshot, os.FileInfo, error) {
	f, err := openTextAt(parent, name, unix.O_RDONLY)
	if err != nil {
		return textSnapshot{}, nil, err
	}
	defer f.Close()
	return readText(f)
}

func openTextAt(parent *os.File, name string, flags int) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, workspace.ErrForbidden
		}
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// Identity includes the metadata a save must preserve. In particular, a hard
// link created while staging must not be severed by the single-link exchange.
func sameTextFile(a, b os.FileInfo) bool {
	x, y := a.Sys().(*syscall.Stat_t), b.Sys().(*syscall.Stat_t)
	return os.SameFile(a, b) && a.Mode() == b.Mode() && x.Uid == y.Uid && x.Gid == y.Gid && x.Nlink == y.Nlink
}

// Recovery files stay private. Only a single-link replacement receives the
// target's ownership and full mode, before that replacement can be installed.
func stageTextFile(parent *os.File, name, text string, metadata os.FileInfo) (err error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() {
		err = errors.Join(err, f.Close())
		if err != nil {
			unix.Unlinkat(int(parent.Fd()), name, 0)
		}
	}()
	if _, err = io.WriteString(f, text); err != nil {
		return err
	}
	if metadata != nil {
		st, err := f.Stat()
		if err != nil {
			return err
		}
		want, got := metadata.Sys().(*syscall.Stat_t), st.Sys().(*syscall.Stat_t)
		if want.Uid != got.Uid || want.Gid != got.Gid {
			if err := f.Chown(int(want.Uid), int(want.Gid)); err != nil {
				return fmt.Errorf("无法保留文件的所有者：%w", err)
			}
		}
		// chown and writing can clear set-id bits; chmod must be last.
		if err := f.Chmod(metadata.Mode()); err != nil {
			return err
		}
	} else if err := f.Chmod(0600); err != nil {
		return err
	}
	return f.Sync()
}

type textChanged struct {
	current  textSnapshot
	recovery string
	original string
}

func (e *textChanged) Error() string {
	message := "磁盘文件已更改，请先合并、覆盖或放弃草稿"
	if e.original != "" {
		message += "；保存草稿保留在 " + e.recovery + "；保存前的内容保留在 " + e.original
	} else if e.recovery != "" {
		message += "；回滚期间的另一份磁盘更新已保留在 " + e.recovery
	}
	return message
}

func textConflict(w http.ResponseWriter, current textSnapshot) {
	failText(w, &textChanged{current: current})
}

func failText(w http.ResponseWriter, err error) {
	var changed *textChanged
	switch {
	case errors.As(err, &changed):
		writeJSON(w, http.StatusConflict, map[string]any{"error": changed.Error(), "code": "file_changed", "current": changed.current, "recovery": changed.recovery})
	case errors.Is(err, errTextChanging), errors.Is(err, unix.EWOULDBLOCK):
		writeError(w, http.StatusConflict, err)
	case err == unix.ENOENT:
		// openat and exchange can lose the path after resolve. Keep wrapped
		// rollback errors intact: they may name a recovery file.
		fail(w, os.ErrNotExist)
	default:
		fail(w, err)
	}
}

// Exchange first, then inspect the actual file displaced by that atomic
// operation. A second pre-rename read alone cannot protect an external write
// between the comparison and rename. On a mismatch, exchange back. If the
// public path changed during rollback too, keep those additional bytes in
// temp and return its recovery path instead of silently deleting them.
func installText(parent *os.File, name, temp, expected, candidate string, metadata os.FileInfo) (keepTemp bool, err error) {
	if err := exchangeTextFiles(parent, name, temp); err != nil {
		return false, err
	}
	previous, st, readErr := readTextAt(parent, temp)
	if readErr == nil && previous.Revision == expected && sameTextFile(metadata, st) && st.Sys().(*syscall.Stat_t).Nlink == 1 {
		return false, nil
	}
	recovery := filepath.Join(parent.Name(), temp)
	if err := exchangeTextFiles(parent, name, temp); err != nil {
		return true, fmt.Errorf("保存冲突，回滚失败：%w；被替换的磁盘文件保留在 %s", err, recovery)
	}
	staged, _, stageErr := readTextAt(parent, temp)
	keepTemp = stageErr != nil || staged.Revision != candidate
	if !keepTemp {
		recovery = ""
	}
	current, _, currentErr := readTextAt(parent, name)
	if currentErr != nil {
		if keepTemp {
			return true, fmt.Errorf("磁盘内容已恢复但无法读取：%w；另一份更新保留在 %s", currentErr, recovery)
		}
		return false, currentErr
	}
	return keepTemp, &textChanged{current: current, recovery: recovery}
}

// A linked inode cannot be replaced by rename: every other name would keep
// the old bytes. These are the actual durable file operations, also allowing
// the failure paths to be tested with a real file and injected I/O errors.
type textLinkedFile interface {
	textReader
	io.WriterAt
	Fd() uintptr
	Truncate(int64) error
	Chmod(os.FileMode) error
	Sync() error
}

func installLinkedText(parent *os.File, name, temp string, f textLinkedFile, expected textSnapshot, metadata os.FileInfo, text string) (keepTemp bool, err error) {
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return false, fmt.Errorf("无法锁定文件，请稍后保存：%w", err)
	}
	defer unix.Flock(int(f.Fd()), unix.LOCK_UN)
	check := func(revision string) (textSnapshot, error) {
		current, st, err := readText(f)
		if err != nil {
			return current, err
		}
		public, publicSt, err := readTextAt(parent, name)
		if err != nil {
			return current, err
		}
		if current.Revision != revision || public.Revision != revision || !sameTextFile(metadata, st) || !sameTextFile(metadata, publicSt) {
			return public, &textChanged{current: public}
		}
		return current, nil
	}
	if _, err := check(expected.Revision); err != nil {
		return false, err
	}
	original := temp + "-original"
	if err := stageTextFile(parent, original, expected.Text, nil); err != nil {
		return false, err
	}
	keepOriginal := false
	defer func() {
		if !keepOriginal {
			unix.Unlinkat(int(parent.Fd()), original, 0)
		}
	}()
	// Both the draft (temp) and original must survive a process/device failure
	// before modifying any alias. No automatic rollback can safely overwrite a
	// file that an uncooperative external writer may now be changing.
	if err := parent.Sync(); err != nil {
		return false, err
	}
	if _, err := check(expected.Revision); err != nil {
		return false, err
	}
	recover := func(cause error) (bool, error) {
		keepOriginal = true
		draftPath, originalPath := filepath.Join(parent.Name(), temp), filepath.Join(parent.Name(), original)
		var changed *textChanged
		if errors.As(cause, &changed) {
			changed.recovery, changed.original = draftPath, originalPath
			return true, changed
		}
		return true, fmt.Errorf("保存未完成；保存草稿保留在 %s；保存前的内容保留在 %s：%w", draftPath, originalPath, cause)
	}
	if _, err := f.WriteAt([]byte(text), 0); err != nil {
		return recover(err)
	}
	if err := f.Truncate(int64(len(text))); err != nil {
		return recover(err)
	}
	st, err := f.Stat()
	if err != nil {
		return recover(err)
	}
	// A write can clear set-id bits. Preserve those bits without undoing a
	// concurrent change of owner or ordinary permissions.
	before, after := metadata.Sys().(*syscall.Stat_t), st.Sys().(*syscall.Stat_t)
	if st.Mode().Perm() != metadata.Mode().Perm() || before.Uid != after.Uid || before.Gid != after.Gid {
		current, _, readErr := readTextAt(parent, name)
		if readErr != nil {
			return recover(readErr)
		}
		return recover(&textChanged{current: current})
	}
	if st.Mode() != metadata.Mode() {
		if err := f.Chmod(metadata.Mode()); err != nil {
			return recover(err)
		}
	}
	if err := f.Sync(); err != nil {
		return recover(err)
	}
	if _, err := check(textRevision([]byte(text))); err != nil {
		return recover(err)
	}
	return false, nil
}

// Saves and navigation accept the same draft. Each byte may occupy six
// bytes in JSON. Check UTF-8 before encoding/json can replace invalid bytes.
func readTextDraft(r *http.Request) (string, error) {
	b, err := readLimited(r, 6*textMaxBytes+1024)
	if err != nil {
		return "", err
	}
	var body map[string]json.RawMessage
	if !utf8.Valid(b) || json.Unmarshal(b, &body) != nil || len(body) != 1 {
		return "", invalid("需要 text 字符串")
	}
	raw := body["text"]
	var text string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &text) != nil {
		return "", invalid("需要 text 字符串")
	}
	if len(text) > textMaxBytes || strings.IndexByte(text, 0) >= 0 ||
		strings.ContainsRune(text, utf8.RuneError) && !validTextSurrogates(raw) {
		return "", invalid("text 必须是不超过 1 MiB 的 UTF-8 文本")
	}
	return text, nil
}

// encoding/json substitutes U+FFFD for unpaired surrogates. Distinguish
// those escapes from an intentional U+FFFD in a syntactically valid string.
func validTextSurrogates(raw []byte) bool {
	unit := func(digits []byte) rune {
		n, _ := strconv.ParseUint(string(digits[:4]), 16, 16)
		return rune(n)
	}
	for {
		_, tail, ok := bytes.Cut(raw, []byte(`\`))
		if !ok {
			return true
		}
		raw = tail[1:] // Consume the escape, including an escaped backslash.
		if tail[0] != 'u' {
			continue
		}
		r := unit(raw)
		raw = raw[4:]
		if !utf16.IsSurrogate(r) {
			continue
		}
		next, ok := bytes.CutPrefix(raw, []byte(`\u`))
		if !ok || utf16.DecodeRune(r, unit(next)) == utf8.RuneError {
			return false
		}
		raw = next[4:]
	}
}

func (e fileEditor) save(w http.ResponseWriter, r *http.Request) {
	res, err := e.resolve(r)
	if err != nil {
		fail(w, err)
		return
	}
	text, err := readTextDraft(r)
	if err != nil {
		fail(w, err)
		return
	}
	expected := r.Header.Get("If-Match")
	if expected == "" || expected == "*" {
		writeError(w, http.StatusPreconditionRequired, errors.New("需要 If-Match 携带读取文件时的 revision；覆盖也需指定已查看的磁盘版本"))
		return
	}
	textSaveMu.Lock()
	defer textSaveMu.Unlock()
	parent, err := openCanonicalPath(filepath.Dir(res.Real))
	if err != nil {
		fail(w, err)
		return
	}
	defer parent.Close()
	name := filepath.Base(res.Real)
	current, st, err := readTextAt(parent, name)
	if err != nil {
		failText(w, err)
		return
	}
	linked := st.Sys().(*syscall.Stat_t).Nlink > 1
	if linked && !e.markdownOnly {
		fail(w, workspace.ErrForbidden)
		return
	}
	if current.Revision != expected {
		textConflict(w, current)
		return
	}
	if current.Text == text {
		writeJSON(w, http.StatusOK, current)
		return
	}
	if st.Mode().Perm()&0222 == 0 {
		writeError(w, http.StatusForbidden, errors.New("文件为只读，无法保存"))
		return
	}
	// Opening without truncate checks actual write permission (including ACLs),
	// and pins the inode for the linked-file path. Directory writability alone
	// must not allow replacing a file the daemon cannot write.
	f, err := openTextAt(parent, name, unix.O_RDWR)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			writeError(w, http.StatusForbidden, fmt.Errorf("文件不可写，无法保存：%w", err))
		} else {
			failText(w, err)
		}
		return
	}
	defer f.Close()
	opened, openedSt, err := readText(f)
	if err != nil {
		failText(w, err)
		return
	}
	if opened.Revision != expected || !sameTextFile(st, openedSt) {
		textConflict(w, opened)
		return
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		fail(w, err)
		return
	}
	temp := ".argo-markdown-" + hex.EncodeToString(random[:])
	keepTemp := false
	var stageMetadata os.FileInfo
	if !linked {
		stageMetadata = st
	}
	if err := stageTextFile(parent, temp, text, stageMetadata); err != nil {
		fail(w, err)
		return
	}
	defer func() {
		if !keepTemp {
			unix.Unlinkat(int(parent.Fd()), temp, 0)
		}
	}()
	latest, latestSt, err := readTextAt(parent, name)
	if err != nil {
		failText(w, err)
		return
	}
	if latest.Revision != expected || !sameTextFile(st, latestSt) {
		textConflict(w, latest)
		return
	}
	// Resolve the public path again: a symlink retargeted while staging must
	// not save into the old target under a different identity.
	resolved, err := e.resolve(r)
	if err != nil || resolved.Real != res.Real {
		if err == nil {
			err = workspace.ErrForbidden
		}
		fail(w, err)
		return
	}
	if linked {
		keepTemp, err = installLinkedText(parent, name, temp, f, current, st, text)
	} else {
		keepTemp, err = installText(parent, name, temp, expected, textRevision([]byte(text)), st)
	}
	if err != nil {
		failText(w, err)
		return
	}
	if err := parent.Sync(); err != nil {
		fail(w, err)
		return
	}
	review.EditorSaved(res.Path)
	if idx := e.server.index; idx != nil {
		idx.InvalidateFile(res.Real)
	}
	writeJSON(w, http.StatusOK, textSnapshot{Text: text, Revision: textRevision([]byte(text))})
}

//go:embed mermaid/mermaid.min.js
var mermaidJS []byte

func (s *Server) markdownMermaid(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=0, must-revalidate")
	w.Write(mermaidJS)
}
