package server

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeStatusCLI is a hand-started "claude" that prints the sequences Claude
// Code 2.1.318 printed in the capture (osc_signals report) on command:
// `work` (9;4;3 progress + working), `ask` (blocked), `done` (done + 9;4;0),
// `note` (a real OSC 9 notification), `quit` (exit without clearing, like a
// crash). With "blocked" as $1 it reports blocked before anything else.
const fakeStatusCLI = `#!/bin/sh
st() { printf '\033]7501;state=%s:app=claude-code%s\033\\' "$1" "$2"; }
[ -n "$HAND_TRANSCRIPT" ] && exec 3>>"$HAND_TRANSCRIPT"
mark=❯
[ "$HAND_ENGINE" = codex ] && mark=›
paste_start=$(printf '\033[200~')
paste_end=$(printf '\033[201~')
draw() { printf '\033[2J\033[HPSREADY\r\n%s\r\n%s ' "$1" "$mark"; }
[ "$1" = blocked ] && st blocked :kind=permission
printf 'PS''READY\n%s ' "$mark"
while IFS= read -r line; do
  line=${line#"$paste_start"}
  line=${line%"$paste_end"}
  case "$line" in
    work) printf '\033]9;4;3;\007'; st working ;;
    ask) st blocked :kind=permission ;;
    done) st done; printf '\033]9;4;0;\007' ;;
    progress) printf '\033]9;4;3;\007' ;;
    note) printf '\033]9;needs you\007' ;;
    question) draw '是否同意终止？'; printf '\033]9;needs you\007' ;;
    blocked-question) draw '是否同意终止？'; st blocked :kind=question ;;
    permission) printf '\033[2J\033[HDo you want to proceed?\r\n%s 1. Yes\r\n  2. No\r\nEsc to cancel' "$mark"; st blocked :kind=permission ;;
    work-silent) draw '• Working (13s • esc to interrupt)' ;;
    idle-silent) draw '处理完成。' ;;
    quit) exit 0 ;;
  esac
done
`

func waitScreen(t *testing.T, e *env, id, text string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if sc, err := e.s.PTY.Screen(id); err == nil && strings.Contains(strings.Join(sc.Lines, "\n"), text) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal %s never showed %q", id, text)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func stateIs(st, text string) func(*terminalUnmanaged) bool {
	return func(u *terminalUnmanaged) bool { return u.Engine == "claude" && u.State == st && u.StateText == text }
}

// UX-C01 chain: a hand-started CLI's OSC 7501 reports reach the unmanaged
// terminal state through loomd's stream reader, including a report already in
// the replay when loomd first looks (a loomd restart), and a report from a CLI
// that has since exited never sticks to the next one.
func TestTerminalUnmanagedProgramStatus(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	writeExec(t, filepath.Join(bin, "claude"), fakeStatusCLI)

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	input := func(s string) {
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": s + "\n"}, nil)
	}
	input(filepath.Join(bin, "claude") + " blocked")
	// The report is printed before loomd ever looks at the terminal: the
	// first view reads it from the replay.
	waitScreen(t, e, term.ID, "PSREADY")
	got := waitUnmanaged(t, e, term.ID, stateIs("waiting", "等你回答"))
	if got.State != "waiting" || got.StateText != "等你回答" || got.Attention != 5 {
		t.Fatalf("replayed blocked report: %+v", got)
	}

	input("work")
	got = waitUnmanaged(t, e, term.ID, stateIs("working", "运行中"))
	if got.Attention != 1 || got.StateAt.IsZero() {
		t.Fatalf("working: %+v", got)
	}
	input("ask")
	waitUnmanaged(t, e, term.ID, stateIs("waiting", "等你回答"))
	input("done")
	waitUnmanaged(t, e, term.ID, stateIs("done", "已完成"))

	// The CLI exits without clearing its report; the next one has said
	// nothing yet and must not inherit 已完成 (or an older 等你回答).
	input("quit")
	waitNotUnmanaged(t, e, term.ID)
	input(filepath.Join(bin, "claude"))
	got = waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Engine == "claude" })
	if got.StateText == "已完成" || got.StateText == "等你回答" {
		t.Fatalf("report of the exited CLI stuck to the new one: %+v", got)
	}
}

// UX-C01: OSC 9;4 is progress. A CLI that sends it at every turn (Claude
// Code under Ghostty/iTerm2) is 运行中, never 等你回答; a real OSC 9
// notification still is.
func TestTerminalUnmanagedProgressIsNotNeedsYou(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	writeExec(t, filepath.Join(bin, "claude"), fakeStatusCLI)

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	input := func(s string) {
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": s + "\n"}, nil)
	}
	input(filepath.Join(bin, "claude"))
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Engine == "claude" })
	input("progress")
	waitScreen(t, e, term.ID, "progress")
	// Several reads after the progress arrived: none may say 等你回答.
	for i := 0; i < 10; i++ {
		var v terminalView
		e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &v)
		if v.Unmanaged == nil || v.Unmanaged.State == "waiting" {
			t.Fatalf("progress read as needs-you: %+v", v.Unmanaged)
		}
		time.Sleep(50 * time.Millisecond)
	}
	input("note")
	waitUnmanaged(t, e, term.ID, stateIs("waiting", "等你回答"))
}
