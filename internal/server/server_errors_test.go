package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// The page and the Mac must not show transport or ownership internals; the
// original error stays in loomd.log.
func TestFailLocalizesInternalErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		status  int
		want    string
		notWant string
	}{
		{"terminal exited", &ptyd.RemoteError{Msg: "terminal has exited"}, http.StatusInternalServerError, "终端已退出，请重新打开", "terminal has exited"},
		{"daemon unavailable", fmt.Errorf("%w: dial unix /run/ptyd.sock: connect: no such file or directory", ptyd.ErrUnavailable), http.StatusServiceUnavailable, "终端守护进程未运行", "dial unix"},
		{"session busy with task", fmt.Errorf("%w: native session is owned by task t-42 (running)", providers.ErrTaskSessionBusy), http.StatusConflict, "这个会话正被后台任务 t-42 使用", "session_busy"},
		{"session busy with agent run", fmt.Errorf("%w: native session is owned by agent run r-7", providers.ErrTaskSessionBusy), http.StatusConflict, "这个会话正被 Agent r-7 使用，请先关闭它的终端", "后台任务"},
		{"corrupt run record", &store.CorruptError{Path: "/x/sessions/run-1/manifest.json", Err: errors.New("unexpected end of JSON input")}, http.StatusInternalServerError, "文件原样保留", "unexpected end"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			fail(w, tc.err)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d", w.Code, tc.status)
			}
			var body struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(body.Error, tc.want) || strings.Contains(body.Error, tc.notWant) {
				t.Fatalf("error = %q, want %q without %q", body.Error, tc.want, tc.notWant)
			}
		})
	}
}

func TestDependencyErrorPointsAtTheCurrentProxySetting(t *testing.T) {
	msg := dependencyError(errors.New("下载失败"))
	if !strings.Contains(msg, "设置 → 网络") || !strings.Contains(msg, "argo setup --proxy <url>") {
		t.Fatalf("dependency error does not name a current entry point: %q", msg)
	}
	if strings.Contains(msg, "~/.config/loom/config.json") {
		t.Fatalf("dependency error still points at the removed top-level proxy: %q", msg)
	}
	// IN-07: a full disk names the directory, not the proxy.
	full := fmt.Errorf("下载 x 中断：%w", &fs.PathError{Op: "write", Path: filepath.Join(t.TempDir(), ".dl-1"), Err: syscall.ENOSPC})
	msg = dependencyError(full)
	if !strings.Contains(msg, "远程磁盘空间不足") || !strings.Contains(msg, "所在分区只剩") || strings.Contains(msg, "代理") {
		t.Fatalf("full disk error = %q", msg)
	}
}
