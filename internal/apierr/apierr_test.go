package apierr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http/httptest"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

type public struct{ raw, summary, code string }

func (p public) Error() string   { return p.raw }
func (p public) Summary() string { return p.summary }
func (p public) Code() string    { return p.code }

func TestBodyOf(t *testing.T) {
	_, notFound := exec.LookPath("loom-no-such-command")
	for _, c := range []struct {
		name string
		err  error
		want Body
	}{
		{"plain Chinese error stays as it is",
			errors.New("任务名不能为空"), Body{Error: "任务名不能为空"}},
		{"public error behind a prefix",
			fmt.Errorf("删除工作树失败：%w", public{"git worktree: fatal: '/w' contains modified or untracked files", "工作树里有未提交的改动，没有删除", "git_worktree_dirty"}),
			Body{Error: "删除工作树失败：工作树里有未提交的改动，没有删除", Detail: "git worktree: fatal: '/w' contains modified or untracked files", Code: "git_worktree_dirty"}},
		{"exec permission",
			fmt.Errorf("启动 Agent 失败：%w", &fs.PathError{Op: "fork/exec", Path: "/u/bin/claude", Err: syscall.EACCES}),
			Body{Error: "启动 Agent 失败：没有执行权限：/u/bin/claude", Detail: "fork/exec /u/bin/claude: permission denied", Code: "exec_permission"}},
		{"command not found",
			notFound,
			Body{Error: "找不到命令 loom-no-such-command，确认已经安装并在 PATH 里", Detail: notFound.Error(), Code: "exec_not_found"}},
		{"unclassified system error keeps the prefix only",
			fmt.Errorf("目录不可用：/p（%w）", &fs.PathError{Op: "stat", Path: "/p", Err: syscall.EIO}),
			Body{Error: "目录不可用：/p", Detail: "stat /p: input/output error"}},
		{"raw error without any Chinese text",
			&fs.PathError{Op: "read", Path: "/x", Err: syscall.EIO},
			Body{Error: fallback, Detail: "read /x: input/output error"}},
		{"missing file names the path",
			fmt.Errorf("读取记录失败：%w", &fs.PathError{Op: "open", Path: "/r/manifest.json", Err: syscall.ENOENT}),
			Body{Error: "读取记录失败：/r/manifest.json 不存在", Detail: "open /r/manifest.json: no such file or directory", Code: "not_found"}},
		{"bare not-exist sentinel",
			fmt.Errorf("任务 t1：%w", os.ErrNotExist),
			Body{Error: "任务 t1：文件不存在", Detail: "file does not exist", Code: "not_found"}},
		{"Wrap replaces the whole text and keeps it as detail",
			Wrap(fmt.Errorf("终端守护进程 ptyd 未运行: dial unix /run/p.sock: connect: no such file or directory"), "ptyd_unavailable", "终端守护进程未运行"),
			Body{Error: "终端守护进程未运行", Detail: "终端守护进程 ptyd 未运行: dial unix /run/p.sock: connect: no such file or directory", Code: "ptyd_unavailable"}},
		{"joined errors are searched",
			fmt.Errorf("保存失败：%w", errors.Join(errors.New("第一项"), &fs.PathError{Op: "open", Path: "/c", Err: syscall.EACCES})),
			Body{Error: "保存失败：第一项\n没有权限访问 /c", Detail: "open /c: permission denied", Code: "permission_denied"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := BodyOf(c.err); got != c.want {
				t.Fatalf("BodyOf(%q)\n got %+v\nwant %+v", c.err, got, c.want)
			}
		})
	}
}

func TestWriteBodyMergesExtraFields(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteBody(rec, 409, Body{Error: "e", Detail: "d", Code: "c"}, map[string]any{"entry": 1})
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 409 || got["error"] != "e" || got["detail"] != "d" || got["code"] != "c" || got["entry"] != float64(1) {
		t.Fatalf("%d %v", rec.Code, got)
	}
	rec = httptest.NewRecorder()
	Write(rec, 500, errors.New("只有摘要"))
	if s := rec.Body.String(); s != "{\"error\":\"只有摘要\"}\n" {
		t.Fatalf("body %q", s)
	}
}
