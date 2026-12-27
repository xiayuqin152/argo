package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// forkFakeClaude stands in for claude and its wrappers: it records its
// arguments and every input line, reports SessionStart through the observer
// hook after a delay (input that arrives before it is logged as early:), and
// then reads lines like the composer. A script the test drops at $log.cmd
// runs inside the agent's own process tree (output in $log.cmdout), without
// typing into its terminal. As a background task it runs $FAKE_DIR/task.cmd,
// which TestForkAgent writes in as a literal path: the wrapper guard follows a
// handover only to a script it can locate, and refuses a lower permission
// level when an environment variable decides the path.
const forkFakeClaude = `#!/bin/bash
name=$(basename "$0")
if [ -n "$LOOM_TASK_ID" ]; then
  cat >/dev/null
  sh "$FAKE_DIR/task.cmd" > "$FAKE_DIR/task.out" 2>&1
  exit 0
fi
log="$FAKE_DIR/$name-$LOOM_RUN_ID"
printf '%s\n' "$@" > "$log.args"
me=$$
( while kill -0 $me 2>/dev/null; do
    if [ -f "$log.cmd" ]; then
      sh "$log.cmd" > "$log.cmdout.tmp" 2>&1; echo "rc=$?" >> "$log.cmdout.tmp"
      rm -f "$log.cmd"; mv "$log.cmdout.tmp" "$log.cmdout"
    fi
    sleep 0.1
  done ) &
sid=""; src=startup; prev=""
for a in "$@"; do
  [ "$prev" = "--session-id" ] && sid="$a"
  [ "$a" = "--resume" ] && src=resume
  prev="$a"
done
echo "FAKE $name run=$LOOM_RUN_ID"
echo "SOURCE-SCREEN-MARK $name"
sleep 1.5
while IFS= read -r -t 0.05 line; do printf 'early:%s\n' "$line" >> "$log.stdin"; done
printf '{"hook_event_name":"SessionStart","session_id":"%s","source":"%s"}' "$sid" "$src" | "$LOOMD" hook
echo "> "
while IFS= read -r line; do printf 'line:%s\n' "$line" >> "$log.stdin"; done
`

// forkFakeCodex prints its banner, then after a delay Codex's prompt glyph.
const forkFakeCodex = `#!/bin/bash
name=$(basename "$0")
log="$FAKE_DIR/$name-$LOOM_RUN_ID"
if [[ -f "$FAKE_DIR/codex-source" ]]; then
  exec 9<"$(<"$FAKE_DIR/codex-source")" && echo ready > "$log.open"
fi
printf '%s\n' "$@" > "$log.args"
echo "FAKE $name run=$LOOM_RUN_ID"
sleep 1.5
while IFS= read -r -t 0.05 line; do printf 'early:%s\n' "$line" >> "$log.stdin"; done
printf '\xe2\x80\xba '
while IFS= read -r line; do printf 'line:%s\n' "$line" >> "$log.stdin"; done
`

type forkResult struct {
	term
	Fork struct {
		Source         string `json:"source"`
		SourceTerminal string `json:"sourceTerminal"`
		Mode           string `json:"mode"`
		Placement      string `json:"placement"`
		Message        bool   `json:"message"`
		HandedOff      bool   `json:"handedOff"`
		HandOffError   string `json:"handOffError"`
	} `json:"fork"`
	CWD string `json:"cwd"`
}

func TestForkAgent(t *testing.T) {
	e := newE2E(t)
	fakes := filepath.Join(e.base, "fake")
	claudeHome := filepath.Join(e.base, "claude-home")
	codexHome := filepath.Join(e.base, "codex-home")
	for _, d := range []string{fakes, claudeHome, codexHome} {
		os.MkdirAll(d, 0700)
	}
	e.env = append(e.env, "FAKE_DIR="+fakes, "CLAUDE_CONFIG_DIR="+claudeHome, "CODEX_HOME="+codexHome)
	put := func(path, content string, mode os.FileMode) {
		t.Helper()
		os.MkdirAll(filepath.Dir(path), 0755)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"fakeclaude", "fakekiro"} {
		script := strings.Replace(forkFakeClaude, `"$FAKE_DIR/task.cmd"`, "'"+filepath.Join(fakes, "task.cmd")+"'", 1)
		put(filepath.Join(e.base, "bin", name), e.fakeCLI(script), 0755)
	}
	put(filepath.Join(e.base, "bin", "fakecodex"), forkFakeCodex, 0755)
	put(filepath.Join(e.base, "config", "loom", "config.json"), `{"gateway":{"listen":"127.0.0.1:0"},"tasks":{"maxCPU":1,"maxMem":1},"profiles":[
		{"name":"FakeClaude","engine":"claude","command":"fakeclaude"},
		{"name":"FakeKiro","engine":"claude","command":"fakekiro"},
		{"name":"FakeCodex","engine":"codex","command":"fakecodex"}]}`, 0600)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	proj := filepath.Join(e.base, "home", "proj")
	put(filepath.Join(proj, "src", "main.go"), "package main\n", 0644)
	if out, err := exec.Command("git", "init", "-q", "-b", "main", proj).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("fork", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	read := func(path string) string { b, _ := os.ReadFile(path); return string(b) }
	waitFile := func(path, want string) string {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if s := read(path); strings.Contains(s, want) {
				return s
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("%s never got %q: %q", filepath.Base(path), want, read(path))
		return ""
	}
	manifest := func(run string) model.Manifest {
		var m model.Manifest
		if err := json.Unmarshal([]byte(read(filepath.Join(e.base, "state", "loom", "sessions", run, "manifest.json"))), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	// The source: a Claude agent with a native record of one finished turn
	// that edited src/main.go.
	var src term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "FakeClaude", "context": "root:" + proj}, &src); c != http.StatusOK || src.Agent == nil {
		t.Fatalf("source agent: %d", c)
	}
	srcLog := filepath.Join(fakes, "fakeclaude-"+src.Agent.Run)
	waitFile(filepath.Join(e.base, "state", "loom", "sessions", src.Agent.Run, "events.jsonl"), "SessionStart")
	srcArgs := read(srcLog + ".args")
	sid := manifest(src.Agent.Run).RootSessionID
	transcript := filepath.Join(claudeHome, "projects", providers.ClaudeProjectPath(proj), sid+".jsonl")
	now := time.Now().UTC()
	stamp := func(s int) string { return now.Add(time.Duration(s-10) * time.Second).Format(time.RFC3339Nano) }
	put(transcript, strings.Join([]string{
		fmt.Sprintf(`{"type":"user","uuid":"u1","timestamp":%q,"cwd":%q,"message":{"role":"user","content":"把登录超时修好"}}`, stamp(1), proj),
		fmt.Sprintf(`{"type":"assistant","uuid":"a1","timestamp":%q,"message":{"role":"assistant","content":[{"type":"text","text":"已定位到重试逻辑，改了 main.go"},{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":%q,"old_string":"a","new_string":"b"}}]}}`, stamp(2), filepath.Join(proj, "src", "main.go")),
		fmt.Sprintf(`{"type":"user","uuid":"u2","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`, stamp(3)),
		fmt.Sprintf(`{"type":"assistant","uuid":"a2","timestamp":%q,"message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"TodoWrite","input":{"todos":[{"content":"读代码","status":"completed","activeForm":"读代码"},{"content":"改重试","status":"in_progress","activeForm":"改重试"},{"content":"补测试","status":"pending","activeForm":"补测试"}]}}]}}`, stamp(4)),
		fmt.Sprintf(`{"type":"user","uuid":"u3","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`, stamp(5)),
		// Stamped after the launch, so the question is this process's own.
		fmt.Sprintf(`{"type":"assistant","uuid":"a3","timestamp":%q,"message":{"role":"assistant","content":[{"type":"tool_use","id":"t3","name":"AskUserQuestion","input":{"questions":[{"question":"要不要保留旧接口？","header":"接口","multiSelect":false,"options":[{"label":"保留"},{"label":"删掉"}]}]}}]}}`, stamp(12)),
	}, "\n")+"\n", 0600)
	sum := sha256.Sum256([]byte(read(transcript)))
	time.Sleep(1100 * time.Millisecond) // the team snapshot is cached for a second

	// Errors: unknown run, bad placement, unknown CLI.
	if c := e.api(http.MethodPost, "/api/agents/20260101-000000-deadbeef/fork", map[string]any{}, nil); c != http.StatusNotFound {
		t.Fatalf("unknown run: %d", c)
	}
	if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"placement": "left"}, nil); c != http.StatusBadRequest {
		t.Fatalf("bad placement: %d", c)
	}
	if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"cli": "nope"}, nil); c != http.StatusBadRequest {
		t.Fatalf("unknown cli: %d", c)
	}

	// Both fork kinds keep the source's notification level (FT18-01).
	if c := e.api(http.MethodPut, "/api/agents/"+src.Agent.Run+"/notify", map[string]any{"level": "needs"}, nil); c != http.StatusOK {
		t.Fatalf("notify level: %d", c)
	}

	// 1. Same engine (Claude → another Claude wrapper): native fork; the
	// read-only instruction is typed in after SessionStart.
	var native forkResult
	if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"cli": "FakeKiro", "prompt": "看下日志", "readonly": true, "placement": "down"}, &native); c != http.StatusOK {
		t.Fatalf("native fork: %d", c)
	}
	if native.Fork.Mode != "native" || native.Fork.Placement != "down" || native.Fork.Source != src.Agent.Run || native.Fork.SourceTerminal != src.ID || !native.Fork.Message || native.Agent == nil || native.CWD != proj {
		t.Fatalf("native fork: %+v", native)
	}
	nlog := filepath.Join(fakes, "fakekiro-"+native.Agent.Run)
	args := waitFile(nlog+".args", "--fork-session")
	nm := manifest(native.Agent.Run)
	if !strings.Contains(args, "--resume\n"+sid+"\n--fork-session") || !strings.Contains(args, "--session-id\n"+nm.RootSessionID+"\n") || nm.RootSessionID == sid || nm.ForkRunID != src.Agent.Run || nm.ForkSourceID != sid || nm.Notify != "needs" {
		t.Fatalf("native fork args %q manifest %+v", args, nm)
	}
	in := waitFile(nlog+".stdin", "看下日志")
	if strings.Contains(in, "early:") || !strings.Contains(in, "line:\x1b[200~"+handoff.ReadonlyPrefix+"看下日志\x1b[201~\n") {
		t.Fatalf("native fork input: %q", in)
	}

	// 2. Another engine (Claude → Codex): the handoff text is the first
	// message, sent once Codex shows its prompt.
	var hand forkResult
	if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"cli": "fakecodex", "prompt": "检查错误处理"}, &hand); c != http.StatusOK {
		t.Fatalf("handoff fork: %d", c)
	}
	if hand.Fork.Mode != "handoff" || hand.Fork.Placement != "right" || !hand.Fork.Message {
		t.Fatalf("handoff fork: %+v", hand)
	}
	if hm := manifest(hand.Agent.Run); hm.Notify != "needs" {
		t.Fatalf("handoff fork notify level = %q", hm.Notify)
	}
	if manifest(src.Agent.Run).Leader || manifest(hand.Agent.Run).Leader {
		t.Fatalf("ordinary source fork changed Leader mode: src=%v hand=%v", manifest(src.Agent.Run).Leader, manifest(hand.Agent.Run).Leader)
	}
	hlog := filepath.Join(fakes, "fakecodex-"+hand.Agent.Run)
	in = waitFile(hlog+".stdin", "用户的新指令：检查错误处理")
	hargs := read(hlog + ".args")
	for _, arg := range strings.Split(hargs, "\n") {
		// A fixture path can contain "fork"; only a native-fork argument
		// would change this ordinary cross-engine handoff's semantics.
		if arg == "fork" || strings.HasPrefix(arg, "--fork") {
			t.Fatalf("ordinary handoff fork got native-fork argument: %q", hargs)
		}
	}
	if strings.Contains(hargs, "主 Agent") || strings.Contains(hargs, "team-start") || !strings.Contains(hargs, "当前会话运行在 Argo") {
		t.Fatalf("ordinary handoff fork got team/fork injection: %q", hargs)
	}
	if !strings.Contains(hargs, "-c\nprojects={\""+proj+"\"={trust_level=\"trusted\"}}\n") {
		t.Fatalf("handoff args lack scoped Codex trust map: %q", hargs)
	}
	for _, want := range []string{"line:\x1b[200~" + handoff.Header, "当前目录：" + proj, "line:## 任务\nline:把登录超时修好", "line:【用户】\nline:把登录超时修好", "line:【Agent】\nline:已定位到重试逻辑，改了 main.go",
		"line:- src/main.go", transcript, "只在缺少细节时按需读取原会话", "不要修改、删除或恢复原会话", "line:用户的新指令：检查错误处理\x1b[201~\n",
		// FT34-02: plan, checkout and the open question, before the conversation.
		"line:## 计划进度\nline:共 3 步，已完成 1 步\nline:- [完成] 读代码\nline:- [进行中] 改重试\nline:- [未开始] 补测试",
		"line:## 工作区状态\nline:分支：main\nline:未提交的改动：1 个文件",
		"line:## 还没回答的问题\nline:- 要不要保留旧接口？\nline:  选项：保留 / 删掉\nline:  " + handoff.UnansweredNote} {
		if !strings.Contains(in, want) {
			t.Fatalf("handoff input lacks %q:\n%s", want, in)
		}
	}
	if strings.Contains(in, "early:") || strings.Contains(in, handoff.ReadonlyPrefix) || strings.Contains(in, "SOURCE-SCREEN-MARK") || strings.Contains(in, "## 终端最后") {
		t.Fatalf("handoff input: %q", in)
	}

	// The forks are children of the source in the agent list.
	var cards []struct {
		Run  string `json:"run"`
		Fork *struct {
			Run   string `json:"run"`
			Title string `json:"title"`
		} `json:"fork"`
	}
	e.api(http.MethodGet, "/api/agents?ws="+ws.ID, nil, &cards)
	forks := 0
	for _, c := range cards {
		if c.Run == native.Agent.Run || c.Run == hand.Agent.Run {
			if c.Fork == nil || c.Fork.Run != src.Agent.Run || c.Fork.Title == "" {
				t.Fatalf("fork card %+v", c)
			}
			forks++
		}
		if c.Run == src.Agent.Run && c.Fork != nil {
			t.Fatal("the source is no fork")
		}
	}
	if forks != 2 {
		t.Fatalf("cards: %+v", cards)
	}

	// 2b. FT34-03: the preview is what a fork sends now, with the user's
	// options; loomd builds the text again at the fork, so a message that
	// arrives in between is carried and the left-out parts stay out.
	var pv struct {
		Text     string
		Chars    int
		Sections []struct {
			Key      string
			Chars    int
			Optional bool
		}
		Turns         []string
		HasTranscript bool
	}
	if c := e.api(http.MethodGet, "/api/agents/"+src.Agent.Run+"/handoff?omit=terminal", nil, &pv); c != http.StatusOK {
		t.Fatalf("preview: %d", c)
	}
	keys := []string{}
	for _, sec := range pv.Sections {
		keys = append(keys, fmt.Sprintf("%s:%v", sec.Key, sec.Optional))
	}
	if strings.Join(keys, " ") != "task:false plan:false workspace:false questions:false conversation:true transcript:false files:true continue:false" || !pv.HasTranscript ||
		strings.Contains(pv.Text, "## 终端最后") || !strings.Contains(pv.Text, "## 计划进度") || pv.Chars != len([]rune(pv.Text)) || strings.Join(pv.Turns, "|") != "把登录超时修好" {
		t.Fatalf("preview %v %+v", keys, pv)
	}
	for _, q := range []string{"omit=task", "from=x", "omit=nope", "context=unknown"} {
		if c := e.api(http.MethodGet, "/api/agents/"+src.Agent.Run+"/handoff?"+q, nil, nil); c != http.StatusBadRequest {
			t.Fatalf("preview %s: %d", q, c)
		}
	}
	if c := e.api(http.MethodGet, "/api/agents/"+src.Agent.Run+"/handoff?context=full", nil, &pv); c != http.StatusOK || !strings.Contains(pv.Text, "先读取完整的原会话记录") {
		t.Fatalf("full preview: %d %+v", c, pv)
	}
	put(transcript, read(transcript)+fmt.Sprintf(`{"type":"user","uuid":"u4","timestamp":%q,"message":{"role":"user","content":"再看下重试次数"}}`+"\n", stamp(13)), 0600)
	sum = sha256.Sum256([]byte(read(transcript)))
	time.Sleep(1100 * time.Millisecond)
	var shaped forkResult
	if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"cli": "fakecodex", "prompt": "按预览接手", "handoff": map[string]any{"omit": []string{"files", "terminal"}, "from": 2, "context": "full"}}, &shaped); c != http.StatusOK {
		t.Fatalf("shaped fork: %d", c)
	}
	in = waitFile(filepath.Join(fakes, "fakecodex-"+shaped.Agent.Run+".stdin"), "用户的新指令：按预览接手")
	if !strings.Contains(in, "line:【用户】\nline:再看下重试次数") || !strings.Contains(in, "先读取完整的原会话记录") || strings.Contains(in, "line:【用户】\nline:把登录超时修好") ||
		strings.Contains(in, "## 改过的文件") || strings.Contains(in, "## 终端最后") || !strings.Contains(in, "## 计划进度") {
		t.Fatalf("shaped handoff:\n%s", in)
	}
	if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"cli": "fakecodex", "handoff": map[string]any{"omit": []string{"task"}}}, nil); c != http.StatusBadRequest {
		t.Fatalf("fork omitting the task: %d", c)
	}

	// 2c. FT34-04: a writable handoff fork marks the source as handed to it;
	// read-only and native forks do not. A mark that cannot be written leaves
	// the fork running, the manifest as it was and no file behind; it can be
	// tried again, and the user can take the source back.
	type handedCard struct {
		Run      string
		HandedTo *struct{ Run, Name string }
	}
	handedOf := func(run string) *struct{ Run, Name string } {
		var list []handedCard
		e.api(http.MethodGet, "/api/agents?ws="+ws.ID, nil, &list)
		for _, c := range list {
			if c.Run == run {
				return c.HandedTo
			}
		}
		t.Fatalf("no card for %s", run)
		return nil
	}
	for _, body := range []map[string]any{{"cli": "fakecodex", "handOff": true, "readonly": true}, {"cli": "FakeKiro", "handOff": true}} {
		var f forkResult
		if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", body, &f); c != http.StatusOK || f.Fork.HandedOff {
			t.Fatalf("fork %v: %d %+v", body, c, f.Fork)
		}
	}
	if h := handedOf(src.Agent.Run); h != nil {
		t.Fatalf("read-only/native fork marked the source: %+v", h)
	}
	runDir := filepath.Join(e.base, "state", "loom", "sessions", src.Agent.Run)
	before := read(filepath.Join(runDir, "manifest.json"))
	entries := func() int { l, _ := os.ReadDir(runDir); return len(l) }
	n := entries()
	os.Chmod(runDir, 0500)
	var failed forkResult
	c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"cli": "fakecodex", "handOff": true}, &failed)
	os.Chmod(runDir, 0700)
	if c != http.StatusOK || failed.Fork.HandedOff || !strings.Contains(failed.Fork.HandOffError, "未能标为已交接") {
		t.Fatalf("mark failure: %d %+v", c, failed.Fork)
	}
	if read(filepath.Join(runDir, "manifest.json")) != before || entries() != n || handedOf(src.Agent.Run) != nil {
		t.Fatal("a failed mark left something behind")
	}
	if c := e.api(http.MethodPut, "/api/agents/"+src.Agent.Run+"/handed", map[string]any{"run": native.Agent.Run}, nil); c != http.StatusBadRequest {
		t.Fatalf("mark onto a native fork: %d", c)
	}
	if c := e.api(http.MethodPut, "/api/agents/"+src.Agent.Run+"/handed", map[string]any{"run": failed.Agent.Run}, nil); c != http.StatusOK {
		t.Fatalf("mark again: %d", c)
	}
	if h := handedOf(src.Agent.Run); h == nil || h.Run != failed.Agent.Run || h.Name != "FakeCodex" {
		t.Fatalf("handed card %+v", h)
	}
	if c := e.api(http.MethodDelete, "/api/agents/"+src.Agent.Run+"/handed", nil, nil); c != http.StatusNoContent || handedOf(src.Agent.Run) != nil {
		t.Fatalf("take back: %d", c)
	}
	var marked forkResult
	if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"cli": "fakecodex", "handOff": true}, &marked); c != http.StatusOK || !marked.Fork.HandedOff {
		t.Fatalf("hand-off fork: %d %+v", c, marked.Fork)
	}
	if h := handedOf(src.Agent.Run); h == nil || h.Run != marked.Agent.Run {
		t.Fatalf("handed card after the fork %+v", h)
	}

	// 3. Codex → Codex: codex fork <sid>; nothing to type without an instruction.
	csid := "019a0000-0000-7000-8000-00000000c0de"
	ctr := filepath.Join(codexHome, "sessions", "2026", "10", "31", "rollout-2026-10-31T00-00-00-"+csid+".jsonl")
	put(ctr, fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"id":%q,"cwd":%q}}`+"\n", stamp(0), csid, proj), 0600)
	put(filepath.Join(fakes, "codex-source"), ctr, 0600)
	var csrc term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "FakeCodex"}, &csrc); c != http.StatusOK {
		t.Fatalf("codex source: %d", c)
	}
	waitFile(filepath.Join(fakes, "fakecodex-"+csrc.Agent.Run+".open"), "ready")
	if err := os.Remove(filepath.Join(fakes, "codex-source")); err != nil {
		t.Fatal(err)
	}
	var cf forkResult
	if c := e.api(http.MethodPost, "/api/agents/"+csrc.Agent.Run+"/fork", map[string]any{"placement": "tab"}, &cf); c != http.StatusOK {
		t.Fatalf("codex fork: %d", c)
	}
	if cf.Fork.Mode != "native" || cf.Fork.Message || cf.Fork.Placement != "tab" {
		t.Fatalf("codex fork: %+v", cf)
	}
	cargs := waitFile(filepath.Join(fakes, "fakecodex-"+cf.Agent.Run+".args"), "fork")
	if !strings.HasSuffix(cargs, "fork\n"+csid+"\n") {
		t.Fatalf("codex fork args: %q", cargs)
	}

	// 4. The agent forks itself through the control socket, from inside its
	// own process tree.
	quoted := "'" + strings.ReplaceAll(e.bin, "'", `'\''`) + "'"
	inAgent := func(script string) string {
		t.Helper()
		os.Remove(srcLog + ".cmdout")
		put(srcLog+".cmd.tmp", script, 0600)
		if err := os.Rename(srcLog+".cmd.tmp", srcLog+".cmd"); err != nil {
			t.Fatal(err)
		}
		return waitFile(srcLog+".cmdout", "rc=")
	}
	if out := inAgent(quoted + " agent fork --cli fakecodex --readonly --prompt 自己分叉\n"); !strings.Contains(out, "rc=0") || !strings.Contains(out, "已分叉：FakeCodex（交接文本") {
		t.Fatalf("argo agent fork: %s", out)
	}
	cmd := exec.Command(e.bin, "agent", "fork")
	cmd.Env = append(e.env, "LOOM_RUN_ID=")
	if out, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "LOOM_RUN_ID") {
		t.Fatalf("fork outside an agent: %v %s", err, out)
	}
	// BG9-01: claiming the agent's run from outside its process tree is refused.
	cmd = exec.Command(e.bin, "agent", "fork", "--prompt", "冒充")
	cmd.Env = append(e.env, "LOOM_RUN_ID="+src.Agent.Run)
	if out, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "不属于发起调用的进程") {
		t.Fatalf("forged LOOM_RUN_ID: %v %s", err, out)
	}
	// A workspace-shell background task forging its lead's run gets neither
	// a fork nor the browser.
	put(filepath.Join(fakes, "task.cmd"), "LOOM_RUN_ID="+src.Agent.Run+" "+quoted+" agent fork --prompt 冒充; echo fork=$?\n"+
		quoted+" browser --workspace "+ws.ID+" tabs; echo browser=$?\n", 0600)
	// The source and its forks still run in proj: the worker shares the
	// checkout on purpose (UT-04 refuses a second writer otherwise).
	out, code := e.loomdIn(nil, "task", "start", "--cli", "FakeClaude", "--autonomy", "workspace-shell", "--force-shared", "-w", proj, "冒充 lead")
	if code != 0 {
		t.Fatalf("worker: %d %s", code, out)
	}
	e.loomdIn(nil, "task", "wait", strings.TrimSpace(strings.SplitN(out, "\n", 2)[0]), "--timeout", "30")
	if got := read(filepath.Join(fakes, "task.out")); !strings.Contains(got, "fork=2") || !strings.Contains(got, "不属于发起调用的进程") ||
		!strings.Contains(got, "browser=1") || !strings.Contains(got, "（自主级别 workspace-shell）不能调用 browser") {
		t.Fatalf("worker impersonating its lead:\n%s", got)
	}
	var self struct {
		Run, Terminal, Mode string
	}
	selfOut := inAgent(quoted + " agent fork --json --cli FakeClaude\n")
	if err := json.Unmarshal([]byte(strings.SplitN(selfOut, "\nrc=", 2)[0]), &self); err != nil || self.Mode != "native" || self.Terminal == "" {
		t.Fatalf("argo agent fork --json: %v %s", err, selfOut)
	}
	var selfCard []struct {
		Run  string `json:"run"`
		Fork *struct {
			Run string `json:"run"`
		} `json:"fork"`
	}
	e.api(http.MethodGet, "/api/agents?ws="+ws.ID, nil, &selfCard)
	found := false
	for _, c := range selfCard {
		found = found || c.Run == self.Run && c.Fork != nil && c.Fork.Run == src.Agent.Run
	}
	if !found {
		t.Fatalf("self fork not listed as a child: %+v", selfCard)
	}

	// The source went on untouched: still alive, same arguments, nothing
	// typed into it, its native record unchanged.
	var now1 term
	if c := e.api(http.MethodGet, "/api/terminals/"+src.ID, nil, &now1); c != http.StatusOK || !now1.Alive {
		t.Fatalf("source terminal: %d %+v", c, now1)
	}
	if read(srcLog+".args") != srcArgs || strings.Contains(srcArgs, "--fork-session") {
		t.Fatal("source arguments changed")
	}
	if s := read(srcLog + ".stdin"); s != "" {
		t.Fatalf("input reached the source: %q", s)
	}
	if sha256.Sum256([]byte(read(transcript))) != sum {
		t.Fatal("source transcript changed")
	}

	// 5. FT36-02: the same CLI with mode handoff is a new session carrying
	// the handoff text, not --resume/--fork-session; mode is checked.
	for _, body := range []map[string]any{{"mode": "bogus"}, {"mode": "native", "cli": "fakecodex"}} {
		if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", body, nil); c != http.StatusBadRequest {
			t.Fatalf("fork %v: %d", body, c)
		}
	}
	var slim forkResult
	if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"cli": "FakeClaude", "mode": "handoff", "prompt": "精简重开"}, &slim); c != http.StatusOK || slim.Fork.Mode != "handoff" {
		t.Fatalf("same-CLI handoff: %d %+v", c, slim)
	}
	slog := filepath.Join(fakes, "fakeclaude-"+slim.Agent.Run)
	in = waitFile(slog+".stdin", "用户的新指令：精简重开")
	if sargs := read(slog + ".args"); strings.Contains(sargs, "--resume") || strings.Contains(sargs, "--fork-session") || manifest(slim.Agent.Run).ForkSourceID != "" {
		t.Fatalf("same-CLI handoff resumed the session: %q", sargs)
	}
	if !strings.Contains(in, "line:\x1b[200~"+handoff.Header) || !strings.Contains(in, "line:把登录超时修好") {
		t.Fatalf("same-CLI handoff input:\n%s", in)
	}

	// 6. FT34-01: once the source's CLI has exited, both kinds of fork still
	// work; the saved transcript remains the read-only reference.
	e.api(http.MethodPost, "/api/terminals/"+src.ID+"/input", map[string]any{"data": "\x04"}, nil)
	deadline := time.Now().Add(15 * time.Second)
	for {
		var st term
		// The CLI hands its terminal back to the shell; the terminal stays
		// alive while the Agent metadata moves to endedAgent.
		if c := e.api(http.MethodGet, "/api/terminals/"+src.ID, nil, &st); c == http.StatusOK && (!st.Alive || st.Agent == nil) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("source CLI did not exit")
		}
		time.Sleep(100 * time.Millisecond)
	}
	var late forkResult
	if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"cli": "fakecodex", "prompt": "接手"}, &late); c != http.StatusOK || late.Fork.Mode != "handoff" {
		t.Fatalf("handoff after exit: %d %+v", c, late)
	}
	in = waitFile(filepath.Join(fakes, "fakecodex-"+late.Agent.Run+".stdin"), "用户的新指令：接手")
	for _, want := range []string{transcript, "不要修改、删除或恢复原会话", "line:把登录超时修好", "line:- src/main.go"} {
		if !strings.Contains(in, want) {
			t.Fatalf("handoff after exit lacks %q:\n%s", want, in)
		}
	}
	if strings.Contains(in, "SOURCE-SCREEN-MARK") || strings.Contains(in, "## 终端最后") {
		t.Fatalf("saved transcript duplicated terminal output: %s", in)
	}
	var lateNative forkResult
	if c := e.api(http.MethodPost, "/api/agents/"+src.Agent.Run+"/fork", map[string]any{"cli": "FakeKiro"}, &lateNative); c != http.StatusOK || lateNative.Fork.Mode != "native" {
		t.Fatalf("native fork after exit: %d %+v", c, lateNative)
	}
	waitFile(filepath.Join(fakes, "fakekiro-"+lateNative.Agent.Run+".args"), "--resume\n"+sid+"\n--fork-session")

	// 7. A history session forks onto another CLI: the handoff text comes
	// from its transcript, there is no terminal behind it.
	var fromSession term
	if c := e.api(http.MethodPost, "/api/sessions/"+sid+"/fork", map[string]any{"ws": ws.ID, "engine": "claude", "profile": "fakecodex", "prompt": "从历史接着做"}, &fromSession); c != http.StatusOK || fromSession.Agent == nil {
		t.Fatalf("session handoff: %d", c)
	}
	in = waitFile(filepath.Join(fakes, "fakecodex-"+fromSession.Agent.Run+".stdin"), "用户的新指令：从历史接着做")
	for _, want := range []string{"line:\x1b[200~" + handoff.Header, "line:## 任务\nline:把登录超时修好", "line:【Agent】\nline:已定位到重试逻辑，改了 main.go", "line:- src/main.go", transcript, "只在缺少细节时按需读取原会话"} {
		if !strings.Contains(in, want) {
			t.Fatalf("session handoff lacks %q:\n%s", want, in)
		}
	}
	// BG39-01: a handoff fork starts a new session; it never resumes the
	// source (codex would get the Claude id, claude would write into the
	// source transcript).
	sessionHandoffIsNew := func(run, name string) {
		t.Helper()
		fm := manifest(run)
		args := waitFile(filepath.Join(fakes, name+"-"+run+".args"), "\n")
		if fm.Resume || fm.Transcript != "" || fm.ForkSourceID != "" || fm.RootSessionID == sid || strings.Contains(args, sid) || strings.Contains(args, "resume") {
			t.Fatalf("session handoff resumed the source: manifest %+v args %q", fm, args)
		}
	}
	if fm := manifest(fromSession.Agent.Run); fm.Profile.Engine != "codex" {
		t.Fatalf("session handoff manifest: %+v", fm)
	}
	sessionHandoffIsNew(fromSession.Agent.Run, "fakecodex")
	var sameCLI term
	if c := e.api(http.MethodPost, "/api/sessions/"+sid+"/fork", map[string]any{"ws": ws.ID, "engine": "claude", "profile": "FakeKiro", "mode": "handoff", "prompt": "同 CLI 精简"}, &sameCLI); c != http.StatusOK || sameCLI.Agent == nil {
		t.Fatalf("same-CLI session handoff: %d", c)
	}
	waitFile(filepath.Join(fakes, "fakekiro-"+sameCLI.Agent.Run+".stdin"), "用户的新指令：同 CLI 精简")
	sessionHandoffIsNew(sameCLI.Agent.Run, "fakekiro")
	if sha256.Sum256([]byte(read(transcript))) != sum {
		t.Fatal("source transcript changed by the session handoff")
	}
}
