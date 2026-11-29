// Package apierr is loomd's one error response shape:
//
//	{"error": "中文摘要", "detail": "原文（可选）", "code": "稳定的机器码（可选）"}
//
// The summary is the caller's Chinese message with the raw part (git stderr,
// an exec or file-system error, a ptyd reply) replaced by a short Chinese
// description of it; the raw part itself moves to detail, never dropped. The
// page shows the summary and keeps the detail behind 「详情」.
package apierr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// Body is the JSON body of every loomd error response.
type Body struct {
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
	Code   string `json:"code,omitempty"`
	// Mount and Free describe a refused write (disk_full, disk_readonly):
	// the mount point and the bytes still available there.
	Mount string `json:"mount,omitempty"`
	Free  *int64 `json:"free,omitempty"`
}

// Public is implemented by errors that carry their own Chinese summary and
// code, such as *gitx.Error and *ptyd.RemoteError. Error() stays the raw
// text; an empty Summary keeps only the caller's prefix.
type Public interface {
	error
	Summary() string
	Code() string
}

// Error attaches a summary and a code to an error from outside its package.
// Error() is the original text, so logs and further wrapping keep it.
type Error struct {
	Text string // Chinese summary
	Kind string // stable code, optional
	Err  error
}

func (e *Error) Error() string   { return e.Err.Error() }
func (e *Error) Unwrap() error   { return e.Err }
func (e *Error) Summary() string { return e.Text }
func (e *Error) Code() string    { return e.Kind }

// Wrap returns err with summary and code; the response's detail is err's text.
func Wrap(err error, code, summary string) error {
	return &Error{Text: summary, Kind: code, Err: err}
}

// fallback is the summary of a raw error that came without any Chinese text.
const fallback = "出错了，原因见详情"

// BodyOf splits err into summary, detail and code. The outermost Public or
// system error in the chain is the raw part.
func BodyOf(err error) Body {
	full := err.Error()
	node, summary, code, ok := find(err)
	if !ok || node.Error() == "" || !strings.Contains(full, node.Error()) {
		return Body{Error: full}
	}
	raw := node.Error()
	var mount string
	var free *int64
	if IsDisk(code) {
		summary, mount, free = diskBody(code, diskPathsOf(node))
	}
	text := strings.Replace(full, raw, summary, 1)
	if summary == "" {
		text = trimSeparators(strings.Replace(full, raw, "", 1))
	}
	if text == "" {
		text = fallback
	}
	b := Body{Error: text, Code: code, Mount: mount, Free: free}
	if raw != text {
		b.Detail = raw
	}
	return b
}

// Write sends err as the JSON error body with status. A refused write
// (disk full or read-only) is 507 whatever the caller's status was: it is
// the same condition at every exit (FT47-02).
func Write(w http.ResponseWriter, status int, err error) {
	WriteBody(w, status, BodyOf(err))
}

// WriteBody sends b; extra fields are merged in (for a 409 that carries the
// object the page needs to offer its next step).
func WriteBody(w http.ResponseWriter, status int, b Body, extra ...map[string]any) {
	if IsDisk(b.Code) {
		status = http.StatusInsufficientStorage
	}
	var v any = b
	if len(extra) > 0 {
		m := Fields(b)
		for _, x := range extra {
			for k, val := range x {
				m[k] = val
			}
		}
		v = m
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write response: %v", err)
	}
}

// Fields is b as a map, for a response that adds its own fields beside it.
func Fields(b Body) map[string]any {
	m := map[string]any{"error": b.Error}
	if b.Detail != "" {
		m["detail"] = b.Detail
	}
	if b.Code != "" {
		m["code"] = b.Code
	}
	if b.Mount != "" {
		m["mount"] = b.Mount
	}
	if b.Free != nil {
		m["free"] = *b.Free
	}
	return m
}

// find walks err's chain (both Unwrap forms) outermost first and returns
// the raw part with its summary and code.
func find(err error) (node error, summary, code string, ok bool) {
	if err == nil {
		return nil, "", "", false
	}
	if p, isPublic := err.(Public); isPublic {
		return err, p.Summary(), p.Code(), true
	}
	if summary, code, isSystem := system(err); isSystem {
		return err, summary, code, true
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return find(u.Unwrap())
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			if node, summary, code, ok := find(e); ok {
				return node, summary, code, true
			}
		}
	}
	return nil, "", "", false
}

// system describes the standard library errors that reach the page most:
// exec, file system, exit status and sockets. Others keep the prefix only.
func system(err error) (summary, code string, ok bool) {
	switch e := err.(type) {
	case *exec.Error:
		if errors.Is(e.Err, exec.ErrNotFound) {
			return fmt.Sprintf("找不到命令 %s，确认已经安装并在 PATH 里", e.Name), "exec_not_found", true
		}
		return "", "", true
	case *fs.PathError:
		return pathSummary(e)
	case *exec.ExitError:
		if st, isWait := e.Sys().(syscall.WaitStatus); isWait && st.Signaled() {
			return fmt.Sprintf("命令被系统结束（%s）", st.Signal()), "exit_signal", true
		}
		return fmt.Sprintf("命令异常退出（退出码 %d）", e.ExitCode()), "exit_status", true
	case *os.SyscallError, syscall.Errno, *os.LinkError:
		return "", diskCode(err), true
	case *net.OpError:
		return "", "", true
	}
	switch err {
	case fs.ErrNotExist:
		return "文件不存在", "not_found", true
	case fs.ErrPermission:
		return "没有权限", "permission_denied", true
	}
	return "", "", false
}

func pathSummary(e *fs.PathError) (string, string, bool) {
	if code := diskCode(e.Err); code != "" {
		return "", code, true // BodyOf names the mount and the space left
	}
	switch e.Op {
	case "fork/exec":
		switch {
		case errors.Is(e.Err, syscall.EACCES):
			return "没有执行权限：" + e.Path, "exec_permission", true
		case errors.Is(e.Err, syscall.ENOENT):
			return "找不到程序 " + e.Path, "exec_not_found", true
		}
		return "", "", true
	case "chdir":
		if errors.Is(e.Err, syscall.ENOENT) || errors.Is(e.Err, syscall.ENOTDIR) {
			return "工作目录 " + e.Path + " 已不存在", "cwd_missing", true
		}
	}
	switch {
	case errors.Is(e.Err, syscall.ENOENT):
		return e.Path + " 不存在", "not_found", true
	case errors.Is(e.Err, syscall.EACCES), errors.Is(e.Err, syscall.EPERM):
		return "没有权限访问 " + e.Path, "permission_denied", true
	case errors.Is(e.Err, syscall.ENOTDIR):
		return e.Path + " 不是目录", "not_a_directory", true
	case errors.Is(e.Err, syscall.ELOOP):
		return e.Path + " 的符号链接形成了循环", "symlink_loop", true
	}
	return "", "", true
}

// trimSeparators removes what the raw part leaves behind: empty brackets
// and a trailing separator.
func trimSeparators(s string) string {
	s = strings.NewReplacer("（）", "", "()", "").Replace(s)
	return strings.TrimRight(strings.TrimSpace(s), "：:，,；; \n")
}
