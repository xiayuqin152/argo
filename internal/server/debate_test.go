package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/debate"
	"loom/internal/events"
	"loom/internal/usagestats"
)

// debateFakeCLI is a Claude-shaped CLI that does no thinking: it draws the
// composer the way Claude Code does (the prompt and the typed text after it; a
// paste shows as a placeholder on the prompt row) and appends every message
// submitted to it (a bracketed paste and Enter, or typed text and Enter) to its
// inbox file, records separated by RS. The test plays the model by writing the
// native transcript the way the real CLI would.
const debateFakeCLI = `#!/bin/bash
inbox=${DEBATE_INBOX:-$HOME/inbox-${LOOM_RUN_ID:-hand}}
[ -n "$HAND_TRANSCRIPT" ] && exec 3>>"$HAND_TRANSCRIPT"
stty raw -echo
draw() { printf '\033[2J\033[HPSREADY\r\n❯ '; }
draw
draft=; paste=0; chunk=
while IFS= read -r -n 1 -d '' ch; do
  case "$ch" in
    $'\033')
      seq=
      while IFS= read -r -n 1 -d '' c; do
        seq+=$c
        case "$c" in [a-zA-Z~]) break;; esac
      done
      case "$seq" in
        '[200~') paste=1; chunk=;;
        '[201~') paste=0; printf '[Pasted text #1 +%d lines]' "$(printf '%s' "$chunk" | tr -cd '\n' | wc -c)";;
      esac
      ;;
    $'\r'|$'\n')
      if [ "$paste" = 1 ]; then
        draft+=$'\n'; chunk+=$'\n'
      else
        printf '%s\036' "$draft" >> "$inbox"
        draft=; draw
      fi
      ;;
    $'\025') draft=; draw ;;
    *)
      draft+=$ch
      if [ "$paste" = 1 ]; then chunk+=$ch; else printf '%s' "$ch"; fi
      ;;
  esac
done
`

// debateFake is one side of a debate as the test sees it: what the CLI was
// sent, and the native transcript it writes.
type debateFake struct {
	t          *testing.T
	cwd        string
	sid        string
	transcript string
	inbox      string
	n          int // assistant messages written, for unique native ids
}

func newDebateFake(t *testing.T, home, cwd, sid, inbox string) *debateFake {
	return &debateFake{t: t, cwd: cwd, sid: sid, inbox: inbox,
		transcript: filepath.Join(home, ".claude", "projects", providers.ClaudeProjectPath(cwd), sid+".jsonl")}
}

// received is every message the CLI was sent so far.
func (f *debateFake) received() []string {
	b, _ := os.ReadFile(f.inbox)
	parts := strings.Split(string(b), "\x1e")
	if len(parts) > 0 {
		parts = parts[:len(parts)-1]
	}
	var out []string
	for _, m := range parts {
		if m != "" {
			out = append(out, m)
		}
	}
	return out
}

// waitMessage returns the n-th (1-based) message once it arrived.
func (f *debateFake) waitMessage(n int) string {
	f.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if got := f.received(); len(got) >= n {
			return got[n-1]
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("CLI %s got %d messages, want %d: %q", f.inbox, len(f.received()), n, f.received())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// quiet fails when more than n messages arrived within a short wait.
func (f *debateFake) quiet(n int, wait time.Duration) {
	f.t.Helper()
	time.Sleep(wait)
	if got := f.received(); len(got) != n {
		f.t.Fatalf("CLI %s got %d messages, want exactly %d: %q", f.inbox, len(got), n, got)
	}
}

func (f *debateFake) append(lines ...map[string]any) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(f.transcript), 0o755); err != nil {
		f.t.Fatal(err)
	}
	w, err := os.OpenFile(f.transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	defer w.Close()
	for _, l := range lines {
		if err := json.NewEncoder(w).Encode(l); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *debateFake) userRecord(text string) map[string]any {
	return map[string]any{"type": "user", "uuid": fmt.Sprintf("u-%s-%d", f.sid[:4], time.Now().UnixNano()), "sessionId": f.sid, "cwd": f.cwd,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": text}}
}

func (f *debateFake) answerRecord(text string, out int) map[string]any {
	f.n++
	return map[string]any{"type": "assistant", "uuid": fmt.Sprintf("a-%s-%d", f.sid[:4], f.n), "sessionId": f.sid, "cwd": f.cwd,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"id": fmt.Sprintf("m-%s-%d", f.sid[:4], f.n), "role": "assistant", "model": "claude-sonnet-4-5", "stop_reason": "end_turn",
			"content": []any{map[string]any{"type": "text", "text": text}},
			"usage":   map[string]any{"input_tokens": 10, "output_tokens": out, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0}}}
}

// turn records one finished turn: what the CLI was sent and what it answered.
func (f *debateFake) turn(user, answer string) { f.turnTokens(user, answer, 5) }

func (f *debateFake) turnTokens(user, answer string, out int) {
	f.t.Helper()
	f.append(f.userRecord(user), f.answerRecord(answer, out))
}

// start records a turn that is still running (no answer yet).
func (f *debateFake) start(user string) {
	f.t.Helper()
	f.append(f.userRecord(user))
}

// finish records the answer of the turn started with start.
func (f *debateFake) finish(answer string) {
	f.t.Helper()
	f.append(f.answerRecord(answer, 5))
}

// debateEnv is a server whose debate engine runs fast, with the Fake CC
// profile as an Agent CLI that does nothing but record what it is sent.
func debateEnv(t *testing.T) *env {
	t.Helper()
	e := newEnvWith(t, Timing{DebateEvery: 20 * time.Millisecond, DebateTokens: 20 * time.Millisecond, LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), debateFakeCLI)
	svc, err := usagestats.New(usagestats.Options{StateFile: filepath.Join(e.home, "usage-state.json"), ConfigFile: filepath.Join(e.home, "usage-config.json"), Homes: []usagestats.Home{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	e.s.SessionUsage = svc.UsageOfFiles
	e.s.StartDebates()
	return e
}

// managedSide starts a Fake CC run and returns its terminal, manifest and fake.
func (e *env) managedSide(ws, cwd string) (terminalView, model.Manifest, *debateFake) {
	e.t.Helper()
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": cwd, "profile": "Fake CC"}, &term)
	m, err := store.Manifest(term.Agent.Run)
	if err != nil {
		e.t.Fatal(err)
	}
	waitScreen(e.t, e, term.ID, "PSREADY")
	return term, m, newDebateFake(e.t, e.home, cwd, m.RootSessionID, filepath.Join(e.home, "inbox-"+m.ID))
}

// handSide starts the fake as a hand-typed `claude` in a plain Argo terminal.
func (e *env) handSide(ws, cwd string) (terminalView, *debateFake) {
	e.t.Helper()
	const sid = "21111111-2222-4333-8444-555555555555"
	bin := filepath.Join(e.home, "bin")
	writeExec(e.t, filepath.Join(bin, "claude"), debateFakeCLI)
	f := newDebateFake(e.t, e.home, cwd, sid, filepath.Join(e.home, "inbox-hand"))
	write(e.t, f.transcript, "")
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": cwd}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "HAND_TRANSCRIPT=" + f.transcript + " " + filepath.Join(bin, "claude") + "\n"}, nil)
	waitScreen(e.t, e, term.ID, "PSREADY")
	return term, f
}

func (e *env) debatePath(ws, id string) string {
	return "/api/workspaces/" + ws + "/review-debates/" + id
}

type debateItem struct {
	Item debateView `json:"item"`
}

func (e *env) debate(ws, id string) debateView {
	e.t.Helper()
	var v debateItem
	e.api(http.MethodGet, e.debatePath(ws, id), nil, &v)
	return v.Item
}

// waitDebate polls until ok accepts the debate.
func (e *env) waitDebate(ws, id string, ok func(debateView) bool) debateView {
	e.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		v := e.debate(ws, id)
		if ok(v) {
			return v
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("debate never matched: status %s round %d turn %s held %q notice %q log %+v", v.Status, v.Round, v.Turn, v.Held, v.Notice, v.Log)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *env) startDebate(ws string, body map[string]any) debateView {
	e.t.Helper()
	var v debateItem
	e.api(http.MethodPost, "/api/workspaces/"+ws+"/review-debates", body, &v)
	return v.Item
}

// confirmDebate confirms the brief and returns the reviewer's fake.
func (e *env) confirmDebate(ws, id string) *debateFake {
	e.t.Helper()
	var v debateItem
	e.api(http.MethodPost, e.debatePath(ws, id)+"/confirm", map[string]any{}, &v)
	run := v.Item.Reviewer.Run
	if run == "" {
		e.t.Fatalf("no reviewer run after confirm: %+v", v.Item.Reviewer)
	}
	m, err := store.Manifest(run)
	if err != nil {
		e.t.Fatal(err)
	}
	waitScreen(e.t, e, v.Item.Reviewer.Terminal, "PSREADY")
	return newDebateFake(e.t, e.home, v.Item.Reviewer.CWD, m.RootSessionID, filepath.Join(e.home, "inbox-"+m.ID))
}

func contains(t *testing.T, what, text string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(text, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, text)
		}
	}
}

const (
	debateBrief = "需求：给 /api/x 加限流。\n已确认：限流 100/min（用户原话：「先按 100 每分钟」）。\n取舍：不做分布式限流。\n范围：rate.go。"
	reviewRound = "[F1][阻塞] rate.go:42 计数器没有加锁，并发下会超限。\n[F2][建议] 变量名 cnt 可以更清楚。"
)

// The whole relay on managed runs: the brief is written by the author and
// confirmed by the user before the reviewer exists; then answers are relayed
// with their round prefix until the reviewer concludes.
func TestDebateRelayManagedAuthor(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	author, am, af := e.managedSide(ws, a)
	af.turn("实现限流", "已实现，改了 rate.go")

	v := e.startDebate(ws, map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "Fake CC"})
	if v.Status != debate.StatusBriefing || v.Reviewer.Run != "" || v.Author.Run != am.ID || v.Config != debate.DefaultConfig() {
		t.Fatalf("started: %+v", v)
	}
	id := v.ID

	// The author is asked for the brief first; no reviewer exists yet.
	contains(t, "brief request", af.waitMessage(1), "【对抗审阅 · 简报请求】(#"+id+"/1)", "决定")
	af.turn(af.received()[0], debateBrief)
	v = e.waitDebate(ws, id, func(v debateView) bool { return v.Status == debate.StatusBriefReady })
	if v.Brief != debateBrief || v.BriefBy != "author" {
		t.Fatalf("brief = %q by %q", v.Brief, v.BriefBy)
	}
	var terms []terminalView
	e.api(http.MethodGet, "/api/terminals", nil, &terms)
	if len(terms) != 1 || terms[0].ID != author.ID {
		t.Fatalf("a reviewer exists before the brief was confirmed: %d terminals", len(terms))
	}

	// The user edits and confirms; the reviewer starts and gets the first message.
	edited := debateBrief + "\n（用户补充：不改动数据库。）"
	e.api(http.MethodPut, e.debatePath(ws, id)+"/brief", map[string]any{"brief": edited}, nil)
	rf := e.confirmDebate(ws, id)
	first := rf.waitMessage(1)
	contains(t, "reviewer first message", first, "【对抗审阅 第 1 轮 · 审阅任务】(#"+id+"/2)", "只读", "<brief>", "用户补充：不改动数据库", "[F3][风险]", "【审阅结论】无阻塞问题")
	if cur := e.debate(ws, id); cur.Status != debate.StatusRunning || cur.Round != 1 || !cur.Reviewer.ReadOnly {
		t.Fatalf("running: %+v", cur)
	}

	// Round 1: reviewer → author.
	rf.turn(first, reviewRound)
	toAuthor := af.waitMessage(2)
	contains(t, "relay to author", toAuthor, "【对抗审阅 第 1 轮 · 来自审阅方】(#"+id+"/3)", "[F1][阻塞] rate.go:42", "[F#][接受]")
	if strings.Contains(toAuthor, "<brief>") {
		t.Fatalf("the brief is sent once: %s", toAuthor)
	}
	af.turn(toAuthor, "[F1][接受] 已改：rate.go 加了互斥锁。")
	toReviewer := rf.waitMessage(2)
	contains(t, "relay to reviewer", toReviewer, "【对抗审阅 第 1 轮 · 来自作者】(#"+id+"/4)", "[F1][接受] 已改")

	// Round 2: the reviewer finds nothing blocking and concludes.
	rf.turn(toReviewer, "[F1][撤回] 已修复。\n【审阅结论】无阻塞问题")
	done := e.waitDebate(ws, id, func(v debateView) bool { return v.Status == debate.StatusStopped })
	if done.Stop == nil || done.Stop.Reason != debate.StopConclusion {
		t.Fatalf("stop = %+v", done.Stop)
	}
	if len(done.Disputes) != 2 || done.Summary.Withdrawn == nil || len(done.Summary.Advice) != 1 {
		t.Fatalf("summary: %+v", done.Summary)
	}
	// F2 was already seen by the author, so there is nothing to say once more.
	af.quiet(2, 200*time.Millisecond)
}

// debateRun is a debate on a managed author whose brief the user pasted, so
// the first message the author gets is the first relay.
type debateRun struct {
	t      *testing.T
	e      *env
	ws, id string
	af, rf *debateFake
	an, rn int // messages of each side already answered
}

func (e *env) newDebateRun(extra map[string]any) *debateRun {
	e.t.Helper()
	a, _ := e.repos()
	ws := e.workspace(a)
	_, am, af := e.managedSide(ws, a)
	af.turn("实现限流", "已实现，改了 rate.go")
	body := map[string]any{"author": map[string]any{"run": am.ID}, "reviewer": "Fake CC", "brief": debateBrief}
	for k, v := range extra {
		body[k] = v
	}
	v := e.startDebate(ws, body)
	if v.Status != debate.StatusBriefReady {
		e.t.Fatalf("pasted brief: status %s", v.Status)
	}
	r := &debateRun{t: e.t, e: e, ws: ws, id: v.ID, af: af}
	r.rf = e.confirmDebate(ws, v.ID)
	return r
}

// reviewer answers the reviewer's next message and returns that message.
func (r *debateRun) reviewer(answer string) string {
	r.t.Helper()
	r.rn++
	msg := r.rf.waitMessage(r.rn)
	r.rf.turn(msg, answer)
	return msg
}

func (r *debateRun) author(answer string) string {
	r.t.Helper()
	r.an++
	msg := r.af.waitMessage(r.an)
	r.af.turn(msg, answer)
	return msg
}

func (r *debateRun) waitStopped() debateView {
	r.t.Helper()
	return r.e.waitDebate(r.ws, r.id, func(v debateView) bool { return v.Status == debate.StatusStopped })
}

func (r *debateRun) view() debateView { return r.e.debate(r.ws, r.id) }

// No message goes out after the debate stopped.
func (r *debateRun) settled(reviewerMsgs, authorMsgs int) {
	r.t.Helper()
	time.Sleep(250 * time.Millisecond)
	if got := len(r.rf.received()); got != reviewerMsgs {
		r.t.Fatalf("reviewer got %d messages, want %d: %q", got, reviewerMsgs, r.rf.received())
	}
	if got := len(r.af.received()); got != authorMsgs {
		r.t.Fatalf("author got %d messages, want %d: %q", got, authorMsgs, r.af.received())
	}
}

// maxRounds is one stop condition on its own: the reviewer never runs out of
// new issues and never concludes.
func TestDebateStopsAtMaxRounds(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(map[string]any{"maxRounds": 2})
	if c := r.view().Config; c.MaxRounds != 2 || c.QuietRounds != 1 || c.ArgueSuggestions || c.TokenBudget != 0 {
		t.Fatalf("config %+v", c)
	}
	r.reviewer("[F1][阻塞] rate.go:42 没加锁")
	r.author("[F1][反驳] 单线程调用，见 main.go:7")
	r.reviewer("[F1][坚持] main.go:9 起了 goroutine\n[F2][阻塞] rate.go:60 溢出")
	r.author("[F1][接受] 已改：加锁。\n[F2][反驳] 不会溢出")
	v := r.waitStopped()
	if v.Stop.Reason != debate.StopMaxRounds || v.Round != 2 {
		t.Fatalf("stop %+v round %d", v.Stop, v.Round)
	}
	if len(v.Summary.Disputed) != 1 || v.Summary.Disputed[0].ID != "F2" || len(v.Summary.Accepted) != 1 || v.Summary.Accepted[0].ID != "F1" {
		t.Fatalf("summary %+v", v.Summary)
	}
	r.settled(2, 2) // no third round
}

// quietRounds on its own, at two values: one round without a new issue stops
// by default; configured to two it takes a second quiet round.
func TestDebateStopsAfterQuietRounds(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(nil)
	r.reviewer("[F1][阻塞] rate.go:42 没加锁")
	r.author("[F1][接受] 已改：加锁")
	r.reviewer("[F1][撤回] 已修复") // nothing new: one quiet round ends it
	v := r.waitStopped()
	if v.Stop.Reason != debate.StopQuiet || v.Round != 2 {
		t.Fatalf("stop %+v round %d", v.Stop, v.Round)
	}
	r.settled(2, 1)

	e2 := debateEnv(t)
	r2 := e2.newDebateRun(map[string]any{"quietRounds": 2, "maxRounds": 6})
	r2.reviewer("[F1][阻塞] rate.go:42 没加锁")
	r2.author("[F1][接受] 已改：加锁")
	r2.reviewer("[F1][撤回] 已修复") // quiet 1 of 2: the debate goes on
	r2.author("没有别的了。")
	r2.reviewer("[F1][撤回] 同上") // quiet 2 of 2
	v = r2.waitStopped()
	if v.Stop.Reason != debate.StopQuiet || v.Round != 3 {
		t.Fatalf("two quiet rounds: stop %+v round %d", v.Stop, v.Round)
	}
}

// argueSuggestions on its own: a new suggestion counts as an issue only when
// the setting is on; otherwise it is advice, listed and sent once.
func TestDebateSuggestionsOnlyArguedWhenAsked(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, argue := range []bool{false, true} {
		t.Run(fmt.Sprint("argue=", argue), func(t *testing.T) {
			e := debateEnv(t)
			r := e.newDebateRun(map[string]any{"argueSuggestions": argue, "maxRounds": 6})
			r.reviewer("[F1][阻塞] rate.go:42 没加锁")
			r.author("[F1][接受] 已改：加锁")
			r.reviewer("[F1][撤回] 已修复\n[F2][建议] 变量名 cnt 可以更清楚")
			if !argue {
				v := r.waitStopped()
				if v.Stop.Reason != debate.StopQuiet || len(v.Summary.Advice) != 1 {
					t.Fatalf("stop %+v summary %+v", v.Stop, v.Summary)
				}
				// The suggestion goes to the author once, as the closing message.
				contains(t, "closing", r.af.waitMessage(2), "终局，无需回复", "[F2][建议]")
				r.settled(2, 2)
				return
			}
			contains(t, "second relay", r.af.waitMessage(2), "第 2 轮 · 来自审阅方", "[F2][建议]", "建议类也逐条回复")
			if v := r.view(); v.Status != debate.StatusRunning {
				t.Fatalf("argued suggestion stopped the debate: %+v", v.Stop)
			}
		})
	}
}

// tokenBudget on its own: both sides' native usage since the debate began.
func TestDebateStopsAtTokenBudget(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(map[string]any{"maxRounds": 6, "tokenBudget": 1500})
	r.rf.turnTokens(r.reviewerMsg(), "[F1][阻塞] rate.go:42 没加锁", 900)
	r.af.waitMessage(1)
	if v := r.view(); v.Status != debate.StatusRunning {
		t.Fatalf("stopped under budget: %+v", v.Stop)
	}
	r.an++
	r.af.turnTokens(r.af.waitMessage(1), "[F1][接受] 已改：加锁", 900)
	v := r.waitStopped()
	if v.Stop.Reason != debate.StopTokenBudget || v.TokensTotal < 1500 {
		t.Fatalf("stop %+v tokens %d", v.Stop, v.TokensTotal)
	}
	// The relay the budget stopped is never written.
	r.settled(1, 1)
}

func (r *debateRun) reviewerMsg() string {
	r.t.Helper()
	r.rn++
	return r.rf.waitMessage(r.rn)
}

// The user's own 「结束并汇总」 stops the relay at once.
func TestDebateUserStopsAndSummarises(t *testing.T) {
	if isolate(t) {
		return
	}
	e := debateEnv(t)
	r := e.newDebateRun(map[string]any{"maxRounds": 6})
	r.reviewer("[F1][阻塞] rate.go:42 没加锁")
	r.af.waitMessage(1) // the author got it and is working on it
	var v debateItem
	e.api(http.MethodPost, e.debatePath(r.ws, r.id)+"/stop", map[string]any{}, &v)
	if v.Item.Status != debate.StatusStopped || v.Item.Stop.Reason != debate.StopUser || len(v.Item.Summary.Disputed) != 1 {
		t.Fatalf("stopped: %+v", v.Item)
	}
	r.af.turn(r.af.received()[0], "[F1][接受] 已改：加锁") // the author answers after the stop
	r.settled(1, 1)                                 // and nothing is relayed
}

type recordDebateSink struct {
	mu     sync.Mutex
	frames []debateView
}

func (s *recordDebateSink) Send(data []byte) bool {
	var v debateView
	if json.Unmarshal(data, &v) != nil {
		return true
	}
	s.mu.Lock()
	s.frames = append(s.frames, v)
	s.mu.Unlock()
	return true
}

func (s *recordDebateSink) End(string, string) {}

func TestDebateFeedOpenPublishOrderingAndResourceCleanup(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Server{ctx: ctx, cancel: cancel}
	hub, err := newDebateHub(s)
	if err != nil {
		t.Fatal(err)
	}
	defer hub.close()

	// Create one running debate.
	created, err := hub.store.Create(debate.Debate{
		WS:     "ws-1",
		Status: debate.StatusRunning,
		Round:  1,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Record token measurement and missing-side grace timestamp.
	hub.mu.Lock()
	hub.tokens[created.ID] = time.Now()
	hub.gone[created.ID+"/author"] = time.Now()
	hub.mu.Unlock()

	// Concurrently open subscribers while advancing monotonic round numbers and finally stopping.
	const totalRounds = 40
	var sinks []*recordDebateSink
	var subs []events.Subscription
	var subMu sync.Mutex
	var openWG sync.WaitGroup

	for range 12 {
		openWG.Add(1)
		go func() {
			defer openWG.Done()
			for range 5 {
				sink := &recordDebateSink{}
				sub, oerr := (debateFeed{hub: hub}).Open(events.Request{}, sink)
				if oerr != nil {
					t.Errorf("debateFeed.Open: %v", oerr)
					return
				}
				subMu.Lock()
				sinks = append(sinks, sink)
				subs = append(subs, sub)
				subMu.Unlock()
				time.Sleep(time.Millisecond)
			}
		}()
	}

	for round := 2; round <= totalRounds; round++ {
		unlock := hub.lock(created.ID)
		_, uerr := hub.store.Update(created.ID, func(d *debate.Debate) error {
			d.Round = round
			return nil
		})
		unlock()
		if uerr != nil {
			t.Fatal(uerr)
		}
	}
	openWG.Wait()

	// Final terminal transition via finish().
	unlock := hub.lock(created.ID)
	cur, ok := hub.store.Get(created.ID)
	if !ok {
		unlock()
		t.Fatal("debate missing")
	}
	if err := hub.finish(cur, debate.StopUser, "", time.Now()); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()

	// Verify every subscriber observed strictly non-decreasing rounds and received the final stopped state.
	for idx, sink := range sinks {
		sink.mu.Lock()
		frames := append([]debateView(nil), sink.frames...)
		sink.mu.Unlock()
		if len(frames) == 0 {
			t.Fatalf("subscriber %d received 0 frames", idx)
		}
		maxRound := 0
		sawStopped := false
		for _, f := range frames {
			if f.ID != created.ID {
				continue
			}
			if sawStopped && f.Status != debate.StatusStopped {
				t.Fatalf("subscriber %d got stale non-stopped frame %+v after stopped", idx, f)
			}
			if f.Round < maxRound {
				t.Fatalf("subscriber %d got stale round %d after round %d", idx, f.Round, maxRound)
			}
			maxRound = f.Round
			if f.Status == debate.StatusStopped {
				sawStopped = true
			}
		}
		if !sawStopped || maxRound != totalRounds {
			t.Fatalf("subscriber %d missed terminal update: sawStopped=%v maxRound=%d", idx, sawStopped, maxRound)
		}
	}
	for _, sub := range subs {
		sub.Close()
	}

	// Verify h.tokens, h.gone, and h.locks are all cleaned up after terminal transition.
	hub.mu.Lock()
	_, hasToken := hub.tokens[created.ID]
	_, hasGoneAuthor := hub.gone[created.ID+"/author"]
	hub.mu.Unlock()
	if hasToken {
		t.Fatal("h.tokens still held entry for terminal debate")
	}
	if hasGoneAuthor {
		t.Fatal("h.gone still held entry after finish()")
	}
	if hub.locks.has(created.ID) {
		t.Fatal("h.locks leaked entry after unlock")
	}

	// Verify publish does NOT delete h.gone (post-stop OutVerdict grace needs it).
	hub.mu.Lock()
	hub.gone[created.ID+"/reviewer"] = time.Now()
	hub.mu.Unlock()
	hub.publish(debate.Debate{ID: created.ID, Status: debate.StatusStopped})
	hub.mu.Lock()
	_, keptGone := hub.gone[created.ID+"/reviewer"]
	hub.mu.Unlock()
	if !keptGone {
		t.Fatal("publish unexpectedly deleted h.gone needed for post-stop OutVerdict grace")
	}

	// Verify Open on a closed hub returns unavailable error instead of registering sub.
	hub.close()
	if _, err := (debateFeed{hub: hub}).Open(events.Request{}, &recordDebateSink{}); err == nil {
		t.Fatal("Open on closed debateHub succeeded, want error")
	}
}

// B19: A BindPending Codex reviewer whose rollout binds before OutReview is
// delivered must deliver via nativeDeliver with the bound target instead of
// rejecting the pre-bind Target with errWakeOrigin and discarding OutReview.
func TestDebateCodexBindPendingNativeDeliver(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, DebateGrace: time.Nanosecond})
	fakeAgent(t, e)
	svc, err := usagestats.New(usagestats.Options{StateFile: filepath.Join(e.home, "usage-state.json"), ConfigFile: filepath.Join(e.home, "usage-config.json"), Homes: []usagestats.Home{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	e.s.SessionUsage = svc.UsageOfFiles

	var nativeMu sync.Mutex
	var delivered []NativeMessage
	e.s.Native = nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
		nativeMu.Lock()
		delivered = append(delivered, msg)
		nativeMu.Unlock()
		return true, nil
	})

	bin := filepath.Dir(e.s.Exe)
	writeExec(t, filepath.Join(bin, "fakecc"), debateFakeCLI)
	writeExec(t, filepath.Join(bin, "fakecodex"), strings.ReplaceAll(debateFakeCLI, "❯", "›"))
	cfg := map[string]any{"profiles": []map[string]string{
		{"name": "Fake CC", "engine": "claude", "command": "fakecc", "native_home": filepath.Join(e.home, ".claude")},
		{"name": "Fake Codex", "engine": "codex", "command": "fakecodex", "native_home": filepath.Join(e.home, ".codex")},
	}}
	b, _ := json.Marshal(cfg)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(b))

	root, _ := e.repos()
	ws := e.workspace(root)
	_, man, af := e.managedSide(ws, root)
	af.turn("implementation", "done")
	d := e.startDebate(ws, map[string]any{"author": map[string]any{"run": man.ID}, "reviewer": "Fake Codex", "brief": debateBrief})
	e.api(http.MethodPost, e.debatePath(ws, d.ID)+"/confirm", map[string]any{}, nil)

	h := e.s.debates
	cur, ok := h.store.Get(d.ID)
	if !ok || !cur.Reviewer.BindPending || cur.Reviewer.Origin.Valid() {
		t.Fatalf("expected BindPending Codex reviewer with invalid pre-bind origin: %+v", cur.Reviewer)
	}
	// Hold delivery while stepping so OutReview is queued with pre-bind Target
	// and Sent=true BEFORE Codex writes its rollout binding.json.
	sub := &debateSub{hub: h, sink: discardDebateSink{}}
	h.mu.Lock()
	h.subs[sub] = true
	h.mu.Unlock()
	defer sub.Close()
	// Deliver directly via deliverRun + store update (same as h.send) while
	// binding.json already appears before deliverReady runs nativeDeliver.
	out := cur.Pending()
	if out == nil || out.Kind != debate.OutReview {
		t.Fatalf("expected pending OutReview: %+v", cur.Outs)
	}
	// Queue with pre-bind side.Origin (Session=="") via Deliver (what deliverRun does),
	// while a page draft holds immediate delivery so it stays queued until binding.json exists.
	draftJSON, _ := json.Marshal(map[string]any{"drafts": []string{cur.Reviewer.Terminal}})
	sub.Inbound(draftJSON)
	if _, err := e.s.Deliver(cur.Reviewer.Run, out.Text, DeliverOptions{
		ID: debateQueueID(cur.ID, out.Seq), Submit: true, When: "queue", Source: debateSource, Target: &cur.Reviewer.Origin,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Update(d.ID, func(x *debate.Debate) error {
		x.Outs[0].Sent, x.Outs[0].SentAt, x.Outs[0].Text = true, time.Now(), ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Codex initializes and writes binding.json BEFORE OutReview leaves the queue.
	const sid = "81111111-2222-4333-8444-555555555555"
	transcript := filepath.Join(e.home, ".codex", "sessions", "2026", "11", "11", "rollout-b19-"+sid+".jsonl")
	write(t, transcript, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n", sid, root))
	if err := store.Write(cur.Reviewer.Run, "binding.json", providers.Binding{SessionID: sid, Transcript: transcript}); err != nil {
		t.Fatal(err)
	}
	sub.Inbound(json.RawMessage(`{"drafts":[]}`))
	// Deliver ready queue items -> must bind Reviewer.Origin and invoke Native.DeliverNative (not discard).
	terms, err := e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.queue.deliverReady(cur.Reviewer.Run, terms); err != nil {
		t.Fatalf("deliverReady failed for BindPending Codex reviewer: %v", err)
	}
	nativeMu.Lock()
	gotDelivered := append([]NativeMessage(nil), delivered...)
	nativeMu.Unlock()
	if len(gotDelivered) != 1 || gotDelivered[0].Target == nil || gotDelivered[0].Target.Session != sid || !strings.Contains(gotDelivered[0].Text, d.Marker(1)) {
		t.Fatalf("expected 1 native delivery bound to %s, got %+v", sid, gotDelivered)
	}
	bound, _ := h.store.Get(d.ID)
	if bound.Reviewer.BindPending || bound.Reviewer.Origin.Session != sid {
		t.Fatalf("reviewer was not durably bound to %s: %+v", sid, bound.Reviewer)
	}

	// Once bound, switching to a different Codex session must reject a later debate
	// item with errWakeOrigin and never deliver it natively.
	const otherSID = "92222222-2222-4333-8444-555555555555"
	otherTr := filepath.Join(filepath.Dir(transcript), "rollout-b19-other.jsonl")
	write(t, otherTr, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n", otherSID, root))
	if err := store.Write(cur.Reviewer.Run, "binding.json", providers.Binding{SessionID: otherSID, Transcript: otherTr}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Update(d.ID, func(x *debate.Debate) error {
		o := x.Enqueue(debate.RoleReviewer, debate.OutRelay, "round 2", true)
		o.Sent, o.SentAt = true, time.Now()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	bound, _ = h.store.Get(d.ID)
	if _, err := e.s.Deliver(cur.Reviewer.Run, "round 2", DeliverOptions{
		ID: debateQueueID(bound.ID, 2), Submit: true, When: "queue", Source: debateSource, Target: &bound.Reviewer.Origin,
	}); err != nil {
		t.Fatal(err)
	}
	terms, err = e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = e.s.queue.deliverReady(cur.Reviewer.Run, terms)
	nativeMu.Lock()
	afterCount := len(delivered)
	nativeMu.Unlock()
	if afterCount != 1 {
		t.Fatalf("switched session received native delivery: %d deliveries", afterCount)
	}
}

// B21: Debate must remain stoppable (POST /stop) and interruptible (sideGone)
// when an awaiting side's run directory/manifest is missing or its queue.json
// is corrupt.
func TestDebateStopAndSideGoneWhenAwaitingQueueMissingOrCorrupt(t *testing.T) {
	if isolate(t) {
		return
	}
	setup := func(t *testing.T) (*env, string, debateView, *debateHub) {
		t.Helper()
		e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, DebateGrace: time.Nanosecond})
		fakeAgent(t, e)
		e.s.Native = nil
		svc, err := usagestats.New(usagestats.Options{StateFile: filepath.Join(e.home, "usage-state.json"), ConfigFile: filepath.Join(e.home, "usage-config.json"), Homes: []usagestats.Home{}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.Close)
		e.s.SessionUsage = svc.UsageOfFiles
		bin := filepath.Dir(e.s.Exe)
		writeExec(t, filepath.Join(bin, "fakecc"), debateFakeCLI)
		cfg := map[string]any{"profiles": []map[string]string{
			{"name": "Fake CC", "engine": "claude", "command": "fakecc", "native_home": filepath.Join(e.home, ".claude")},
		}}
		b, _ := json.Marshal(cfg)
		write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(b))
		root, _ := e.repos()
		ws := e.workspace(root)
		_, man, af := e.managedSide(ws, root)
		af.turn("impl", "done")
		d := e.startDebate(ws, map[string]any{"author": map[string]any{"run": man.ID}, "reviewer": "Fake CC", "brief": debateBrief})
		e.api(http.MethodPost, e.debatePath(ws, d.ID)+"/confirm", map[string]any{}, nil)
		h := e.s.debates
		h.step(d.ID)
		cur := e.debate(ws, d.ID)
		if cur.Awaiting() == nil {
			t.Fatalf("expected awaiting out after step: %+v", cur)
		}
		return e, ws, cur, h
	}

	t.Run("stop_missing_manifest", func(t *testing.T) {
		e, ws, cur, _ := setup(t)
		runDir, err := store.Dir(cur.Reviewer.Run)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(runDir); err != nil {
			t.Fatal(err)
		}
		e.api(http.MethodPost, e.debatePath(ws, cur.ID)+"/stop", map[string]any{}, nil)
		stopped := e.debate(ws, cur.ID)
		if stopped.Status != debate.StatusStopped || stopped.Stop == nil || stopped.Stop.Reason != debate.StopUser {
			t.Fatalf("debate not stopped with missing manifest: %+v", stopped)
		}
		// Surviving author must no longer be blocked from starting a new debate.
		next := e.startDebate(ws, map[string]any{"author": map[string]any{"run": cur.Author.Run}, "reviewer": "Fake CC", "brief": debateBrief})
		if next.ID == cur.ID {
			t.Fatal("failed to start new debate after stopping")
		}
	})

	t.Run("sideGone_missing_manifest", func(t *testing.T) {
		e, ws, cur, h := setup(t)
		if err := e.s.PTY.Kill(cur.Reviewer.Terminal); err != nil {
			t.Fatal(err)
		}
		runDir, err := store.Dir(cur.Reviewer.Run)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(runDir); err != nil {
			t.Fatal(err)
		}
		// Two steps: first records gone start time; second passes DebateGrace (1ns) -> StatusInterrupted.
		h.step(cur.ID)
		time.Sleep(time.Millisecond)
		h.step(cur.ID)
		got := e.debate(ws, cur.ID)
		if got.Status != debate.StatusInterrupted {
			t.Fatalf("debate stuck instead of StatusInterrupted with missing manifest: status=%s held=%q", got.Status, got.Held)
		}
	})

	t.Run("stop_and_sideGone_corrupt_queue", func(t *testing.T) {
		for _, mode := range []string{"stop", "sideGone"} {
			t.Run(mode, func(t *testing.T) {
				e, ws, cur, h := setup(t)
				runDir, err := store.Dir(cur.Reviewer.Run)
				if err != nil {
					t.Fatal(err)
				}
				// Drop cached queue so queue.get reloads the corrupt queue.json.
				e.s.queue.mu.Lock()
				delete(e.s.queue.runs, cur.Reviewer.Run)
				e.s.queue.mu.Unlock()
				if err := os.WriteFile(filepath.Join(runDir, "queue.json"), []byte("{corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
				if mode == "stop" {
					e.api(http.MethodPost, e.debatePath(ws, cur.ID)+"/stop", map[string]any{}, nil)
					got := e.debate(ws, cur.ID)
					if got.Status != debate.StatusStopped || !strings.Contains(got.Notice, "撤回排队消息失败") {
						t.Fatalf("stop with corrupt queue.json: status=%s notice=%q", got.Status, got.Notice)
					}
				} else {
					if err := e.s.PTY.Kill(cur.Reviewer.Terminal); err != nil {
						t.Fatal(err)
					}
					h.step(cur.ID)
					time.Sleep(time.Millisecond)
					h.step(cur.ID)
					got := e.debate(ws, cur.ID)
					if got.Status != debate.StatusInterrupted || !strings.Contains(got.Notice, "撤回排队消息失败") {
						t.Fatalf("sideGone with corrupt queue.json: status=%s notice=%q held=%q", got.Status, got.Notice, got.Held)
					}
				}
			})
		}
	})
}

type signalBodyReader struct {
	r    io.Reader
	done chan struct{}
	once sync.Once
}

func (s *signalBodyReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err == io.EOF {
		s.once.Do(func() { close(s.done) })
	}
	return n, err
}

// B24: putDebateBrief must reload the debate state under s.debates.lock(d.ID)
// so a concurrent stepMode delivering OutBrief never leaves an orphaned
// OutBrief message stranded in the author's queue, and a concurrent transition
// out of briefing returns 409 without touching the queue.
func TestDebatePutBriefReloadsUnderLockAndDropsQueuedOutBrief(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, DebateGrace: time.Nanosecond})
	fakeAgent(t, e)
	e.s.Native = nil
	svc, err := usagestats.New(usagestats.Options{StateFile: filepath.Join(e.home, "usage-state.json"), ConfigFile: filepath.Join(e.home, "usage-config.json"), Homes: []usagestats.Home{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	e.s.SessionUsage = svc.UsageOfFiles
	bin := filepath.Dir(e.s.Exe)
	writeExec(t, filepath.Join(bin, "fakecc"), debateFakeCLI)
	cfg := map[string]any{"profiles": []map[string]string{
		{"name": "Fake CC", "engine": "claude", "command": "fakecc", "native_home": filepath.Join(e.home, ".claude")},
	}}
	b, _ := json.Marshal(cfg)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(b))

	root, _ := e.repos()
	ws := e.workspace(root)
	_, man, af := e.managedSide(ws, root)
	af.turn("impl", "done")
	// Start debate WITHOUT brief -> StatusBriefing, OutBrief unsent (Awaiting()==nil).
	d := e.startDebate(ws, map[string]any{"author": map[string]any{"run": man.ID}, "reviewer": "Fake CC"})
	h := e.s.debates
	// Hold page draft on author so OutBrief stays queued in author's run queue when sent.
	sub := &debateSub{hub: h, sink: discardDebateSink{}}
	h.mu.Lock()
	h.subs[sub] = true
	h.mu.Unlock()
	defer sub.Close()
	draftJSON, _ := json.Marshal(map[string]any{"drafts": []string{d.Author.Terminal}})
	sub.Inbound(draftJSON)

	// Hold debate lock while putDebateBrief snapshots stale pre-lock d (Sent==false)
	// and blocks on s.debates.lock(d.ID).
	unlock := h.lock(d.ID)
	bodyDone := make(chan struct{})
	req := httptest.NewRequest(http.MethodPut, e.debatePath(ws, d.ID)+"/brief", &signalBodyReader{
		r:    strings.NewReader(`{"brief":"user supplied brief"}`),
		done: bodyDone,
	})
	req.SetPathValue("id", ws)
	req.SetPathValue("debate", d.ID)
	rec := httptest.NewRecorder()
	putDone := make(chan struct{})
	go func() {
		defer close(putDone)
		e.s.putDebateBrief(rec, req)
	}()
	// Wait until putDebateBrief finished s.debateOf + decodeStrict and is waiting on lock(d.ID).
	<-bodyDone
	time.Sleep(15 * time.Millisecond)

	// Simulate stepMode delivering OutBrief into the author's queue under lock(d.ID).
	cur, _ := h.store.Get(d.ID)
	o := cur.Pending()
	if o == nil || o.Kind != debate.OutBrief {
		unlock()
		t.Fatalf("expected pending OutBrief: %+v", cur.Outs)
	}
	if _, err := e.s.Deliver(cur.Author.Run, o.Text, DeliverOptions{
		ID: debateQueueID(cur.ID, o.Seq), Submit: true, When: "queue", Source: debateSource, Target: &cur.Author.Origin,
	}); err != nil {
		unlock()
		t.Fatal(err)
	}
	if _, err := h.store.Update(d.ID, func(x *debate.Debate) error {
		x.Outs[0].Sent, x.Outs[0].SentAt, x.Outs[0].Text = true, time.Now(), ""
		return nil
	}); err != nil {
		unlock()
		t.Fatal(err)
	}
	if got := e.s.queue.count(cur.Author.Run); got != 1 {
		unlock()
		t.Fatalf("fixture: author queue count = %d, want 1", got)
	}

	// Release lock -> putDebateBrief must reload d, see Awaiting()==OutBrief, and drop it.
	unlock()
	<-putDone
	if rec.Code != http.StatusOK {
		t.Fatalf("putDebateBrief returned %d: %s", rec.Code, rec.Body.String())
	}
	if got := e.s.queue.count(cur.Author.Run); got != 0 {
		t.Fatalf("orphaned OutBrief remained in author queue: count=%d", got)
	}
	updated, _ := h.store.Get(d.ID)
	if updated.Status != debate.StatusBriefReady || updated.Brief != "user supplied brief" {
		t.Fatalf("unexpected debate state after putDebateBrief: %+v", updated)
	}

	// Reverse race: putDebateBrief snapshots StatusBriefReady, then debate transitions
	// to StatusRunning while waiting on lock -> must return 409 and NOT drop author queue items.
	unlock2 := h.lock(d.ID)
	bodyDone2 := make(chan struct{})
	req2 := httptest.NewRequest(http.MethodPut, e.debatePath(ws, d.ID)+"/brief", &signalBodyReader{
		r:    strings.NewReader(`{"brief":"late edit"}`),
		done: bodyDone2,
	})
	req2.SetPathValue("id", ws)
	req2.SetPathValue("debate", d.ID)
	rec2 := httptest.NewRecorder()
	putDone2 := make(chan struct{})
	go func() {
		defer close(putDone2)
		e.s.putDebateBrief(rec2, req2)
	}()
	<-bodyDone2
	time.Sleep(15 * time.Millisecond)

	if _, err := h.store.Update(d.ID, func(x *debate.Debate) error {
		x.Status = debate.StatusRunning
		r := x.Enqueue(debate.RoleAuthor, debate.OutRelay, "review round", true)
		r.Sent, r.SentAt = true, time.Now()
		return nil
	}); err != nil {
		unlock2()
		t.Fatal(err)
	}
	cur, _ = h.store.Get(d.ID)
	relay := cur.Awaiting()
	if _, err := e.s.Deliver(cur.Author.Run, cur.Marker(relay.Seq)+" relay", DeliverOptions{
		ID: debateQueueID(cur.ID, relay.Seq), Submit: true, When: "queue", Source: debateSource, Target: &cur.Author.Origin,
	}); err != nil {
		unlock2()
		t.Fatal(err)
	}
	unlock2()
	<-putDone2
	if rec2.Code != http.StatusConflict {
		t.Fatalf("late putDebateBrief returned %d, want 409: %s", rec2.Code, rec2.Body.String())
	}
	if got := e.s.queue.count(cur.Author.Run); got != 1 {
		t.Fatalf("conflicting putDebateBrief mutated author queue: count=%d, want 1", got)
	}
}

// OutClosing queued in the author's run queue while the author cannot drain
// immediately must remain deliverable once the next debateHub.step transitions
// StatusRunning -> StatusStopped via StopConclusion or StopQuiet, while
// non-closing stops (StopUser / StopTokenBudget) must withdraw any queued
// OutClosing from queue.json and reject it in queueHold.
func TestDebateOutClosingQueueHoldAndStopWithdraw(t *testing.T) {
	if isolate(t) {
		return
	}

	setupClosingQueued := func(t *testing.T, reason string, extra map[string]any) (*env, string, debate.Debate, int, *debateFake, *debateFake, *debateHub) {
		t.Helper()
		e := newEnvWith(t, Timing{
			LoadEvery:    time.Millisecond,
			PollEvery:    20 * time.Millisecond,
			QueueEvery:   time.Hour,
			EnterDelay:   time.Millisecond,
			DebateTokens: time.Millisecond,
			DebateGrace:  time.Nanosecond,
		})
		fakeAgent(t, e)
		e.s.Native = nil
		svc, err := usagestats.New(usagestats.Options{
			StateFile:  filepath.Join(e.home, "usage-state.json"),
			ConfigFile: filepath.Join(e.home, "usage-config.json"),
			Homes:      []usagestats.Home{},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.Close)
		e.s.SessionUsage = svc.UsageOfFiles

		bin := filepath.Dir(e.s.Exe)
		writeExec(t, filepath.Join(bin, "fakecc"), debateFakeCLI)
		cfg := map[string]any{"profiles": []map[string]string{
			{"name": "Fake CC", "engine": "claude", "command": "fakecc", "native_home": filepath.Join(e.home, ".claude")},
		}}
		b, _ := json.Marshal(cfg)
		write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(b))

		root, _ := e.repos()
		ws := e.workspace(root)
		_, man, af := e.managedSide(ws, root)
		af.turn("impl", "done")

		body := map[string]any{
			"author":   map[string]any{"run": man.ID},
			"reviewer": "Fake CC",
			"brief":    debateBrief,
		}
		for k, v := range extra {
			body[k] = v
		}
		d := e.startDebate(ws, body)
		rf := e.confirmDebate(ws, d.ID)
		h := e.s.debates

		// Step 1: enqueue OutReview into reviewer's queue and drain it to reviewer CLI.
		h.step(d.ID)
		terms, err := e.s.agentTerminals()
		if err != nil {
			t.Fatal(err)
		}
		cur, ok := h.store.Get(d.ID)
		if !ok {
			t.Fatal("debate missing after confirm")
		}
		if _, err := e.s.queue.deliverReady(cur.Reviewer.Run, terms); err != nil {
			t.Fatalf("deliverReady reviewer: %v", err)
		}
		reviewMsg := rf.waitMessage(1)

		// Reviewer replies with a new suggestion so Decide chooses ActionClosing.
		reply := "[F1][建议] 变量名 cnt 可以更清楚。"
		if reason == debate.StopConclusion {
			reply += "\n【审阅结论】无阻塞问题"
		}
		rf.turn(reviewMsg, reply)

		// Advance until the reviewer reply is collected and OutClosing is pending.
		deadline := time.Now().Add(10 * time.Second)
		var closingSeq int
		for {
			h.step(d.ID)
			cur, ok = h.store.Get(d.ID)
			if !ok {
				t.Fatal("debate missing while waiting for OutClosing")
			}
			if p := cur.Pending(); p != nil && p.Kind == debate.OutClosing {
				if cur.Closing != reason {
					t.Fatalf("cur.Closing = %q, want %q", cur.Closing, reason)
				}
				closingSeq = p.Seq
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for pending OutClosing: status=%s closing=%q outs=%+v", cur.Status, cur.Closing, cur.Outs)
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Make the author busy (Working) before h.step sends OutClosing so
		// Deliver(..., When: "queue") queues OutClosing without draining it.
		af.start("author busy turn")
		waitAuthorState := func(want state.State) {
			t.Helper()
			waitDeadline := time.Now().Add(10 * time.Second)
			for {
				if e.s.agents.ensureLoadedBy(cur.Author.Run, time.Now()) {
					if v, err := e.s.agents.team(cur.Author.Run, cur.Author.Terminal); err == nil && v.View.State == want {
						return
					}
				}
				if time.Now().After(waitDeadline) {
					t.Fatalf("author never reached state %s", want)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		waitAuthorState(state.Working)

		// Step 2: h.send queues OutClosing into author's run queue while author
		// is busy, and marks Sent=true, Done=true.
		h.step(d.ID)
		cur, ok = h.store.Get(d.ID)
		if !ok {
			t.Fatal("debate missing after queueing OutClosing")
		}
		if cur.Status != debate.StatusRunning || cur.Closing != reason {
			t.Fatalf("expected StatusRunning with Closing=%q after queueing OutClosing, got status=%s closing=%q", reason, cur.Status, cur.Closing)
		}
		if got := e.s.queue.count(cur.Author.Run); got != 1 {
			t.Fatalf("author queue count = %d, want 1", got)
		}
		return e, ws, cur, closingSeq, af, rf, h
	}

	for _, reason := range []string{debate.StopConclusion, debate.StopQuiet} {
		t.Run("drains_after_"+reason, func(t *testing.T) {
			e, _, cur, closingSeq, af, _, h := setupClosingQueued(t, reason, nil)

			// Also hold author drain with an active page draft before author finishes
			// its busy turn and before the next step transitions the debate to stopped.
			sub := &debateSub{hub: h, sink: discardDebateSink{}}
			h.mu.Lock()
			h.subs[sub] = true
			h.mu.Unlock()
			defer sub.Close()
			draftJSON, _ := json.Marshal(map[string]any{"drafts": []string{cur.Author.Terminal}})
			sub.Inbound(draftJSON)

			// Next step sees Pending()==nil, Awaiting()==nil, Closing==reason -> StatusStopped.
			h.step(cur.ID)
			stopped, ok := h.store.Get(cur.ID)
			if !ok || stopped.Status != debate.StatusStopped || stopped.Stop == nil || stopped.Stop.Reason != reason {
				t.Fatalf("debate did not stop with %q: %+v", reason, stopped)
			}

			// Author finishes its busy turn and returns to Done; the active page
			// draft still holds OutClosing in the queue.
			af.finish("author busy turn done")
			deadline := time.Now().Add(10 * time.Second)
			for {
				if e.s.agents.ensureLoadedBy(cur.Author.Run, time.Now()) {
					if v, err := e.s.agents.team(cur.Author.Run, cur.Author.Terminal); err == nil && v.View.State == state.Done {
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("author never returned to state.Done")
				}
				time.Sleep(10 * time.Millisecond)
			}

			authorInfo, err := e.s.PTY.Get(cur.Author.Terminal)
			if err != nil {
				t.Fatal(err)
			}
			qid := debateQueueID(cur.ID, closingSeq)

			// Identity check must still be enforced for OutClosing after natural stop.
			if why := h.queueHold(target{run: cur.Reviewer.Run, info: authorInfo}, qid); !strings.Contains(why, "不再投递") {
				t.Fatalf("queueHold with wrong run = %q, want identity refusal", why)
			}

			// Page draft hold must still be enforced while draft is present.
			if why := h.queueHold(target{run: cur.Author.Run, info: authorInfo}, qid); !strings.Contains(why, "草稿") {
				t.Fatalf("queueHold with active draft = %q, want draft hold", why)
			}
			terms, err := e.s.agentTerminals()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.s.queue.deliverReady(cur.Author.Run, terms); err != nil {
				t.Fatalf("deliverReady while draft held: %v", err)
			}
			if got := e.s.queue.count(cur.Author.Run); got != 1 {
				t.Fatalf("OutClosing drained while draft held: queue count=%d, want 1", got)
			}

			// Clearing the draft lets queueHold pass and deliverReady drain OutClosing.
			sub.Inbound(json.RawMessage(`{"drafts":[]}`))
			if why := h.queueHold(target{run: cur.Author.Run, info: authorInfo}, qid); why != "" {
				t.Fatalf("queueHold after draft cleared = %q, want empty", why)
			}
			terms, err = e.s.agentTerminals()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.s.queue.deliverReady(cur.Author.Run, terms); err != nil {
				t.Fatalf("deliverReady after draft cleared: %v", err)
			}
			if got := e.s.queue.count(cur.Author.Run); got != 0 {
				t.Fatalf("OutClosing remained wedged after draft cleared: queue count=%d", got)
			}
			contains(t, "closing to author", af.waitMessage(1), "终局，无需回复", "[F1][建议]")
		})
	}

	t.Run("stop_user_withdraws_and_rejects", func(t *testing.T) {
		e, ws, cur, closingSeq, af, _, h := setupClosingQueued(t, debate.StopConclusion, nil)
		qid := debateQueueID(cur.ID, closingSeq)
		runDir, err := store.Dir(cur.Author.Run)
		if err != nil {
			t.Fatal(err)
		}
		beforeSession, err := os.ReadFile(filepath.Join(runDir, sessionQueueFile))
		if err != nil || !strings.Contains(string(beforeSession), qid) {
			t.Fatalf("fixture: expected %s in %s before stop: err=%v body=%s", qid, sessionQueueFile, err, beforeSession)
		}

		e.api(http.MethodPost, e.debatePath(ws, cur.ID)+"/stop", map[string]any{}, nil)
		stopped, ok := h.store.Get(cur.ID)
		if !ok || stopped.Status != debate.StatusStopped || stopped.Stop == nil || stopped.Stop.Reason != debate.StopUser {
			t.Fatalf("debate not stopped by user: %+v", stopped)
		}
		if got := e.s.queue.count(cur.Author.Run); got != 0 {
			t.Fatalf("StopUser left OutClosing in author queue: count=%d", got)
		}
		for _, fname := range []string{queueFileName, sessionQueueFile} {
			afterJSON, err := os.ReadFile(filepath.Join(runDir, fname))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.Contains(string(afterJSON), qid) {
				t.Fatalf("StopUser left %s in %s: %s", qid, fname, afterJSON)
			}
		}
		authorInfo, err := e.s.PTY.Get(cur.Author.Terminal)
		if err != nil {
			t.Fatal(err)
		}
		if why := h.queueHold(target{run: cur.Author.Run, info: authorInfo}, qid); why != "对抗审阅已停止转话" {
			t.Fatalf("queueHold for StopUser = %q, want %q", why, "对抗审阅已停止转话")
		}
		af.quiet(0, 150*time.Millisecond)
	})

	t.Run("stop_token_budget_withdraws_and_rejects", func(t *testing.T) {
		e, _, cur, closingSeq, af, rf, h := setupClosingQueued(t, debate.StopConclusion, map[string]any{"tokenBudget": 1000})
		qid := debateQueueID(cur.ID, closingSeq)
		runDir, err := store.Dir(cur.Author.Run)
		if err != nil {
			t.Fatal(err)
		}
		beforeSession, err := os.ReadFile(filepath.Join(runDir, sessionQueueFile))
		if err != nil || !strings.Contains(string(beforeSession), qid) {
			t.Fatalf("fixture: expected %s in %s before stop: err=%v body=%s", qid, sessionQueueFile, err, beforeSession)
		}

		// Exceed tokenBudget on the reviewer side while author stays Working so
		// advance finishes with StopTokenBudget before OutClosing can drain.
		rf.append(rf.answerRecord("budget spent", 1500))
		time.Sleep(5 * time.Millisecond)
		h.step(cur.ID)

		stopped, ok := h.store.Get(cur.ID)
		if !ok || stopped.Status != debate.StatusStopped || stopped.Stop == nil || stopped.Stop.Reason != debate.StopTokenBudget {
			t.Fatalf("debate did not stop for tokenBudget: %+v", stopped)
		}
		if got := e.s.queue.count(cur.Author.Run); got != 0 {
			t.Fatalf("StopTokenBudget left OutClosing in author queue: count=%d", got)
		}
		for _, fname := range []string{queueFileName, sessionQueueFile} {
			afterJSON, err := os.ReadFile(filepath.Join(runDir, fname))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.Contains(string(afterJSON), qid) {
				t.Fatalf("StopTokenBudget left %s in %s: %s", qid, fname, afterJSON)
			}
		}
		authorInfo, err := e.s.PTY.Get(cur.Author.Terminal)
		if err != nil {
			t.Fatal(err)
		}
		if why := h.queueHold(target{run: cur.Author.Run, info: authorInfo}, qid); why != "对抗审阅已停止转话" {
			t.Fatalf("queueHold for StopTokenBudget = %q, want %q", why, "对抗审阅已停止转话")
		}
		af.quiet(0, 150*time.Millisecond)
	})
}

func TestDebateDeliverRunRejectsDeadOrSwitchedSideForClosingAndVerdict(t *testing.T) {
	if isolate(t) {
		return
	}

	newBase := func(t *testing.T) (*env, string, string, *debateFake, *debateHub, debate.Debate, *debateFake) {
		t.Helper()
		e := newEnvWith(t, Timing{
			LoadEvery:    time.Millisecond,
			PollEvery:    20 * time.Millisecond,
			QueueEvery:   time.Hour,
			EnterDelay:   time.Millisecond,
			DebateTokens: time.Millisecond,
			DebateGrace:  time.Nanosecond,
		})
		fakeAgent(t, e)
		e.s.Native = nil
		svc, err := usagestats.New(usagestats.Options{
			StateFile:  filepath.Join(e.home, "usage-state.json"),
			ConfigFile: filepath.Join(e.home, "usage-config.json"),
			Homes:      []usagestats.Home{},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.Close)
		e.s.SessionUsage = svc.UsageOfFiles

		bin := filepath.Dir(e.s.Exe)
		writeExec(t, filepath.Join(bin, "fakecc"), debateFakeCLI)
		cfg := map[string]any{"profiles": []map[string]string{
			{"name": "Fake CC", "engine": "claude", "command": "fakecc", "native_home": filepath.Join(e.home, ".claude")},
		}}
		b, _ := json.Marshal(cfg)
		write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(b))

		root, _ := e.repos()
		ws := e.workspace(root)
		_, man, af := e.managedSide(ws, root)
		af.turn("impl", "done")
		d := e.startDebate(ws, map[string]any{
			"author":   map[string]any{"run": man.ID},
			"reviewer": "Fake CC",
			"brief":    debateBrief,
		})
		rf := e.confirmDebate(ws, d.ID)
		h := e.s.debates

		// Send OutReview to reviewer and deliver it so reviewer is bound.
		h.step(d.ID)
		terms, err := e.s.agentTerminals()
		if err != nil {
			t.Fatal(err)
		}
		cur, ok := h.store.Get(d.ID)
		if !ok {
			t.Fatal("debate missing after confirm")
		}
		if _, err := e.s.queue.deliverReady(cur.Reviewer.Run, terms); err != nil {
			t.Fatalf("deliverReady reviewer: %v", err)
		}
		reviewMsg := rf.waitMessage(1)
		rf.turn(reviewMsg, "[F1][建议] 变量名 cnt 可以更清楚。\n【审阅结论】无阻塞问题")

		deadline := time.Now().Add(10 * time.Second)
		for {
			h.step(d.ID)
			cur, ok = h.store.Get(d.ID)
			if !ok {
				t.Fatal("debate missing while waiting for OutClosing")
			}
			if p := cur.Pending(); p != nil && p.Kind == debate.OutClosing {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for pending OutClosing: status=%s outs=%+v", cur.Status, cur.Outs)
			}
			time.Sleep(10 * time.Millisecond)
		}
		return e, ws, root, af, h, cur, rf
	}

	breakSide := func(t *testing.T, e *env, root string, side debate.Side, mode string) {
		t.Helper()
		switch mode {
		case "session_switched":
			newSID := store.UUID()
			newTr := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), newSID+".jsonl")
			write(t, newTr, `{"type":"user","sessionId":"`+newSID+`","cwd":`+strconvQuote(root)+`,"message":{"role":"user","content":"fresh"}}`+"\n")
			if err := store.Write(side.Run, "binding.json", providers.Binding{SessionID: newSID, Transcript: newTr}); err != nil {
				t.Fatal(err)
			}
		case "runtime_exited":
			man, err := store.Manifest(side.Run)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			rt, err := store.ReadWrapperProcess(side.Run)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			rt.LaunchID = man.LaunchID
			rt.Exited = &now
			if err := store.Write(side.Run, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
		case "pty_not_alive":
			info, err := e.s.PTY.Get(side.Terminal)
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(info.PID, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				cur, err := e.s.PTY.Get(side.Terminal)
				if err == nil && !cur.Alive {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("terminal %s never transitioned to !Alive: info=%+v err=%v", side.Terminal, cur, err)
				}
				time.Sleep(10 * time.Millisecond)
			}
		default:
			t.Fatalf("unknown mode %q", mode)
		}
	}

	assertNoQueueOrphan := func(t *testing.T, e *env, run, qid string) {
		t.Helper()
		if got := e.s.queue.count(run); got != 0 {
			t.Fatalf("run %s queue count = %d, want 0 (orphaned %s)", run, got, qid)
		}
		runDir, err := store.Dir(run)
		if err != nil {
			t.Fatal(err)
		}
		for _, fname := range []string{queueFileName, sessionQueueFile} {
			raw, err := os.ReadFile(filepath.Join(runDir, fname))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), qid) {
				t.Fatalf("run %s left orphaned %s in %s: %s", run, qid, fname, raw)
			}
		}
	}

	modes := []string{"session_switched", "runtime_exited", "pty_not_alive"}

	for _, mode := range modes {
		t.Run("closing_author_"+mode, func(t *testing.T) {
			e, _, root, _, h, cur, _ := newBase(t)
			pending := cur.Pending()
			if pending == nil || pending.Kind != debate.OutClosing {
				t.Fatalf("expected pending OutClosing: %+v", cur.Outs)
			}
			qid := debateQueueID(cur.ID, pending.Seq)

			breakSide(t, e, root, cur.Author, mode)

			sent, _, err := h.deliver(cur, *pending)
			if sent || !errors.Is(err, errDebateGone) {
				t.Fatalf("deliver(OutClosing, %s) = (%v, %v), want (false, errDebateGone)", mode, sent, err)
			}
			assertNoQueueOrphan(t, e, cur.Author.Run, qid)

			// First step records gone timestamp; OutClosing remains unsent and unqueued.
			h.step(cur.ID)
			mid, _ := h.store.Get(cur.ID)
			if p := mid.Pending(); p == nil || p.Seq != pending.Seq || p.Sent {
				t.Fatalf("after first step (%s), OutClosing must stay unsent: %+v", mode, mid.Outs)
			}
			assertNoQueueOrphan(t, e, cur.Author.Run, qid)

			// Second step passes DebateGrace -> sideGone marks debate StatusInterrupted.
			time.Sleep(time.Millisecond)
			h.step(cur.ID)
			after, _ := h.store.Get(cur.ID)
			if after.Status != debate.StatusInterrupted {
				t.Fatalf("after sideGone (%s), status = %s, want StatusInterrupted", mode, after.Status)
			}
			assertNoQueueOrphan(t, e, cur.Author.Run, qid)
		})
	}

	for _, role := range []string{debate.RoleAuthor, debate.RoleReviewer} {
		for _, mode := range modes {
			t.Run("verdict_"+role+"_"+mode, func(t *testing.T) {
				e, ws, root, af, h, cur, rf := newBase(t)
				// Stop the debate cleanly and enqueue pending OutVerdict messages
				// (one for Author, one for Reviewer) directly on StatusStopped.
				e.api(http.MethodPost, e.debatePath(ws, cur.ID)+"/stop", map[string]any{}, nil)
				otherRole := debate.RoleReviewer
				otherFake, wantOtherMsg := rf, 2 // reviewer already received OutReview (#1)
				if role == debate.RoleReviewer {
					otherRole = debate.RoleAuthor
					otherFake, wantOtherMsg = af, 1
				}
				var targetSeq int
				if _, err := h.store.Update(cur.ID, func(x *debate.Debate) error {
					a := x.Enqueue(role, debate.OutVerdict, "ruling for "+role, false)
					_ = x.Enqueue(otherRole, debate.OutVerdict, "ruling for "+otherRole, false)
					targetSeq = a.Seq
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				cur, _ = h.store.Get(cur.ID)
				if cur.Status != debate.StatusStopped {
					t.Fatalf("expected StatusStopped, got %s", cur.Status)
				}
				pending := cur.Pending()
				if pending == nil || pending.Kind != debate.OutVerdict || pending.Seq != targetSeq {
					t.Fatalf("expected pending OutVerdict seq=%d for %s, got %+v", targetSeq, role, pending)
				}
				targetSide := cur.Side(role)
				qid := debateQueueID(cur.ID, targetSeq)

				breakSide(t, e, root, targetSide, mode)

				sent, _, err := h.deliver(cur, *pending)
				if sent || !errors.Is(err, errDebateGone) {
					t.Fatalf("deliver(OutVerdict %s/%s) = (%v, %v), want (false, errDebateGone)", role, mode, sent, err)
				}
				assertNoQueueOrphan(t, e, targetSide.Run, qid)

				// Step 1: records gone time; ruling stays unsent and unqueued.
				h.step(cur.ID)
				mid, _ := h.store.Get(cur.ID)
				if p := mid.Pending(); p == nil || p.Seq != targetSeq || p.Sent {
					t.Fatalf("after first step (verdict %s/%s), ruling must stay unsent: %+v", role, mode, mid.Outs)
				}
				assertNoQueueOrphan(t, e, targetSide.Run, qid)

				// Step 2: passes DebateGrace -> sideGone drops undelivered ruling for the
				// dead/switched side on StatusStopped without touching its queue.json.
				time.Sleep(time.Millisecond)
				h.step(cur.ID)
				afterDrop, _ := h.store.Get(cur.ID)
				if afterDrop.Status != debate.StatusStopped {
					t.Fatalf("status after dropping verdict = %s, want StatusStopped", afterDrop.Status)
				}
				assertNoQueueOrphan(t, e, targetSide.Run, qid)

				// Step 3: the surviving other side's OutVerdict is still delivered normally,
				// and the debate becomes non-busy afterwards.
				h.step(cur.ID)
				final, _ := h.store.Get(cur.ID)
				if final.Busy() {
					t.Fatalf("debate remained busy after verdict handling: outs=%+v", final.Outs)
				}
				assertNoQueueOrphan(t, e, targetSide.Run, qid)
				contains(t, "surviving "+otherRole+" verdict", otherFake.waitMessage(wantOtherMsg), "ruling for "+otherRole)
			})
		}
	}
}

func TestDebateInactiveQueueSessionSwitchDiscarded(t *testing.T) {
	if isolate(t) {
		return
	}

	setupDebate := func(t *testing.T) (*env, string, string, *debateFake, *debateFake, *debateHub, debate.Debate) {
		t.Helper()
		e := newEnvWith(t, Timing{
			LoadEvery:    time.Millisecond,
			PollEvery:    20 * time.Millisecond,
			QueueEvery:   time.Hour,
			EnterDelay:   time.Millisecond,
			DebateTokens: time.Millisecond,
			DebateGrace:  time.Nanosecond,
		})
		fakeAgent(t, e)
		e.s.Native = nil
		svc, err := usagestats.New(usagestats.Options{
			StateFile:  filepath.Join(e.home, "usage-state.json"),
			ConfigFile: filepath.Join(e.home, "usage-config.json"),
			Homes:      []usagestats.Home{},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.Close)
		e.s.SessionUsage = svc.UsageOfFiles

		bin := filepath.Dir(e.s.Exe)
		writeExec(t, filepath.Join(bin, "fakecc"), debateFakeCLI)
		cfg := map[string]any{"profiles": []map[string]string{
			{"name": "Fake CC", "engine": "claude", "command": "fakecc", "native_home": filepath.Join(e.home, ".claude")},
		}}
		b, _ := json.Marshal(cfg)
		write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(b))

		root, _ := e.repos()
		ws := e.workspace(root)
		_, man, af := e.managedSide(ws, root)
		af.turn("impl", "done")
		d := e.startDebate(ws, map[string]any{
			"author":   map[string]any{"run": man.ID},
			"reviewer": "Fake CC",
			"brief":    debateBrief,
		})
		rf := e.confirmDebate(ws, d.ID)
		h := e.s.debates

		h.step(d.ID)
		terms, err := e.s.agentTerminals()
		if err != nil {
			t.Fatal(err)
		}
		cur, _ := h.store.Get(d.ID)
		if _, err := e.s.queue.deliverReady(cur.Reviewer.Run, terms); err != nil {
			t.Fatalf("deliverReady reviewer: %v", err)
		}
		reviewMsg := rf.waitMessage(1)
		rf.turn(reviewMsg, "[F1][建议] 变量名 cnt 可以更清楚。\n【审阅结论】无阻塞问题")

		deadline := time.Now().Add(10 * time.Second)
		for {
			h.step(d.ID)
			cur, _ = h.store.Get(d.ID)
			if p := cur.Pending(); p != nil && p.Kind == debate.OutClosing {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for OutClosing: %+v", cur.Outs)
			}
			time.Sleep(10 * time.Millisecond)
		}
		return e, ws, root, af, rf, h, cur
	}

	switchSession := func(t *testing.T, e *env, root, run string) {
		t.Helper()
		newSID := store.UUID()
		newTr := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), newSID+".jsonl")
		write(t, newTr, `{"type":"user","sessionId":"`+newSID+`","cwd":`+strconvQuote(root)+`,"message":{"role":"user","content":"new session"}}`+"\n")
		if err := store.Write(run, "binding.json", providers.Binding{SessionID: newSID, Transcript: newTr}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("stopped_out_closing_discarded_after_session_switch", func(t *testing.T) {
		e, _, root, af, _, h, cur := setupDebate(t)
		closingSeq := cur.Pending().Seq
		qid := debateQueueID(cur.ID, closingSeq)

		// Hold draft so OutClosing stays in author's queue across StopConclusion.
		af.start("author busy")
		deadline := time.Now().Add(10 * time.Second)
		for {
			if e.s.agents.ensureLoadedBy(cur.Author.Run, time.Now()) {
				if v, err := e.s.agents.team(cur.Author.Run, cur.Author.Terminal); err == nil && v.View.State == state.Working {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("author never reached Working")
			}
			time.Sleep(10 * time.Millisecond)
		}
		// Enqueue OutClosing while author is live, then transition debate to StatusStopped.
		h.step(cur.ID)
		h.step(cur.ID)
		stopped, _ := h.store.Get(cur.ID)
		if stopped.Status != debate.StatusStopped || stopped.Busy() {
			t.Fatalf("expected inactive StatusStopped debate, got status=%s busy=%v", stopped.Status, stopped.Busy())
		}
		if got := e.s.queue.count(cur.Author.Run); got != 1 {
			t.Fatalf("fixture: author queue count = %d, want 1", got)
		}

		// User switches native session before OutClosing drains.
		switchSession(t, e, root, cur.Author.Run)
		terms, err := e.s.agentTerminals()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.queue.deliverReady(cur.Author.Run, terms); err != nil {
			t.Fatalf("deliverReady after session switch: %v", err)
		}
		if got := e.s.queue.count(cur.Author.Run); got != 0 {
			t.Fatalf("orphaned OutClosing %s remained in queue after session switch: count=%d", qid, got)
		}
		runDir, err := store.Dir(cur.Author.Run)
		if err != nil {
			t.Fatal(err)
		}
		for _, fname := range []string{queueFileName, sessionQueueFile} {
			raw, err := os.ReadFile(filepath.Join(runDir, fname))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), qid) {
				t.Fatalf("orphaned %s remained in %s: %s", qid, fname, raw)
			}
		}
		af.quiet(0, 150*time.Millisecond)
	})

	t.Run("stopped_out_verdict_discarded_after_session_switch", func(t *testing.T) {
		e, ws, root, af, _, h, cur := setupDebate(t)
		e.api(http.MethodPost, e.debatePath(ws, cur.ID)+"/stop", map[string]any{}, nil)

		// Keep author Working so OutVerdict stays queued when h.step sends it.
		af.start("author busy")
		deadline := time.Now().Add(10 * time.Second)
		for {
			if e.s.agents.ensureLoadedBy(cur.Author.Run, time.Now()) {
				if v, err := e.s.agents.team(cur.Author.Run, cur.Author.Terminal); err == nil && v.View.State == state.Working {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("author never reached Working")
			}
			time.Sleep(10 * time.Millisecond)
		}
		var verdictSeq int
		if _, err := h.store.Update(cur.ID, func(x *debate.Debate) error {
			o := x.Enqueue(debate.RoleAuthor, debate.OutVerdict, "user verdict for author", false)
			verdictSeq = o.Seq
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		qid := debateQueueID(cur.ID, verdictSeq)

		// Step delivers OutVerdict into author's queue while live; debate becomes non-busy.
		h.step(cur.ID)
		stopped, _ := h.store.Get(cur.ID)
		if stopped.Status != debate.StatusStopped || stopped.Busy() {
			t.Fatalf("expected non-busy StatusStopped debate, got status=%s busy=%v", stopped.Status, stopped.Busy())
		}
		if got := e.s.queue.count(cur.Author.Run); got != 1 {
			t.Fatalf("fixture: author queue count = %d, want 1", got)
		}

		// User switches native session before OutVerdict drains.
		switchSession(t, e, root, cur.Author.Run)
		terms, err := e.s.agentTerminals()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.queue.deliverReady(cur.Author.Run, terms); err != nil {
			t.Fatalf("deliverReady after verdict session switch: %v", err)
		}
		if got := e.s.queue.count(cur.Author.Run); got != 0 {
			t.Fatalf("orphaned OutVerdict %s remained in queue after session switch: count=%d", qid, got)
		}
		runDir, err := store.Dir(cur.Author.Run)
		if err != nil {
			t.Fatal(err)
		}
		for _, fname := range []string{queueFileName, sessionQueueFile} {
			raw, err := os.ReadFile(filepath.Join(runDir, fname))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), qid) {
				t.Fatalf("orphaned %s remained in %s: %s", qid, fname, raw)
			}
		}
		af.quiet(0, 150*time.Millisecond)
	})

	t.Run("active_debate_remains_owned_by_debateHub_grace", func(t *testing.T) {
		e, _, root, af, _, h, cur := setupDebate(t)
		var relaySeq int
		if _, err := h.store.Update(cur.ID, func(x *debate.Debate) error {
			// Clear OutClosing and enqueue an active OutRelay awaiting author's reply.
			x.Closing = ""
			for i := range x.Outs {
				x.Outs[i].Sent, x.Outs[i].Done = true, true
			}
			o := x.Enqueue(debate.RoleAuthor, debate.OutRelay, "active relay", true)
			o.Sent, o.SentAt = true, time.Now()
			relaySeq = o.Seq
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Hold a page draft while enqueueing so Deliver does not drain immediately.
		sub := &debateSub{hub: h, sink: discardDebateSink{}}
		h.mu.Lock()
		h.subs[sub] = true
		h.mu.Unlock()
		defer sub.Close()
		draftJSON, _ := json.Marshal(map[string]any{"drafts": []string{cur.Author.Terminal}})
		sub.Inbound(draftJSON)

		qid := debateQueueID(cur.ID, relaySeq)
		if _, err := e.s.Deliver(cur.Author.Run, cur.Marker(relaySeq)+" active relay", DeliverOptions{
			ID: qid, Submit: true, When: "queue", Source: debateSource, Target: &cur.Author.Origin,
		}); err != nil {
			t.Fatal(err)
		}
		if got := e.s.queue.count(cur.Author.Run); got != 1 {
			t.Fatalf("fixture: active relay queue count = %d, want 1", got)
		}

		// Switch session and clear draft, then run deliverReady.
		switchSession(t, e, root, cur.Author.Run)
		sub.Inbound(json.RawMessage(`{"drafts":[]}`))
		terms, err := e.s.agentTerminals()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.queue.deliverReady(cur.Author.Run, terms); err != nil {
			t.Fatalf("deliverReady on active debate: %v", err)
		}
		// Must not deliver to switched session AND must remain owned by debateHub
		// (not prematurely discarded before DebateGrace/sideGone).
		if got := e.s.queue.count(cur.Author.Run); got != 1 {
			t.Fatalf("active debate item was prematurely discarded before sideGone: count=%d", got)
		}
		af.quiet(0, 150*time.Millisecond)

		// Stepping debateHub past DebateGrace interrupts the debate and drops the queued item.
		h.step(cur.ID)
		time.Sleep(time.Millisecond)
		h.step(cur.ID)
		after, _ := h.store.Get(cur.ID)
		if after.Status != debate.StatusInterrupted {
			t.Fatalf("expected StatusInterrupted after sideGone, got %s", after.Status)
		}
		if got := e.s.queue.count(cur.Author.Run); got != 0 {
			t.Fatalf("sideGone failed to drop active relay: count=%d", got)
		}
	})
}
