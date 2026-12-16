package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/automation"
	"loom/internal/testisolate"
)

// v1.25 #10 through the real binary: a coder task's Stop dispatches a readonly
// reviewer task on another CLI, whose findings become local line comments.
// `task send` continuations share the first task's two rounds. codex (coder)
// and claude (reviewer) on PATH are fakes; no real agent CLI runs.

const xrCoder = `#!/bin/sh
REC=__REC__
n=$(ls "$REC" | grep -c '^codex-args-')
printf '%s\n' "$@" > "$REC/codex-args-$n"
cat >/dev/null
out=""; dir=""; prev=""
for a in "$@"; do case "$prev" in -o) out="$a";; -C) dir="$a";; esac; prev="$a"; done
[ -n "$dir" ] || dir=$PWD
printf 'func F%s() {}\n' "$n" >> "$dir/calc.go"
cat "$REC/coder-output" > "$out"
echo '{"type":"thread.started","thread_id":"th-coder"}'
echo "{\"type\":\"item.completed\",\"item\":{\"type\":\"file_change\",\"status\":\"completed\",\"changes\":[{\"path\":\"$dir/calc.go\",\"kind\":\"update\"}]}}"
cat "$REC/coder-events"
`

const xrReviewer = `#!/bin/sh
REC=__REC__
sid=""; prev=""
for a in "$@"; do case "$prev" in --session-id|--resume) sid="$a";; esac; prev="$a"; done
case " $* " in
  *" --print "*) ;;
  *)
    # A real lead reports a turn for each pasted review. Echo alone leaves
    # the next review correctly waiting for the first turn to finish.
    hook() { printf '{"hook_event_name":"%s","session_id":"%s","cwd":"%s"}' "$1" "$sid" "$PWD" | "$LOOMD" hook; }
    while IFS= read -r line; do
      printf '%s\n' "$line" >> "$REC/lead-input"
      case "$line" in *'[201~'*) hook UserPromptSubmit; hook Stop;; esac
    done
    exit 0
    ;;
esac
n=$(ls "$REC" | grep -c '^claude-args-')
printf '%s\n' "$@" > "$REC/claude-args-$n"
cat > "$REC/claude-stdin-$n"
sed "s/__SID__/$sid/g" "$REC/reviewer-events"
`

func TestE2ECrossReviewWritesFindingsAndCapsTaskChains(t *testing.T) {
	e := newE2E(t)
	bin, rec := filepath.Join(e.base, "bin"), filepath.Join(e.base, "rec")
	os.MkdirAll(rec, 0700)
	result := e2eTaskFrame("result", map[string]any{"report": e2eTaskReport()})
	findings := "审阅完成\n\n```json\n" + `{"findings":[{"path":"calc.go","side":"new","startLine":3,"endLine":3,"severity":"P1","body":"F 没有测试"}]}` + "\n```"
	for name, body := range map[string]string{
		"coder-output": result,
		"coder-events": teamLines(t, map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "id": "final", "text": result}}, map[string]any{"type": "turn.completed"}),
		"reviewer-events": teamLines(t,
			map[string]any{"type": "system", "subtype": "init", "session_id": "__SID__", "model": "fake"},
			map[string]any{"type": "assistant", "session_id": "__SID__", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": findings}, map[string]any{"type": "text", "text": result}}}},
			map[string]any{"type": "result", "session_id": "__SID__", "is_error": false, "result": result}),
	} {
		if err := os.WriteFile(filepath.Join(rec, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"codex": xrCoder, "claude": e.fakeCLI(xrReviewer)} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(strings.ReplaceAll(body, "__REC__", rec)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Parallel()
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		var ps []struct {
			Name string `json:"name"`
		}
		e.api(http.MethodGet, "/api/agents/profiles", nil, &ps)
		if len(ps) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("profiles: %+v", ps)
		}
	}
	// Two named models share the same command. Auto-review must preserve the
	// role's selected profile instead of dispatching by ambiguous "claude".
	config := `{"gateway":{"listen":"127.0.0.1:0"},"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"Small review","command":"claude","engine":"claude","args":["--model","small"]},{"name":"Complex review","command":"claude","engine":"claude","args":["--model","complex"]}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	table := []map[string]string{
		{"name": "coder", "cli": "Codex", "autonomy": "full", "desc": "写"},
		{"name": "reviewer", "cli": "Complex review", "autonomy": "readonly", "desc": "审"},
	}
	if c := e.api(http.MethodPut, "/api/roles", map[string]any{"roles": table}, nil); c != http.StatusOK {
		t.Fatal(c)
	}
	var state automation.Status
	if c := e.api(http.MethodPut, "/api/automation/settings", map[string]bool{"crossReview": true}, &state); c != http.StatusOK || !state.CrossReview {
		t.Fatalf("enable: %d %+v", c, state)
	}

	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	for _, args := range [][]string{{"init", "-q", "-b", "feature"}, {"add", "calc.go"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init"}} {
		if args[0] == "add" {
			os.WriteFile(filepath.Join(proj, "calc.go"), []byte("package calc\n\n"), 0644)
		}
		if out, err := exec.Command("git", append([]string{"-C", proj}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	var ws struct {
		ID string `json:"id"`
	}
	e.project("xr", []string{proj}, &ws)
	var lead term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Complex review"}, &lead); c != http.StatusOK || lead.Agent == nil {
		t.Fatalf("lead: %d", c)
	}
	env := []string{"LOOM_RUN_ID=" + lead.Agent.Run}

	reviews := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			out, _ := e.loomdIn(nil, "task", "list")
			if n := strings.Count(out, "交叉审阅"); n == want && !strings.Contains(out, "running") && !strings.Contains(out, "starting") {
				return
			} else if n > want {
				t.Fatalf("%d reviews, want %d:\n%s", n, want, out)
			}
			if time.Now().After(deadline) {
				t.Fatalf("reviews never reached %d:\n%s", want, out)
			}
		}
	}
	out, code := e.loomdIn(env, "task", "start", "--role", "coder", "-w", proj, "加函数")
	if code != 0 {
		t.Fatalf("start: %s", out)
	}
	coder := strings.Fields(out)[0]
	reviews(1)
	// The reviewer ran readonly on the other CLI with the mutation requirement.
	args, _ := os.ReadFile(filepath.Join(rec, "claude-args-0"))
	stdin, _ := os.ReadFile(filepath.Join(rec, "claude-stdin-0"))
	if !strings.Contains(string(args), "dontAsk") || !strings.Contains(string(args), "complex") || strings.Contains(string(args), "small") || strings.Contains(string(args), "bypassPermissions") || !strings.Contains(string(stdin), "变异验证") || !strings.Contains(string(stdin), "+func F0() {}") {
		t.Fatalf("reviewer args/prompt: %s\n%s", args, stdin)
	}
	var notes []struct {
		ID        string `json:"id"`
		Path      string `json:"path"`
		StartLine int    `json:"startLine"`
		Unread    bool   `json:"unread"`
		Messages  []struct {
			Author string `json:"author"`
			Body   string `json:"body"`
		} `json:"messages"`
	}
	q := "/api/review/notes?ws=" + url.QueryEscape(ws.ID) + "&repo=" + url.QueryEscape(proj)
	// The notes follow the reviewer task's end.
	for i := 0; i < 50 && len(notes) == 0; i++ {
		time.Sleep(100 * time.Millisecond)
		e.api(http.MethodGet, q, nil, &notes)
	}
	if c := e.api(http.MethodGet, q, nil, &notes); c != http.StatusOK || len(notes) != 1 || notes[0].Path != "calc.go" || notes[0].StartLine != 3 || !notes[0].Unread || notes[0].Messages[0].Body != "[P1] F 没有测试" || !strings.HasPrefix(notes[0].Messages[0].Author, "agent:t") {
		log, _ := os.ReadFile(filepath.Join(e.base, "state", "loom", "loomd.log"))
		t.Fatalf("notes: %d %+v\n%s", c, notes, log)
	}
	// FT126-03: the round is a record that opens on that note, and its
	// findings go to the lead's queue (the coder is its background task)
	// only when asked, once.
	var round automation.Notice
	for i := 0; i < 50 && round.Review == nil; i++ {
		e.api(http.MethodGet, "/api/automation/settings", nil, &state)
		for _, n := range state.Notices {
			if n.Kind == "review" {
				round = n
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if r := round.Review; r == nil || round.Level != "info" || round.Title != "交叉审阅 1/2：P1×1 · feature" || r.Note != notes[0].ID || r.Run != lead.Agent.Run || r.Member != "task:"+coder || r.Text != "" || r.HandedAt != nil {
		t.Fatalf("round notice: %+v %+v", round, round.Review)
	}
	handOff := func(n automation.Notice, step, want string) {
		t.Helper()
		hand := "/api/automation/notices/" + n.ID + "/handoff"
		if !reviewNoticeDOM(t, e, step) { // no browser here: the same POST the page sends
			var handed automation.Notice
			if c := e.api(http.MethodPost, hand, nil, &handed); c != http.StatusOK || handed.ID != n.ID || handed.Review == nil || handed.Review.HandedAt == nil {
				t.Fatalf("round %d first handoff: %d %+v", n.Review.Round, c, handed)
			}
		}
		t.Logf("round %d duplicate handoff for %s, expecting 409", n.Review.Round, n.ID)
		if c := e.api(http.MethodPost, hand, nil, nil); c != http.StatusConflict {
			t.Fatalf("round %d duplicate handoff: %d", n.Review.Round, c)
		}
		send := "argo task send " + strings.TrimPrefix(n.Review.Member, "task:") + " -t"
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			typed, _ := os.ReadFile(filepath.Join(rec, "lead-input"))
			if strings.Contains(string(typed), want) && strings.Contains(string(typed), send) && strings.Contains(string(typed), "[P1] calc.go:3") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("lead never got %q: %q", want, typed)
			}
		}
	}
	handOff(round, "toast", "交叉审阅意见 1/2")
	// Fixing in continued tasks: round 2, then no more.
	next := coder
	for i := 0; i < 2; i++ {
		out, code = e.loomdIn(nil, "task", "send", next, "-t", fmt.Sprintf("修 %d", i))
		if code != 0 {
			t.Fatalf("send: %s", out)
		}
		next = strings.Fields(out)[0]
		if out, code := e.loomdIn(nil, "task", "wait", next, "--timeout", "30"); code != 0 {
			t.Fatalf("wait: %s", out)
		}
		reviews(2)
		// Round 2 ends with its own record; the next continuation must not
		// change the code before loomd has checked the reviewed revision.
		for deadline := time.Now().Add(20 * time.Second); i == 0 && (round.Review == nil || round.Review.Round != 2); time.Sleep(100 * time.Millisecond) {
			e.api(http.MethodGet, "/api/automation/settings", nil, &state)
			if n := state.Notices[len(state.Notices)-1]; n.Kind == "review" || n.Level == "error" {
				round = n
			}
			if round.Level == "error" || time.Now().After(deadline) {
				t.Fatalf("round 2 record: %+v", state.Notices)
			}
		}
		if r := round.Review; i == 0 && (r.Chain != "task:"+coder || r.Member != "task:"+next || r.HandedAt != nil) {
			t.Fatalf("round 2 before handoff: %+v", r)
		}
	}
	time.Sleep(2 * time.Second)
	reviews(2)
	if out, _ := e.loomdIn(nil, "task", "list"); !strings.Contains(out, "交叉审阅 2/2") {
		t.Fatalf("second round label: %s", out)
	}
	handOff(round, "records", "交叉审阅意见 2/2")
}

// reviewNoticeDOM runs one step of web/dev/review-notice-dom.mjs against this
// daemon; false when node or headless Chromium is not installed.
func reviewNoticeDOM(t *testing.T, e *e2e, step string) bool {
	t.Helper()
	node, err := exec.LookPath("node")
	chrome := os.Getenv("LOOM_CHROME")
	if chrome == "" {
		home, _ := os.UserHomeDir()
		chrome = filepath.Join(home, ".cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell")
	}
	if _, statErr := os.Stat(chrome); err != nil || statErr != nil {
		t.Logf("review notice DOM step %s skipped: no node or headless Chromium", step)
		return false
	}
	script, _ := filepath.Abs(filepath.Join("..", "..", "web", "dev", "review-notice-dom.mjs"))
	cmd := exec.Command(node, script, "--base", fmt.Sprintf("http://127.0.0.1:%d", e.port()), "--token", e.token, "--step", step, "--shots", filepath.Join(t.TempDir(), "review-notice"))
	cmd.Env = append(os.Environ(), "LOOM_CHROME="+chrome)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "REVIEW_NOTICE_DOM_OK") {
		t.Fatalf("review notice DOM step %s: %v\n%s", step, err, out)
	}
	t.Logf("review notice DOM step %s:\n%s", step, out)
	return true
}
