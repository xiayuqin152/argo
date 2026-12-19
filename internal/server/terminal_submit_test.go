package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/ptyd"
)

// A paste typed into a terminal with submit (quick commands into an Agent
// TUI, ED-1) and its Enter are two writes, the Enter after the wait of the
// CLI that reads them: Gemini CLI turns an Enter that arrives with the paste
// into a newline.
func TestTerminalInputSubmitWaitsForTheCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	timing := fastTiming()
	timing.EnterDelay = 2 * time.Second // CLIs other than Claude Code / Codex
	e := newEnvWith(t, timing)
	a, _ := e.repos()
	ws := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	paste := ps + "make check" + pe

	// recorder starts a CLI named cli in a new plain terminal: it shows an
	// empty input box, records n bytes of raw input into the returned log,
	// then runs after. The log exists once the tty is raw.
	recorder := func(t *testing.T, cli string, n int, after string) (term, log string) {
		t.Helper()
		log = filepath.Join(e.home, cli+".log")
		writeExec(t, filepath.Join(bin, cli), "#!/bin/sh\nprintf '\\n❯ '\nstty raw -echo\ndd bs=1 count="+strconv.Itoa(n)+" status=none > \""+log+"\"\n"+after)
		var v terminalView
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &v)
		e.api(http.MethodPost, "/api/terminals/"+v.ID+"/input", map[string]any{"data": filepath.Join(bin, cli) + "\n"}, nil)
		waitFile(t, log)
		return v.ID, log
	}
	submit := func(term string) <-chan int {
		done := make(chan int, 1)
		go func() {
			done <- e.do(http.MethodPost, "/api/terminals/"+term+"/input", map[string]any{"data": paste, "submit": true}, bearer).Code
		}()
		return done
	}

	t.Run("gemini waits the long delay", func(t *testing.T) {
		term, log := recorder(t, "gemini", len(paste)+1, "sleep 60\n")
		// A Gemini typed by hand is typed into at its empty box only
		// (BG57-02): its real screen, the draft drawn from what it received.
		newGeminiScreens(t, "1-empty").set("1-empty", log)
		waitUnmanaged(t, e, term, func(u *terminalUnmanaged) bool { return u.Engine == "other" })
		done := submit(term)
		waitLog(t, log, paste) // the paste is in, its Enter is not
		waitLog(t, log, paste+"\r")
		if code := <-done; code != http.StatusOK {
			t.Fatalf("submit: %d", code)
		}
	})

	// The Enter of Claude Code and Codex follows within KnownEnterDelay, both
	// for a CLI typed by hand and for a managed run.
	fast := func(t *testing.T, term, log string) {
		t.Helper()
		start := time.Now()
		if code := <-submit(term); code != http.StatusOK {
			t.Fatalf("submit: %d", code)
		}
		if took := time.Since(start); took >= timing.EnterDelay {
			t.Fatalf("submit took %v: the Enter waited the delay of other CLIs", took)
		}
		waitLog(t, log, paste+"\r")
	}
	t.Run("claude typed by hand", func(t *testing.T) {
		term, log := recorder(t, "claude", len(paste)+1, "sleep 60\n")
		waitUnmanaged(t, e, term, func(u *terminalUnmanaged) bool { return u.Engine == "claude" })
		fast(t, term, log)
	})
	t.Run("managed claude run", func(t *testing.T) {
		fakeAgent(t, e)
		promptAgent(t, e)
		term, m := notificationAgent(t, e, ws, a)
		fast(t, term.ID, filepath.Join(e.home, "input-"+m.ID))
	})

	// The terminal ends between the paste and the Enter: the request fails
	// visibly and nothing more is written.
	t.Run("terminal ends before the Enter", func(t *testing.T) {
		term, log := recorder(t, "gemini-exit", len(paste), "kill -KILL $PPID\n")
		if code := <-submit(term); code != http.StatusConflict && code != http.StatusNotFound {
			t.Fatalf("submit into a terminal that ended: %d", code)
		}
		waitLog(t, log, paste)
	})
}

// A quick command never answers a dialog of a managed run (D69, BG12-01):
// with a permission prompt or a question open nothing is written, and a
// dialog that opens between the paste and its Enter keeps the Enter back.
// Once the user answered in the terminal, the next send goes through.
func TestTerminalSubmitNeverAnswersAWaitingAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: 20 * time.Millisecond, KnownEnterDelay: time.Second})
	promptAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	paste := ps + "make check" + pe
	submit := func(term string) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, "/api/terminals/"+term+"/input", map[string]any{"data": paste, "submit": true}, bearer)
	}
	refused := quickRefused
	for name, open := range map[string]func(model.Manifest){
		"permission": func(m model.Manifest) { permissionQuestion(t, m, "p1") },
		"question":   func(m model.Manifest) { askQuestion(t, m, "q1") },
	} {
		t.Run(name+" open before the send", func(t *testing.T) {
			term, m := notificationAgent(t, e, ws, a)
			open(m)
			w := submit(term.ID)
			refused(t, w, "dialog")
			assertNotSent(t, w, true)
			stayNotificationInput(t, e, m.ID, "")
		})
	}
	t.Run("permission opens before the Enter", func(t *testing.T) {
		term, m := notificationAgent(t, e, ws, a)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- submit(term.ID) }()
		waitNotificationInput(t, e, m.ID, paste)
		permissionQuestion(t, m, "p2")
		w := <-done
		refused(t, w, "dialog_enter")
		assertNotSent(t, w, false)
		stayNotificationInput(t, e, m.ID, paste)
	})
	t.Run("answered in the terminal", func(t *testing.T) {
		term, m := notificationAgent(t, e, ws, a)
		permissionQuestion(t, m, "p3")
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "1"}, nil)
		if w := submit(term.ID); w.Code != http.StatusOK {
			t.Fatalf("submit after the answer: %d %s", w.Code, w.Body)
		}
		waitNotificationInput(t, e, m.ID, "1"+paste+"\r")
	})
}

// quickRefused checks a 409 of the quick-command guard and its code: "dialog"
// when a dialog kept everything back, "dialog_enter" when it kept the Enter
// back (FT142-02), "guard" for any other refusal of the guard (BG205-01).
func quickRefused(t *testing.T, w *httptest.ResponseRecorder, code string) {
	t.Helper()
	var body struct {
		Error   string
		Code    string
		NotSent *bool `json:"notSent"`
	}
	json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusConflict || body.Code != code || body.Error == "" {
		t.Fatalf("quick input refused: %d %s, want code %q", w.Code, w.Body, code)
	}
}

func assertNotSent(t *testing.T, w *httptest.ResponseRecorder, want bool) {
	t.Helper()
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	got, present := body["notSent"]
	if want {
		if !present || got != true {
			t.Fatalf("expected notSent:true in %d %s", w.Code, w.Body)
		}
	} else if present {
		t.Fatalf("expected notSent omitted in %d %s", w.Code, w.Body)
	}
}

// promptAgent makes the Fake CC profile a CLI at its empty input box that
// records its raw input like notificationEnv's. It draws only once the tty
// is raw: an Enter that arrives earlier would be read as "\n".
func promptAgent(t *testing.T, e *env) {
	t.Helper()
	write(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nstty raw -echo\nprintf 'notify-ready\\r\\n❯ '\nexec cat > \"$HOME/input-$LOOM_RUN_ID\"\n")
}

// stayNotificationInput checks that run's captured input stays want.
func stayNotificationInput(t *testing.T, e *env, run, want string) {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	if got, _ := os.ReadFile(filepath.Join(e.home, "input-"+run)); string(got) != want {
		t.Fatalf("agent input = %q, want %q", got, want)
	}
}

// firstLine is the first non-blank line of a screen, trimmed: the text a test
// waits for to know the terminal has shown it.
func firstLine(screen string) string {
	for _, line := range strings.Split(screen, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			return s
		}
	}
	return ""
}

// Quick commands into an Agent CLI that loom has no native record of (typed
// by hand, or a run without hooks such as Codex approvals) read its screen
// before each write (BG20-03): a dialog on screen, or the cursor off the
// input box of Claude Code / Codex, refuses the write, with or without
// submit. Real dialog rows: TestDialogShown.
func TestTerminalQuickInputReadsTheScreen(t *testing.T) {
	if isolate(t) {
		return
	}
	timing := fastTiming()
	timing.EnterDelay, timing.KnownEnterDelay = time.Second, time.Second
	e := newEnvWith(t, timing)
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	paste := ps + "make check" + pe
	const (
		prompt = "\n❯ "
		dialog = "\n Do you want to proceed?\n ❯ 1. Yes\n   2. No"
		gemini = "\n│ ● 1. Allow once   │\n│   2. Allow for this session │"
	)
	// cli draws first, records n bytes of raw input, draws then, records
	// the rest. The log exists once the tty is raw.
	cli := func(t *testing.T, name, first string, n int, then string) (term, log string) {
		t.Helper()
		dir := filepath.Join(bin, strings.ReplaceAll(t.Name(), "/", "-"))
		log = filepath.Join(dir, "input.log")
		write(t, filepath.Join(dir, name+".1"), first)
		write(t, filepath.Join(dir, name+".2"), then)
		writeExec(t, filepath.Join(dir, name), "#!/bin/sh\ncat \"$0.1\"\nstty raw -echo\ndd bs=1 count="+strconv.Itoa(n)+" status=none > \""+log+"\"\ncat \"$0.2\"\ncat >> \""+log+"\"\n")
		var v terminalView
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &v)
		e.api(http.MethodPost, "/api/terminals/"+v.ID+"/input", map[string]any{"data": filepath.Join(dir, name) + "\n"}, nil)
		waitFile(t, log)
		waitUnmanaged(t, e, v.ID, func(*terminalUnmanaged) bool { return true })
		// The log says the CLI drew its screen into the tty, not that ptyd has
		// read it: a quick input sent before that sees a blank screen.
		waitScreen(t, e, v.ID, firstLine(first))
		return v.ID, log
	}
	send := func(term string, body map[string]any) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, "/api/terminals/"+term+"/input", body, bearer)
	}
	refused := quickRefused
	submit := map[string]any{"data": paste, "submit": true}
	pasteOnly := map[string]any{"data": paste, "guard": true}

	// code "dialog" only where a dialog was seen; a CLI off its input box is
	// "guard", in loomd's own words (BG205-01).
	for _, tc := range []struct {
		name, cli, screen, code string
		body                    map[string]any
	}{
		{"claude dialog, submit", "claude", dialog, "dialog", submit},
		{"claude dialog, paste only", "claude", dialog, "dialog", pasteOnly},
		{"claude starting, no input box", "claude", "\nstarting…", "guard", submit},
		{"gemini dialog, submit", "gemini", gemini, "dialog", submit},
		// Its own recogniser sees no empty box and no dialog: loading.
		{"gemini not at its box yet", "gemini", "\n  loading…", "guard", submit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term, log := cli(t, tc.cli, tc.screen, 1, "")
			w := send(term, tc.body)
			refused(t, w, tc.code)
			assertNotSent(t, w, true)
			stayLog(t, log, "", 200*time.Millisecond)
		})
	}
	// At the input box, also below an answer that asks a question (BG43-01).
	for name, screen := range map[string]string{
		"claude at its input box":       prompt,
		"claude below an asking answer": "\n● Done. Do you want to also update the tests?" + prompt,
	} {
		t.Run(name, func(t *testing.T) {
			term, log := cli(t, "claude", screen, len(paste), "")
			if w := send(term, pasteOnly); w.Code != http.StatusOK {
				t.Fatalf("paste at the input box: %d %s", w.Code, w.Body)
			}
			waitLog(t, log, paste)
		})
	}
	t.Run("claude dialog opens before the Enter", func(t *testing.T) {
		term, log := cli(t, "claude", prompt, len(paste), dialog)
		w := send(term, submit)
		refused(t, w, "dialog_enter")
		assertNotSent(t, w, false)
		stayLog(t, log, paste, 200*time.Millisecond)
	})
	t.Run("claude leaves its input box before the Enter", func(t *testing.T) {
		term, log := cli(t, "claude", prompt, len(paste), "\n  working…")
		w := send(term, submit)
		refused(t, w, "guard")
		assertNotSent(t, w, false)
		stayLog(t, log, paste, 200*time.Millisecond)
	})
	// A CLI without hooks whose box Loom cannot read (OpenCode, typed by
	// hand) gets the paste only: its refusal is "guard" in loomd's words;
	// with a dialog on its screen it gets nothing, as a "dialog" (BG205-01
	// after the fix/cli-more merge).
	t.Run("opencode typed by hand: Enter kept back", func(t *testing.T) {
		term, log := cli(t, "opencode", "\n> ", len(paste), "")
		w := send(term, submit)
		refused(t, w, "guard")
		if !strings.Contains(w.Body.String(), "认不出它的输入框") {
			t.Fatalf("Argo's reason is lost: %s", w.Body)
		}
		stayLog(t, log, paste, 200*time.Millisecond)
	})
	t.Run("opencode typed by hand at a dialog", func(t *testing.T) {
		term, log := cli(t, "opencode", gemini, 1, "")
		refused(t, send(term, submit), "dialog")
		stayLog(t, log, "", 200*time.Millisecond)
	})
	// The screen cannot be read: refused with that reason, not as a dialog.
	t.Run("screen unreadable", func(t *testing.T) {
		term, log := cli(t, "claude", prompt, 1, "")
		read := resumeScreen
		resumeScreen = func(*Server, string) (ptyd.Screen, error) { return ptyd.Screen{}, errors.New("screen op failed") }
		defer func() { resumeScreen = read }()
		w := send(term, submit)
		refused(t, w, "guard")
		if !strings.Contains(w.Body.String(), "screen op failed") {
			t.Fatalf("the reason is lost: %s", w.Body)
		}
		stayLog(t, log, "", 200*time.Millisecond)
	})
	// Managed runs without hooks: Codex approvals, and Gemini CLI (engine
	// other) at its approval box, whose one Enter runs the tool (BG32-01).
	for _, tc := range []struct{ engine, rows string }{
		{"codex", "\n › 1. Yes, proceed (y)\n   2. No (esc)"},
		{"other", "\n│ Allow execution of [Shell]?          │\n│ ● 1. Allow once                      │\n│   2. Allow for this session          │\n│   3. No, suggest changes (esc)       │"},
	} {
		t.Run("managed "+tc.engine+" run at its approval", func(t *testing.T) {
			exe, name := filepath.Dir(e.s.Exe), "fake"+tc.engine
			write(t, filepath.Join(exe, name+".1"), tc.rows)
			// No exec: the CLI stays the foreground process loom recognises.
			writeExec(t, filepath.Join(exe, name), "#!/bin/sh\ncat \"$0.1\"\nstty raw -echo\ncat > \"$HOME/"+name+".log\"\n")
			write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake","engine":"`+tc.engine+`","command":"`+name+`"}]}`)
			var term terminalView
			e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake"}, &term)
			log := filepath.Join(e.home, name+".log")
			waitFile(t, log)
			rows := strings.Split(strings.TrimSpace(tc.rows), "\n")
			waitScreen(t, e, term.ID, strings.TrimSpace(rows[len(rows)-1]))
			refused(t, send(term.ID, submit), "dialog")
			stayLog(t, log, "", 200*time.Millisecond)
		})
	}
}

// The page never types into a dialog of an Agent CLI for the user (D69,
// BG196-01..03). A raw page write (program) into an Agent terminal is
// refused whatever is on screen; the message queue reads the screen too, so
// a Codex approval that leaves no native record keeps 「继续」 and its Enter
// back: queued for auto, refused for now, and a dialog that opens after the
// paste keeps only the Enter back without pasting twice.
func TestPageWritesNeverAnswerAnAgentDialog(t *testing.T) {
	if isolate(t) {
		return
	}
	timing := fastTiming()
	timing.KnownEnterDelay = time.Second
	e := newEnvWith(t, timing)
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	const (
		prompt   = "\n› "
		approval = "\n › 1. Yes, proceed (y)\n   2. No (esc)"
	)
	paste := ps + "继续" + pe
	// codex starts a managed Codex run that draws first, records n bytes of
	// raw input, draws then, and records the rest.
	codex := func(t *testing.T, first string, n int, then string) (run, term, log string) {
		t.Helper()
		exe, name := filepath.Dir(e.s.Exe), "fake-"+strings.ReplaceAll(t.Name(), "/", "-")
		log = filepath.Join(e.home, name+".log")
		write(t, filepath.Join(exe, name+".1"), first)
		write(t, filepath.Join(exe, name+".2"), then)
		writeExec(t, filepath.Join(exe, name), "#!/bin/sh\ncat \"$0.1\"\nstty raw -echo\ndd bs=1 count="+strconv.Itoa(n)+" status=none > \""+log+"\"\ncat \"$0.2\"\ncat >> \""+log+"\"\n")
		write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake","engine":"codex","command":"`+name+`"}]}`)
		var v terminalView
		e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake"}, &v)
		waitFile(t, log)
		return v.Agent.Run, v.ID, log
	}
	post := func(url string, body map[string]any) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, url, body, bearer)
	}
	refused := func(t *testing.T, w *httptest.ResponseRecorder, want string) {
		t.Helper()
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("want 409 %q: %d %s", want, w.Code, w.Body)
		}
	}

	t.Run("program write into an Agent terminal", func(t *testing.T) {
		_, term, log := codex(t, prompt, 1, "")
		refused(t, post("/api/terminals/"+term+"/input", map[string]any{"data": "继续\r", "program": true}), "发给 Agent")
		stayLog(t, log, "", 200*time.Millisecond)
	})
	t.Run("program write into a plain shell", func(t *testing.T) {
		var v terminalView
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &v)
		out := filepath.Join(e.home, "shell-program.txt")
		if w := post("/api/terminals/"+v.ID+"/input", map[string]any{"data": "echo ok > " + out + "\n", "program": true}); w.Code != http.StatusOK {
			t.Fatalf("program write into a shell: %d %s", w.Code, w.Body)
		}
		waitFile(t, out)
	})
	t.Run("deliver at an approval", func(t *testing.T) {
		run, _, log := codex(t, prompt+approval, 1, "")
		url := "/api/agents/" + run + "/queue"
		refused(t, post(url, map[string]any{"text": "继续", "submit": true, "when": "now"}), "画面上有对话框")
		var res DeliverResult
		e.api(http.MethodPost, url, map[string]any{"text": "继续", "submit": true, "source": "heal"}, &res)
		if res.Delivered || len(res.Queue.Items) != 1 || !strings.Contains(res.Queue.Hold, "画面上有对话框") {
			t.Fatalf("auto delivery at an approval: %+v", res)
		}
		refused(t, post(url+"/flush", map[string]any{}), "画面上有对话框") // 「立即发送」
		stayLog(t, log, "", 300*time.Millisecond)
		if v := getQueue(t, e, run); len(v.Items) != 1 {
			t.Fatalf("a refused message left the queue: %+v", v.Items)
		}
	})
	t.Run("approval opens before the Enter", func(t *testing.T) {
		run, _, log := codex(t, prompt, len(paste), approval)
		url := "/api/agents/" + run + "/queue"
		refused(t, post(url, map[string]any{"text": "继续", "submit": true, "when": "now"}), "回车没有发送")
		stayLog(t, log, paste, 300*time.Millisecond)
		if v := getQueue(t, e, run); len(v.Items) != 0 {
			t.Fatalf("a pasted message stayed queued: %+v", v.Items)
		}
	})
	// The same from the queue's delivery loop: pasted once, out of the queue.
	t.Run("approval opens before the Enter of a queued message", func(t *testing.T) {
		run, _, log := codex(t, prompt, len(paste), approval)
		e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "继续", "submit": true, "when": "queue"}, nil)
		waitLog(t, log, paste)
		stayLog(t, log, paste, 300*time.Millisecond)
		if v := getQueue(t, e, run); len(v.Items) != 0 {
			t.Fatalf("a pasted message stayed queued: %+v", v.Items)
		}
	})
}

func TestTerminalSubmitReleaseHelper(t *testing.T) {
	socket := os.Getenv("LOOM_TEST_RELEASE_SOCKET")
	if socket == "" {
		return
	}
	n, err := strconv.Atoi(os.Getenv("LOOM_TEST_RELEASE_BYTES"))
	if err != nil || n <= 0 {
		t.Fatalf("bad LOOM_TEST_RELEASE_BYTES: %v", err)
	}
	os.Stdout.WriteString("notify-ready\r\n❯ ")
	buf := make([]byte, n)
	if _, err := io.ReadFull(os.Stdin, buf); err != nil {
		t.Fatalf("read paste: %v", err)
	}
	capture := filepath.Join(os.Getenv("HOME"), "input-"+os.Getenv("LOOM_RUN_ID"))
	if err := os.WriteFile(capture, buf, 0600); err != nil {
		t.Fatalf("write capture: %v", err)
	}
	if _, _, err := (&ptyd.Client{Socket: socket}).ReleaseAgent(os.Getenv("LOOM_TERMINAL_ID")); err != nil {
		t.Fatalf("release agent: %v", err)
	}
	if marker := os.Getenv("LOOM_TEST_RELEASE_MARKER"); marker != "" {
		_ = os.WriteFile(marker, []byte("ok"), 0600)
	}
	time.Sleep(time.Minute)
}

// When a managed agent releases into a shell between the paste write and its
// delayed Enter, writeAgentInput returns errHeld on the Enter write. Because
// the paste bytes were already written to the PTY, the 409 response must omit
// notSent while non-HTTP callers still match errHeld via errors.As.
func TestTerminalSubmitPostPasteReleaseOmitsNotSent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: 20 * time.Millisecond, KnownEnterDelay: time.Second})
	a, _ := e.repos()
	ws := e.workspace(a)
	paste := ps + "make check" + pe
	marker := filepath.Join(e.home, "released")
	write(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"),
		"#!/bin/sh\nstty raw -echo\nLOOM_REPLY_HOOK_CHILD=1 LOOM_TEST_RELEASE_SOCKET="+strconv.Quote(e.s.PTY.Socket)+
			" LOOM_TEST_RELEASE_BYTES="+strconv.Itoa(len(paste))+
			" LOOM_TEST_RELEASE_MARKER="+strconv.Quote(marker)+
			" exec "+strconv.Quote(os.Args[0])+" -test.run=^TestTerminalSubmitReleaseHelper$\n")
	term, m := notificationAgent(t, e, ws, a)

	w := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": paste, "submit": true}, bearer)
	waitFile(t, marker)
	if w.Code != http.StatusConflict {
		t.Fatalf("post-paste identity change status = %d %s, want 409", w.Code, w.Body)
	}
	assertNotSent(t, w, false)
	if !strings.Contains(w.Body.String(), "原 Agent 已退出或启动身份已变化") {
		t.Fatalf("post-paste identity change body = %s, want errHeld message", w.Body)
	}
	stayNotificationInput(t, e, m.ID, paste)

	// Verify non-HTTP callers inspecting errHeld via errors.As still match postPasteErr.
	var held errHeld
	if !errors.As(postPasteErr{errHeld{"held"}}, &held) || held.msg != "held" {
		t.Fatalf("postPasteErr failed to unwrap to errHeld: %+v", held)
	}
}

func TestTerminalSubmitProgramInputAndBadRequestSetNotSent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term, _ := notificationAgent(t, e, ws, a)

	// Missing data field -> 400 with notSent:true.
	w := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"submit": true}, bearer)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing data status = %d %s, want 400", w.Code, w.Body)
	}
	assertNotSent(t, w, true)

	// program:true against an Agent terminal -> 409 with code="program_input" and notSent:true.
	w = e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "/tmp/a.png", "program": true}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("program_input status = %d %s, want 409", w.Code, w.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != "program_input" || body["notSent"] != true || body["error"] != errProgramInput.Error() {
		t.Fatalf("program_input body = %s, want code=program_input, notSent=true, exact error", w.Body.String())
	}

	// Non-existent terminal -> 404 with notSent:true.
	w = e.do(http.MethodPost, "/api/terminals/missing/input", map[string]any{"data": "hello", "submit": true}, bearer)
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing terminal status = %d %s, want 404", w.Code, w.Body)
	}
	assertNotSent(t, w, true)
}

