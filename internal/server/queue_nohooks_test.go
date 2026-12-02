package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/procid"
	"loom/internal/ptyd"
)

// geminiScreens stands in for the screen of a Gemini CLI 0.59.0 (the real
// screens in providers' testdata): base is "1-empty" or "3-dialog"; while the
// input log ends in a paste without its Enter the input box shows that
// draft over as many rows as it has lines, the cursor at its end, as Gemini
// does (BG32-02). log is the recorder's file ("" for none).
type geminiScreens struct {
	t    *testing.T
	mu   sync.Mutex
	base string
	log  string
	// script, when set, answers the next reads instead (one each).
	script []string
	// dialogOnDraft: the approval dialog comes up once a draft is pasted,
	// whoever reads the screen (BG32-01, between the paste and its Enter).
	dialogOnDraft bool
}

func newGeminiScreens(t *testing.T, base string) *geminiScreens {
	g := &geminiScreens{t: t, base: base}
	old := resumeScreen
	resumeScreen = func(_ *Server, _ string) (ptyd.Screen, error) { return g.read(), nil }
	t.Cleanup(func() { resumeScreen = old })
	return g
}

func (g *geminiScreens) set(base, log string, script ...string) {
	g.mu.Lock()
	g.base, g.log, g.script = base, log, script
	g.mu.Unlock()
}

func (g *geminiScreens) read() ptyd.Screen {
	g.mu.Lock()
	name, log := g.base, g.log
	if len(g.script) > 0 {
		name, g.script = g.script[0], g.script[1:]
	}
	g.mu.Unlock()
	b, err := os.ReadFile(filepath.Join("..", "agent", "providers", "testdata", "gemini-0.59", name+".txt"))
	if err != nil {
		g.t.Error(err)
		return ptyd.Screen{}
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	cursor := map[string]int{"1-empty": 18, "3-dialog": 28}[name]
	if name == "1-empty" && log != "" {
		in, _ := os.ReadFile(log)
		if i := strings.LastIndex(string(in), ps); i >= 0 && !strings.Contains(string(in[i:]), "\r") {
			if g.dialogOnDraft {
				g.mu.Lock()
				g.base = "3-dialog"
				g.mu.Unlock()
				return g.read()
			}
			draft, _, _ := strings.Cut(strings.TrimPrefix(string(in[i:]), ps), pe)
			rows := strings.Split(draft, "\n")
			for k := range rows {
				if rows[k] != "" { // Gemini leaves a blank line fully blank (BG57-01)
					rows[k] = "   " + rows[k]
				}
			}
			rows[0] = " > " + strings.TrimPrefix(rows[0], "   ")
			lines = append(append(append([]string(nil), lines[:18]...), rows...), lines[19:]...)
			cursor = 18 + len(rows) - 1
		}
	}
	return ptyd.Screen{Lines: lines, CursorX: 3, CursorY: cursor}
}

// otherAgent starts a CLI without hooks named command (a raw-input recorder
// on the PTY) as profile name, and returns its run and input log.
func otherAgent(t *testing.T, e *env, ws, cwd, name, command, prompt string) (run, log string) {
	t.Helper()
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, command), "#!/bin/sh\nstty raw -echo\necho ready\nexec cat >> \"$LOOM_RUN_DIR/in.log\"\n")
	os.Chmod(filepath.Join(bin, command), 0755)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"`+name+`","engine":"other","command":"`+command+`"}]}`)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": cwd, "profile": name, "prompt": prompt}, &term)
	if term.Agent == nil {
		t.Fatalf("not an Agent: %+v", term)
	}
	dir, _ := store.Dir(term.Agent.Run)
	log = filepath.Join(dir, "in.log")
	info, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		// The shell opens in.log before exec: the file alone does not mean
		// the recorder can consume a paste within the draft-check window.
		if process, ok := procid.Stat(info.PID); ok && process.Name == "cat" {
			if _, err := os.Stat(log); err == nil {
				return term.Agent.Run, log
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("fake CLI never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// BG14-01: Gemini CLI waits in its approval dialog, silently. A queued
// message and a preset's first prompt are not written (an Enter there is
// 「Allow once」), 「立即发送」 is refused, the card says 「等你回答」; once the
// input box is back the queue delivers, paste then Enter.
func TestNoHookCLIWaitsForItsInputBox(t *testing.T) {
	if isolate(t) {
		return
	}
	screens := newGeminiScreens(t, "3-dialog")
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, log := otherAgent(t, e, ws, a, "Gemini CLI", "gemini", "预设首条")

	// The preset's first prompt waits in the queue, with the reason.
	v := waitQueue(t, e, run, func(v queueView) bool { return len(v.Items) == 1 })
	if v.Items[0].Text != "预设首条" || v.Hold == "" {
		t.Fatalf("first prompt: %+v", v)
	}
	var res DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "跑一下测试", "submit": true}, &res)
	if res.Delivered || len(res.Queue.Items) != 2 {
		t.Fatalf("queued message: %+v", res)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue/"+v.Items[0].ID+"/send", nil, bearer); w.Code != http.StatusConflict {
		t.Fatalf("立即发送 into the dialog: %d %s", w.Code, w.Body)
	}
	c := waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Waiting })
	if c.Text != "等你回答" {
		t.Fatalf("card: %+v", c.View)
	}
	stayLog(t, log, "", 300*time.Millisecond)

	// Back at the empty input box: it goes out, paste then Enter; the next
	// waits until the CLI has worked on it.
	screens.set("1-empty", log)
	waitLog(t, log, ps+"预设首条"+pe+"\r")
}

// The confirmation and the write are apart: write reads the screen again
// right before the paste (the dialog came up in between: nothing written)
// and before the Enter (pasted, no Enter).
func TestNoHookCLIScreenChangesBeforeTheWrite(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	screens := newGeminiScreens(t, "1-empty")
	a, _ := e.repos()
	ws := e.workspace(a)
	log := filepath.Join(t.TempDir(), "in.log")
	info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: a, Command: []string{"/bin/sh", "-c", "stty raw -echo; exec cat > " + log},
		Agent: json.RawMessage(`{"run":"screen-test","launch":"screen-launch","engine":"other"}`)})
	if err != nil {
		t.Fatal(err)
	}
	defer e.s.PTY.Kill(info.ID)
	waitFile(t, log)
	tgt := target{info: info, engine: "other", prompt: "gemini", name: "Gemini CLI"}
	it := queueItem{Text: "删除 build 目录", Submit: true}

	screens.set("1-empty", log, "3-dialog") // the paste check sees the dialog
	var notAt errNotAtPrompt
	if err := e.s.queue.write(&runQueue{}, tgt, it); !errors.As(err, &notAt) {
		t.Fatalf("dialog before the paste: %v", err)
	}
	stayLog(t, log, "", 200*time.Millisecond)

	screens.set("1-empty", log, "1-empty", "3-dialog") // the Enter check sees it
	var noEnter errNoEnter
	if err := e.s.queue.write(&runQueue{}, tgt, it); !errors.As(err, &noEnter) {
		t.Fatalf("dialog before the Enter: %v", err)
	}
	stayLog(t, log, ps+"删除 build 目录"+pe, 200*time.Millisecond)

	// The dialog is gone and the draft is still in the box: the next message
	// is not typed into it either.
	screens.set("1-empty", log)
	if err := e.s.queue.write(&runQueue{}, tgt, queueItem{Text: "再来一条", Submit: true}); !errors.As(err, &notAt) {
		t.Fatalf("typed into the user's draft: %v", err)
	}
	stayLog(t, log, ps+"删除 build 目录"+pe, 200*time.Millisecond)
}

// A CLI without hooks whose input box Loom cannot recognise (OpenCode here)
// is never typed into: messages wait with the reason, 「立即发送」 is
// refused, and its silence reads 「状态未知」, not 「空闲」.
func TestUnrecognisedNoHookCLIIsNeverTypedInto(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, log := otherAgent(t, e, ws, a, "OpenCode", "opencode", "")
	// Once its output stopped, silence is not 「空闲」.
	c := waitCard(t, e, ws, run, func(c agentCard) bool { return c.Text == "状态未知" })
	if c.State != state.Done {
		t.Fatalf("card: %+v", c.View)
	}
	var res DeliverResult
	e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "hello", "submit": true}, &res)
	if res.Delivered || len(res.Queue.Items) != 1 || !strings.Contains(res.Queue.Hold, "认不出 OpenCode 的输入框") {
		t.Fatalf("unrecognised CLI: %+v", res)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "now", "when": "now"}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("when=now into an unrecognised CLI: %d %s", w.Code, w.Body)
	}
	stayLog(t, log, "", 300*time.Millisecond)
}

// BG32-02: a message of several lines goes in with its Enter: Gemini keeps
// the cursor at the end of the draft, rows below its "> " line.
func TestNoHookCLITakesAMultiLineMessage(t *testing.T) {
	if isolate(t) {
		return
	}
	screens := newGeminiScreens(t, "1-empty")
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, log := otherAgent(t, e, ws, a, "Gemini CLI", "gemini", "")
	// BG57-01: a paragraph break is a blank row inside the box.
	for i, text := range []string{"第一行说明\n第二行说明\n第三行说明", "先看日志。\n\n然后修测试。"} {
		if i > 0 {
			run, log = otherAgent(t, e, ws, a, "Gemini CLI", "gemini", "")
		}
		screens.set("1-empty", log)
		var res DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": text, "submit": true}, &res)
		waitLog(t, log, ps+text+pe+"\r")
		if v := getQueue(t, e, run); len(v.Items) != 0 || v.Notice != "" {
			t.Fatalf("queue after %q: %+v", text, v)
		}
	}
}

// BG32-01: 「发送并回车」 into a run without hooks (quick commands, the page's
// terminal input with submit) takes the same screen checks as the queue: not
// into the approval dialog, no Enter once the dialog came up after the paste,
// never into a CLI Loom cannot read. A CLI typed by hand is held only while
// its dialog is on screen.
func TestTerminalSubmitIntoANoHookCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	screens := newGeminiScreens(t, "3-dialog")
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, log := otherAgent(t, e, ws, a, "Gemini CLI", "gemini", "")
	term := agentTerminalID(t, e, run)
	submit := func(term, text string) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, "/api/terminals/"+term+"/input", map[string]any{"data": ps + text + pe, "submit": true}, bearer)
	}

	if w := submit(term, "跑测试"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "没停在空输入框上") {
		t.Fatalf("into the approval dialog: %d %s", w.Code, w.Body)
	}
	stayLog(t, log, "", 200*time.Millisecond)

	screens.set("1-empty", log)
	screens.dialogOnDraft = true // the dialog comes up after the paste
	if w := submit(term, "跑测试"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "回车没有发送") {
		t.Fatalf("dialog before the Enter: %d %s", w.Code, w.Body)
	}
	stayLog(t, log, ps+"跑测试"+pe, 200*time.Millisecond)

	// The user answered the dialog and sent the draft themselves (the CLI's
	// recorder appends, so the test can stand in for that Enter): back at an
	// empty box, the paste and its Enter go out.
	f, _ := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0600)
	f.WriteString("\r")
	f.Close()
	screens.dialogOnDraft = false
	screens.set("1-empty", log)
	if w := submit(term, "跑测试"); w.Code != http.StatusOK {
		t.Fatalf("at the empty box: %d %s", w.Code, w.Body)
	}
	waitLog(t, log, ps+"跑测试"+pe+"\r"+ps+"跑测试"+pe+"\r")
}

// A CLI without hooks Loom cannot read takes no 「发送并回车」, as a run or
// typed by hand; a hand-typed Gemini takes the same checks as its run.
func TestTerminalSubmitIntoAnUnreadableNoHookCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, log := otherAgent(t, e, ws, a, "OpenCode", "opencode", "")
	w := e.do(http.MethodPost, "/api/terminals/"+agentTerminalID(t, e, run)+"/input", map[string]any{"data": ps + "hi" + pe, "submit": true}, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "认不出 OpenCode 的输入框") {
		t.Fatalf("unreadable run: %d %s", w.Code, w.Body)
	}
	stayLog(t, log, "", 200*time.Millisecond)

	// Gemini typed by hand into a plain terminal: the same checks as its run.
	screens := newGeminiScreens(t, "3-dialog")
	bin := filepath.Dir(e.s.Exe)
	hand := filepath.Join(t.TempDir(), "hand.log")
	writeExec(t, filepath.Join(bin, "gemini"), "#!/bin/sh\nstty raw -echo\ncat >> "+hand+"\n")
	var v terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &v)
	e.api(http.MethodPost, "/api/terminals/"+v.ID+"/input", map[string]any{"data": filepath.Join(bin, "gemini") + "\n"}, nil)
	waitUnmanaged(t, e, v.ID, func(u *terminalUnmanaged) bool { return u.Engine == "other" })
	waitFile(t, hand)
	send := func() int {
		return e.do(http.MethodPost, "/api/terminals/"+v.ID+"/input", map[string]any{"data": ps + "hi" + pe, "submit": true}, bearer).Code
	}
	if code := send(); code != http.StatusConflict {
		t.Fatalf("hand-typed Gemini at its dialog: %d", code)
	}
	stayLog(t, hand, "", 200*time.Millisecond)
	screens.set("1-empty", hand)
	if code := send(); code != http.StatusOK {
		t.Fatalf("hand-typed Gemini at its box: %d", code)
	}
	waitLog(t, hand, ps+"hi"+pe+"\r")

	// BG57-02: a hand-typed agent CLI without hooks whose box Loom cannot
	// read (OpenCode) gets the paste but no Enter: its approval dialog would
	// take the Enter; the user presses it in the terminal.
	opencode := filepath.Join(t.TempDir(), "opencode.log")
	writeExec(t, filepath.Join(bin, "opencode"), "#!/bin/sh\nstty raw -echo\ncat >> "+opencode+"\n")
	var o terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &o)
	e.api(http.MethodPost, "/api/terminals/"+o.ID+"/input", map[string]any{"data": filepath.Join(bin, "opencode") + "\n"}, nil)
	waitUnmanaged(t, e, o.ID, func(u *terminalUnmanaged) bool { return u.Engine == "other" })
	waitFile(t, opencode)
	// BG196-02: but nothing at all while a dialog it can read is on screen.
	screens.set("3-dialog", "")
	if w := e.do(http.MethodPost, "/api/terminals/"+o.ID+"/input", map[string]any{"data": ps + "hi" + pe, "submit": true}, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "画面上有对话框") {
		t.Fatalf("hand-typed OpenCode at a dialog: %d %s", w.Code, w.Body)
	}
	stayLog(t, opencode, "", 200*time.Millisecond)
	screens.set("1-empty", "")
	w = e.do(http.MethodPost, "/api/terminals/"+o.ID+"/input", map[string]any{"data": ps + "hi" + pe, "submit": true}, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "回车没有发送") || !strings.Contains(w.Body.String(), "自己按回车") {
		t.Fatalf("hand-typed OpenCode: %d %s", w.Code, w.Body)
	}
	waitLog(t, opencode, ps+"hi"+pe)
	stayLog(t, opencode, ps+"hi"+pe, 200*time.Millisecond)
}

// BG57-02: two writers reach Gemini's empty box at once — the queue and a
// page submit, or two page submits. Each paste waits for the other's Enter
// (one write lock per terminal), so neither message is pasted into the
// other's draft or sent with its Enter.
func TestNoHookWritesDoNotInterleave(t *testing.T) {
	if isolate(t) {
		return
	}
	timing := fastTiming()
	timing.EnterDelay = 300 * time.Millisecond // a window both pastes would fit in
	screens := newGeminiScreens(t, "1-empty")
	e := newEnvWith(t, timing)
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	page := func(run, text string) func() {
		return func() {
			res := e.do(http.MethodPost, "/api/terminals/"+agentTerminalID(t, e, run)+"/input", map[string]any{"data": ps + text + pe, "submit": true}, bearer)
			if res.Code != http.StatusOK {
				t.Errorf("page submit %q: %d %s", text, res.Code, res.Body)
			}
		}
	}
	queue := func(run, text string) func() {
		return func() {
			res := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": text, "submit": true, "when": "now"}, bearer)
			if res.Code != http.StatusOK {
				t.Errorf("queue submit %q: %d %s", text, res.Code, res.Body)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		second func(run, text string) func()
	}{{"page and queue", queue}, {"two page submits", page}} {
		run, log := otherAgent(t, e, ws, a, "Gemini CLI", "gemini", "")
		screens.set("1-empty", log)
		var wg sync.WaitGroup
		for _, send := range []func(){page(run, "甲"), tc.second(run, "乙")} {
			wg.Add(1)
			go func() { defer wg.Done(); send() }()
		}
		wg.Wait()
		// The recorder writes what the PTY delivered a moment after the write.
		one, two := ps+"甲"+pe+"\r", ps+"乙"+pe+"\r"
		deadline := time.Now().Add(5 * time.Second)
		for {
			b, _ := os.ReadFile(log)
			got := string(b)
			if got == one+two || got == two+one {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: interleaved writes: %q", tc.name, got)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// agentTerminalID is run's terminal.
func agentTerminalID(t *testing.T, e *env, run string) string {
	t.Helper()
	info, err := e.s.agentTerminal(run)
	if err != nil {
		t.Fatal(err)
	}
	return info.ID
}

// Paste-only (submit=false) into Gemini CLI with an active draft succeeds
// directly (both managed queue and hand-started terminal input), while
// submit=true still waits/refuses until the box is empty and a dialog still
// refuses paste-only.
func TestGeminiPasteOnlyAppendsIntoActiveDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)

	t.Run("managed queue", func(t *testing.T) {
		b, err := os.ReadFile(filepath.Join("..", "agent", "providers", "testdata", "gemini-0.59", "2-draft.txt"))
		if err != nil {
			t.Fatal(err)
		}
		draftScreen := ptyd.Screen{Lines: strings.Split(strings.TrimRight(string(b), "\n"), "\n"), CursorX: 18, CursorY: 18}
		bMulti, err := os.ReadFile(filepath.Join("..", "agent", "providers", "testdata", "gemini-0.59", "7-multi-0.txt"))
		if err != nil {
			t.Fatal(err)
		}
		multiDraftScreen := ptyd.Screen{Lines: strings.Split(strings.TrimRight(string(bMulti), "\n"), "\n"), CursorX: 12, CursorY: 20}
		bDialog, err := os.ReadFile(filepath.Join("..", "agent", "providers", "testdata", "gemini-0.59", "3-dialog.txt"))
		if err != nil {
			t.Fatal(err)
		}
		dialogScreen := ptyd.Screen{Lines: strings.Split(strings.TrimRight(string(bDialog), "\n"), "\n"), CursorX: 3, CursorY: 28}
		bEmpty, err := os.ReadFile(filepath.Join("..", "agent", "providers", "testdata", "gemini-0.59", "1-empty.txt"))
		if err != nil {
			t.Fatal(err)
		}
		emptyScreen := ptyd.Screen{Lines: strings.Split(strings.TrimRight(string(bEmpty), "\n"), "\n"), CursorX: 3, CursorY: 18}

		var mu sync.Mutex
		screenFn := func() ptyd.Screen { return draftScreen }
		old := resumeScreen
		resumeScreen = func(*Server, string) (ptyd.Screen, error) {
			mu.Lock()
			fn := screenFn
			mu.Unlock()
			return fn(), nil
		}
		t.Cleanup(func() { resumeScreen = old })
		setScreen := func(s ptyd.Screen) {
			mu.Lock()
			screenFn = func() ptyd.Screen { return s }
			mu.Unlock()
		}

		run, log := otherAgent(t, e, ws, a, "Gemini CLI", "gemini", "")

		// Single-line active draft: paste-only delivers directly.
		const img1 = "/tmp/uploads/gemini-one.png "
		var res DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": img1, "submit": false, "source": "paste-image", "when": "auto",
		}, &res)
		if !res.Delivered || len(res.Queue.Items) != 0 {
			t.Fatalf("paste-only into Gemini draft did not deliver: %+v", res)
		}
		want := ps + img1 + pe
		waitLog(t, log, want)

		// Multi-line active draft: paste-only also delivers directly.
		setScreen(multiDraftScreen)
		const img2 = "/tmp/uploads/gemini-two.png "
		res = DeliverResult{}
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": img2, "submit": false, "source": "paste-image", "when": "auto",
		}, &res)
		if !res.Delivered || len(res.Queue.Items) != 0 {
			t.Fatalf("paste-only into Gemini multi-line draft did not deliver: %+v", res)
		}
		want += ps + img2 + pe
		waitLog(t, log, want)

		// Dialog on screen: paste-only refuses when=now and queues when=auto.
		setScreen(dialogScreen)
		if w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "/tmp/uploads/blocked.png ", "submit": false, "source": "paste-image", "when": "now",
		}, bearer); w.Code != http.StatusConflict {
			t.Fatalf("when=now paste-only into Gemini dialog was not refused: %d %s", w.Code, w.Body)
		}
		var dialogRes DeliverResult
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "/tmp/uploads/queued-during-dialog.png ", "submit": false, "source": "paste-image", "when": "auto",
		}, &dialogRes)
		if dialogRes.Delivered || dialogRes.Item == nil {
			t.Fatalf("when=auto paste-only into Gemini dialog must queue: %+v", dialogRes)
		}
		e.api(http.MethodDelete, "/api/agents/"+run+"/queue/"+dialogRes.Item.ID, nil, nil)
		stayLog(t, log, want, 150*time.Millisecond)

		// Active draft: submit=true still queues and waits until box is empty.
		setScreen(draftScreen)
		res = DeliverResult{}
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{
			"text": "完整消息", "submit": true, "when": "auto",
		}, &res)
		if res.Delivered || len(res.Queue.Items) != 1 {
			t.Fatalf("submit=true into Gemini draft must wait: %+v", res)
		}
		stayLog(t, log, want, 200*time.Millisecond)

		// Once box is empty and echoes pasted text, queued submit goes out with Enter.
		mu.Lock()
		screenFn = func() ptyd.Screen {
			in, _ := os.ReadFile(log)
			if i := strings.LastIndex(string(in), ps+"完整消息"+pe); i >= 0 && !strings.Contains(string(in[i:]), "\r") {
				lines := append([]string(nil), emptyScreen.Lines...)
				lines[18] = " > 完整消息"
				return ptyd.Screen{Lines: lines, CursorX: 11, CursorY: 18}
			}
			return emptyScreen
		}
		mu.Unlock()
		want += ps + "完整消息" + pe + "\r"
		waitLog(t, log, want)
	})

	t.Run("unmanaged terminal input", func(t *testing.T) {
		bDraft, err := os.ReadFile(filepath.Join("..", "agent", "providers", "testdata", "gemini-0.59", "2-draft.txt"))
		if err != nil {
			t.Fatal(err)
		}
		draftScreen := ptyd.Screen{Lines: strings.Split(strings.TrimRight(string(bDraft), "\n"), "\n"), CursorX: 18, CursorY: 18}
		bDialog, err := os.ReadFile(filepath.Join("..", "agent", "providers", "testdata", "gemini-0.59", "3-dialog.txt"))
		if err != nil {
			t.Fatal(err)
		}
		dialogScreen := ptyd.Screen{Lines: strings.Split(strings.TrimRight(string(bDialog), "\n"), "\n"), CursorX: 3, CursorY: 28}

		bin := filepath.Dir(e.s.Exe)
		hand := filepath.Join(t.TempDir(), "hand-gemini.log")
		writeExec(t, filepath.Join(bin, "gemini"), "#!/bin/sh\nstty raw -echo\ncat >> "+hand+"\n")
		var v terminalView
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &v)
		e.api(http.MethodPost, "/api/terminals/"+v.ID+"/input", map[string]any{"data": filepath.Join(bin, "gemini") + "\n"}, nil)
		waitUnmanaged(t, e, v.ID, func(u *terminalUnmanaged) bool { return u.Engine == "other" })
		waitFile(t, hand)

		stubScreen(t, draftScreen, nil)
		paste := ps + "/tmp/uploads/hand.png " + pe
		if w := e.do(http.MethodPost, "/api/terminals/"+v.ID+"/input", map[string]any{
			"data": paste, "submit": false, "guard": true,
		}, bearer); w.Code != http.StatusOK {
			t.Fatalf("hand-started Gemini paste-only into draft failed: %d %s", w.Code, w.Body)
		}
		waitLog(t, hand, paste)

		// submit=true still refused while draft is present.
		if w := e.do(http.MethodPost, "/api/terminals/"+v.ID+"/input", map[string]any{
			"data": ps + "hello" + pe, "submit": true, "guard": true,
		}, bearer); w.Code != http.StatusConflict {
			t.Fatalf("hand-started Gemini submit=true into draft was not refused: %d %s", w.Code, w.Body)
		}

		// Dialog still refuses paste-only with code="dialog".
		stubScreen(t, dialogScreen, nil)
		quickRefused(t, e.do(http.MethodPost, "/api/terminals/"+v.ID+"/input", map[string]any{
			"data": ps + "/tmp/uploads/blocked.png " + pe, "submit": false, "guard": true,
		}, bearer), "dialog")
		stayLog(t, hand, paste, 150*time.Millisecond)
	})
}
