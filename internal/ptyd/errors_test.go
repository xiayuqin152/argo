package ptyd

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// The daemon's create failures, produced by a real daemon, get a code and a
// Chinese summary in loomd (the wire protocol is unchanged: the reply is
// still one string).
func TestRemoteCreateErrorsAreClassified(t *testing.T) {
	c, _ := startDaemon(t)
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain")
	os.WriteFile(plain, []byte("echo\n"), 0o644)
	gone := filepath.Join(dir, "gone")
	for _, tc := range []struct {
		spec          CreateSpec
		code, summary string
	}{
		{CreateSpec{CWD: gone}, "cwd_missing", "工作目录 " + gone + " 已不存在"},
		{CreateSpec{CWD: dir, Command: []string{"loom-no-such-command"}}, "exec_not_found", "找不到命令 loom-no-such-command，确认已经安装并在 PATH 里"},
		{CreateSpec{CWD: dir, Command: []string{plain}}, "exec_permission", "没有执行权限：" + plain},
		{CreateSpec{CWD: dir, Command: []string{filepath.Join(dir, "missing")}}, "exec_not_found", "找不到程序 " + filepath.Join(dir, "missing")},
		{CreateSpec{CWD: dir, Context: "a\x00b"}, "ptyd_rejected", "终端服务拒绝了这个请求"},
	} {
		_, err := c.Create(tc.spec)
		var remote *RemoteError
		if !errors.As(err, &remote) || remote.Code() != tc.code || remote.Summary() != tc.summary {
			t.Errorf("%+v: %v → %q %q", tc.spec, err, codeOf(remote), summaryOf(remote))
		}
	}
	if r := (&RemoteError{Msg: "something new"}); r.Code() != "ptyd_error" || r.Summary() != "终端服务报错" {
		t.Errorf("unknown reply: %q %q", r.Code(), r.Summary())
	}
	// A daemon reply naming a full disk is the same disk_full as everywhere
	// else (FT47-02); apierr writes its summary.
	if r := (&RemoteError{Msg: "write manifest: write /s/manifest.json: no space left on device"}); r.Code() != "disk_full" {
		t.Errorf("full disk reply: %q", r.Code())
	}
}

func codeOf(r *RemoteError) string {
	if r == nil {
		return ""
	}
	return r.Code()
}

func summaryOf(r *RemoteError) string {
	if r == nil {
		return ""
	}
	return r.Summary()
}

// A daemon that greets and then hangs up mid-request is "no answer", kept
// apart from "not running": callers that read "not running" as "no
// terminals" (worktree removal) must not see it as such.
func TestHangUpAfterHelloIsNoAnswer(t *testing.T) {
	socket := filepath.Join(shortTemp(t), "p.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var hello Request
			readJSON(conn, &hello)
			WriteJSON(conn, Response{OK: true, Version: Version, PID: 1})
			var req Request
			readJSON(conn, &req)
			conn.Close()
		}
	}()
	_, err = (&Client{Socket: socket}).List()
	if !errors.Is(err, ErrNoAnswer) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("list: %v", err)
	}
	_, _, err = (&Client{Socket: socket}).Attach("t1")
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("attach: %v", err)
	}
}
