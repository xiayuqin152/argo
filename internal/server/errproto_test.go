package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/apierr"
	"loom/internal/gitx"
	"loom/internal/ptyd"
	"loom/internal/quickcommands"
	"loom/internal/testdisk"
)

func errorBody(t *testing.T, w *httptest.ResponseRecorder) apierr.Body {
	t.Helper()
	var b apierr.Body
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatalf("error body: %v %s", err, w.Body)
	}
	return b
}

// Audit item 2: a command or program the daemon cannot start is the
// request's fault (400) with a Chinese summary; the daemon's own text is the
// detail and the code names the case. The Agent launch used to answer 500
// with the raw `fork/exec …` text.
func TestLaunchErrorsHaveSummaryDetailAndCode(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	a, _ := e.repos()
	id := e.workspace(a)

	w := e.do(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a, "command": []string{"loom-no-such-command"}}, bearer)
	b := errorBody(t, w)
	if w.Code != http.StatusBadRequest || b.Code != "exec_not_found" || b.Error != "找不到命令 loom-no-such-command，确认已经安装并在 PATH 里" ||
		b.Detail != `exec: "loom-no-such-command": executable file not found in $PATH` {
		t.Fatalf("missing command: %d %+v", w.Code, b)
	}

	plain := filepath.Join(a, "README.md") // a file without the execute bit
	w = e.do(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a, "command": []string{plain}}, bearer)
	b = errorBody(t, w)
	if w.Code != http.StatusBadRequest || b.Code != "exec_permission" || b.Error != "没有执行权限："+plain || b.Detail != "fork/exec "+plain+": permission denied" {
		t.Fatalf("not executable: %d %+v", w.Code, b)
	}

	// The Agent wrapper (loomd _agent) cannot run: same classification.
	e.s.Exe = plain
	w = e.do(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": a, "profile": "Fake CC"}, bearer)
	b = errorBody(t, w)
	if w.Code != http.StatusBadRequest || b.Code != "exec_permission" || !strings.HasPrefix(b.Error, "没有执行权限：") || !strings.Contains(b.Detail, "permission denied") {
		t.Fatalf("agent launch: %d %+v", w.Code, b)
	}
}

// A ptyd that stops answering mid-request is "terminal service did not
// answer" (503), not a 500 with EOF or a socket path in the summary.
func TestPtydNoAnswerIsAServiceError(t *testing.T) {
	w := httptest.NewRecorder()
	fail(w, fmt.Errorf("%w：%w", ptyd.ErrNoAnswer, io.ErrUnexpectedEOF))
	b := errorBody(t, w)
	if w.Code != http.StatusServiceUnavailable || b.Code != "ptyd_no_answer" || strings.Contains(b.Error, "EOF") || !strings.Contains(b.Detail, "unexpected EOF") {
		t.Fatalf("no answer: %d %+v", w.Code, b)
	}
	w = httptest.NewRecorder()
	fail(w, fmt.Errorf("%w: dial unix /run/x/ptyd.sock: connect: no such file or directory", ptyd.ErrUnavailable))
	b = errorBody(t, w)
	if w.Code != http.StatusServiceUnavailable || b.Code != "ptyd_unavailable" || strings.Contains(b.Error, "ptyd.sock") || !strings.Contains(b.Detail, "ptyd.sock") {
		t.Fatalf("unavailable: %d %+v", w.Code, b)
	}
}

// A missing file keeps the caller's message and names the path; the old
// mapping said 「文件不存在」 for every os.ErrNotExist (audit S53).
func TestMissingFileKeepsTheCallersMessage(t *testing.T) {
	w := httptest.NewRecorder()
	_, err := os.Open("/loom-no-such-dir/manifest.json")
	fail(w, fmt.Errorf("读取任务记录失败：%w", err))
	b := errorBody(t, w)
	if w.Code != http.StatusNotFound || b.Error != "读取任务记录失败：/loom-no-such-dir/manifest.json 不存在" || b.Code != "not_found" ||
		b.Detail != "open /loom-no-such-dir/manifest.json: no such file or directory" {
		t.Fatalf("missing file: %d %+v", w.Code, b)
	}
}

// Audit item 5 / S3: a task branch checked out in another worktree is "branch
// in use" (409, git_branch_in_use), no longer 「目标已存在」, and git's own
// text is the detail.
func TestTaskBranchInUseIsNotTargetExists(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.container()
	id := e.projectFixture(c, "acme").ID
	elsewhere := filepath.Join(e.home, "elsewhere")
	git(t, filepath.Join(c, "repos", "a", "main"), "worktree", "add", "-q", "-b", "other", elsewhere)
	w := e.do(http.MethodPost, "/api/workspaces/"+id+"/tasks", map[string]any{"name": "other", "repos": []string{"a"}}, bearer)
	b := errorBody(t, w)
	if w.Code != http.StatusConflict || b.Code != "git_branch_in_use" || strings.Contains(b.Error, "目标已存在") ||
		!strings.Contains(b.Error, "分支 other 已经在另一个工作树 "+elsewhere+" 里用着") || !strings.Contains(b.Detail, "fatal:") {
		t.Fatalf("branch in use: %d %+v", w.Code, b)
	}
}

// A resume refused because the session is held keeps its fields beside the
// error ones: the next step, the raw ownership error and the terminal.
func TestSessionBusyResumeKeepsTerminalAndDetail(t *testing.T) {
	w := httptest.NewRecorder()
	writeSessionBusy(w, fmt.Errorf("%w: native session is owned by task t-42 (running)", providers.ErrTaskSessionBusy), "t9")
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusConflict || got["code"] != "session_busy" || got["terminal"] != "t9" ||
		!strings.HasPrefix(got["error"], "这个会话正被后台任务 t-42 使用") || !strings.Contains(got["detail"], "owned by task t-42") {
		t.Fatalf("%d %v", w.Code, got)
	}
}

// FT47-02 against a real full file system (testdisk): a quick command saved
// on a filled 64 KiB tmpfs. The answer is 507 disk_full naming that mount
// with what is left, git-free and errno-free in the summary; the store keeps
// its old document and no temporary file.
func TestDiskFullIsOneCodeWithTheMount(t *testing.T) {
	dir := testdisk.Tiny(t, "64k")
	if dir == "" {
		return
	}
	e := newEnv(t)
	store := filepath.Join(dir, "quick-commands.json")
	e.s.quick = quickcommands.OpenAt(store)
	e.api(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "盘满前"}), nil)
	before, err := os.ReadFile(store)
	if err != nil {
		t.Fatal(err)
	}
	testdisk.Fill(t, dir)

	w := e.do(http.MethodPost, "/api/quick-commands", quickBody("", map[string]any{"name": "盘满后"}), bearer)
	b := errorBody(t, w)
	if w.Code != http.StatusInsufficientStorage || b.Code != "disk_full" || b.Mount != dir || b.Free == nil || *b.Free > 4096 ||
		!strings.HasPrefix(b.Error, "远程 "+dir+" 磁盘已满（剩余 ") || strings.Contains(b.Error, "no space") || !strings.Contains(b.Detail, "no space left on device") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if after, _ := os.ReadFile(store); string(after) != string(before) {
		t.Fatalf("the saved document changed:\n%s", after)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".quick-commands-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	// git on the same disk reports it in its own words; the body is the same.
	_, gerr := gitx.Run(t.Context(), dir, nil, "init", "-q", "repo")
	if g := apierr.BodyOf(fmt.Errorf("创建工作树失败：%w", gerr)); gerr == nil || g.Code != "disk_full" || g.Mount != dir || !strings.Contains(g.Detail, "No space left on device") {
		t.Fatalf("git on a full disk: %v → %+v", gerr, g)
	}
}

// FT100-03: when a quota is back is written in the user's zone, with the
// date when it is not today there. The zone is not this machine's, so the
// host's zone cannot pass for it.
func TestUserClock(t *testing.T) {
	honolulu, err := time.LoadLocation("Pacific/Honolulu")
	if err != nil {
		t.Skip(err)
	}
	s := &Server{UserZone: func() *time.Location { return honolulu }}
	now := time.Date(2026, 11, 5, 20, 0, 0, 0, time.UTC) // 10:00 in Honolulu
	for at, want := range map[time.Time]string{
		time.Date(2026, 11, 5, 21, 3, 0, 0, time.UTC):  "11:03",
		time.Date(2026, 11, 6, 9, 30, 0, 0, time.UTC):  "23:30",       // tomorrow in UTC, today there
		time.Date(2026, 11, 6, 10, 30, 0, 0, time.UTC): "11-06 00:30", // tomorrow there
		{}: "",
	} {
		if got := s.userClock(at, now); got != want {
			t.Errorf("%v → %q, want %q", at, got, want)
		}
	}
}
