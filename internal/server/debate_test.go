package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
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
