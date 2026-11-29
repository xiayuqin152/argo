package ptyd

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

const captureStateOSC = "\x1b]133;LoomCommandTextState;"

func commandTextWire(command, source string) string {
	wire := "\x1b]133;A\x07\x1b]133;E;" + command + "\x07"
	if source != "" {
		wire += captureStateOSC + source + "\x07"
	}
	return wire + "\x1b]133;C\x07\x1b]133;D;0\x07"
}

func commandTextBlock(t *testing.T, chunks ...string) Block {
	t.Helper()
	v := newVT()
	var log blockLog
	for _, chunk := range chunks {
		v.Feed([]byte(chunk))
		for _, mark := range v.marks {
			log.apply(mark, time.Unix(1000, 0))
		}
	}
	if len(log.list) == 0 {
		t.Fatal("no block captured")
	}
	return log.list[len(log.list)-1]
}

func TestCommandTextCaptureStates(t *testing.T) {
	cases := []struct{ command, source, text, state string }{
		{"echo 中文", "complete", "echo 中文", "complete"},
		{"echo 中文", "", "echo 中文", ""},
		{"echo 中文", "future-state", "echo 中文", ""},
		{"echo 中文", "normalized", "echo 中文", "normalized"},
		{"echo 中文", "truncated", "echo 中文", "truncated"},
		{" echo hi ", "complete", "echo hi", "normalized"},
		{"printf\t中文\n", "complete", "printf 中文", "normalized"},
		{"a\u0085b\x7f\xffc", "complete", "a b �c", "normalized"},
	}
	for _, c := range cases {
		b := commandTextBlock(t, commandTextWire(c.command, c.source))
		if b.Command != c.text || b.CommandTextState != c.state {
			t.Fatalf("capture %q/%q: text %q state %q", c.command, c.source, b.Command, b.CommandTextState)
		}
	}
	for cut := 2045; cut <= 2048; cut++ {
		prefix := strings.Repeat("中", cut/3) + strings.Repeat("x", cut%3)
		b := commandTextBlock(t, commandTextWire(prefix+"😀tail", "complete"))
		full := commandTextBlock(t, commandTextWire(prefix, "complete"))
		legacy := commandTextBlock(t, commandTextWire(prefix, ""))
		if b.Command != prefix || !utf8.ValidString(b.Command) || b.CommandTextState != "truncated" {
			t.Fatalf("cut %d: %+v", cut, b)
		}
		if full.Command != b.Command || full.CommandTextState != "complete" || legacy.CommandTextState != "" {
			t.Fatalf("same text needs distinct provenance, cut %d: full=%+v legacy=%+v", cut, full, legacy)
		}
	}
}

func TestCommandTextVTBoundariesAndReset(t *testing.T) {
	wire := commandTextWire("printf 中文😀", "complete")
	for split := 0; split <= len(wire); split++ {
		b := commandTextBlock(t, wire[:split], wire[split:])
		if b.Command != "printf 中文😀" || b.CommandTextState != "complete" {
			t.Fatalf("split %d: %+v", split, b)
		}
	}
	st := strings.ReplaceAll(wire, "\x07", "\x1b\\")
	if b := commandTextBlock(t, st); b.CommandTextState != "complete" {
		t.Fatalf("ST terminators: %+v", b)
	}
	old := "\x1b]133;A\x07\x1b]133;E;old\x07" + captureStateOSC + "complete\x07"
	for name, next := range map[string]string{
		"E resets source":   "\x1b]133;E;new\x07",
		"A cancels pending": "\x1b]133;A\x07",
		"overlong E":        "\x1b]133;E;" + strings.Repeat("x", maxOSC) + "\x07",
		"cancelled E":       "\x1b]133;E;new\x18",
		"aborted E":         "\x1b]133;E;new\x1b[0m",
		"overlong source":   captureStateOSC + strings.Repeat("x", maxOSC) + "\x07",
		"cancelled source":  captureStateOSC + "complete\x1a",
		"malformed source":  captureStateOSC + "bad-state\x07",
	} {
		b := commandTextBlock(t, old, next, "\x1b]133;C\x07")
		if b.CommandTextState == "complete" {
			t.Fatalf("%s inherited stale completeness: %+v", name, b)
		}
	}
	b := commandTextBlock(t, captureStateOSC+"complete\x07", "\x1b]133;E;echo hi\x07\x1b]133;C\x07")
	if b.CommandTextState != "" {
		t.Fatalf("source before E must not apply: %+v", b)
	}
	b = commandTextBlock(t, wire, "\x1b]133;A\x07\x1b]133;C\x07\x1b]133;C\x07")
	if b.Command != "" || b.CommandTextState != "" {
		t.Fatalf("next command inherited metadata: %+v", b)
	}
}

// Evaluate only the actual hook functions over a pipe; fixture commands
// are inserted as history/data, never executed, and no rc/config is loaded.
func shellCapture(t *testing.T, hook, command string) string {
	t.Helper()
	start := strings.Index(hook, "  __loom_cmd() {")
	call := `set -o history; history -c; __loom_hn=0; history -s "$LOOM_CAPTURE_FIXTURE"; __loom_cmd`
	if start < 0 {
		start = strings.Index(hook, "  __loom_preexec() {")
		call = `__loom_preexec '' '' "$LOOM_CAPTURE_FIXTURE"`
	}
	if start < 0 {
		t.Fatal("hook function not found")
	}
	end := strings.Index(hook[start:], "\n  }\n")
	if end < 0 {
		t.Fatal("hook function end not found")
	}
	script := hook[start:start+end+5] + "\n" + call + "\n"
	cmd := exec.Command("/bin/bash", "--noprofile", "--norc")
	cmd.Env = append(os.Environ(), "BASH_ENV=", "HISTFILE=/dev/null", "LC_ALL=C.UTF-8", "LOOM_CAPTURE_FIXTURE="+command)
	cmd.Stdin = strings.NewReader(script)
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("offline shell capture: %v, %q", err, data)
	}
	return string(data)
}

func TestCommandTextShellCapture(t *testing.T) {
	for _, hook := range []struct{ name, script string }{{"bash-history", bashRC}, {"zsh-preexec-common-syntax-via-bash", zshHooks}} {
		t.Run(hook.name, func(t *testing.T) {
			for _, c := range []struct{ command, state string }{
				{`printf '%s\n' "中文 '引号'"`, "complete"},
				{strings.Repeat("x", 1000), "complete"},
				{strings.Repeat("x", 1001), "truncated"},
				{strings.Repeat("中", 1001), "truncated"},
				{"printf\t中文\nnext", "normalized"},
				{"echo hi\n", "normalized"},
				{"echo hi\n\n", "normalized"},
				{"echo \x07\x1bTEXT", "normalized"},
			} {
				stream := shellCapture(t, hook.script, c.command)
				if !strings.Contains(stream, captureStateOSC+c.state+"\x07") {
					t.Fatalf("hook missing actual source state %s: %q", c.state, stream)
				}
				if !strings.Contains(stream, "\x1b]133;C\x07") {
					stream += "\x1b]133;C\x07" // bash's C belongs to PS0
				}
				b := commandTextBlock(t, stream)
				if b.CommandTextState != c.state || b.Command == "" {
					t.Fatalf("hook -> VT -> block lost state: %+v", b)
				}
			}
		})
	}
}

func TestCommandTextEventReplay(t *testing.T) {
	cl := &client{}
	term := &terminal{vt: newVT(), replay: newRing(16384), clients: map[*client]struct{}{cl: {}}}
	term.cond = sync.NewCond(&term.mu)
	wire := commandTextWire("echo 完整", "complete")
	term.replay.Write([]byte(wire))
	term.vt.Feed([]byte(wire))
	term.applyMarksLocked(term.vt.marks)
	if len(cl.events) == 0 {
		t.Fatal("no queued live events")
	}
	last := cl.events[len(cl.events)-1].ev
	encoded, err := json.Marshal(last)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Event
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded.Block.CommandTextState != "complete" {
		t.Fatalf("live event roundtrip: %s, %v", encoded, err)
	}
	snap, _ := term.snapshotLocked(&client{})
	if len(snap.Blocks) != 1 || snap.Blocks[0].CommandTextState != "complete" {
		t.Fatalf("replay snapshot lost state: %+v", snap)
	}
	var legacy Block
	if err := json.Unmarshal([]byte(`{"seq":9,"state":"done","command":"echo old"}`), &legacy); err != nil || legacy.CommandTextState != "" {
		t.Fatalf("old history must stay unknown: %+v, %v", legacy, err)
	}
	if Version != 1 {
		t.Fatal("optional field must not bump the protocol")
	}
}

func TestCommandTextFixtureExport(t *testing.T) {
	type fixture struct {
		Name  string `json:"name"`
		Block Block  `json:"block"`
	}
	var rows []fixture
	appendBlock := func(name string, b Block, state string) {
		if b.CommandTextState != state {
			t.Fatalf("fixture %s: got %q want %q", name, b.CommandTextState, state)
		}
		rows = append(rows, fixture{name, b})
	}
	add := func(name, command, source, state string) {
		b := commandTextBlock(t, commandTextWire(command, source))
		appendBlock(name, b, state)
	}
	addHook := func(name, command, state string) {
		stream := shellCapture(t, bashRC, command)
		appendBlock(name, commandTextBlock(t, stream, "\x1b]133;C\x07\x1b]133;D;0\x07"), state)
	}
	addHook("complete-short", `printf '%s\n' "中文 '引号'"`, "complete")
	add("legacy-short", "echo old", "", "")
	addHook("normalized-control", "echo\t中文", "normalized")
	addHook("bash-trailing-newline-normalized", "echo hi\n", "normalized")
	add("source-normalized", "echo hi", "normalized", "normalized")
	addHook("source-truncated-short", strings.Repeat("x", 1001), "truncated")
	addHook("credential-complete", "curl --password=SyntheticReviewCredential123456789 https://example.invalid", "complete")
	addHook("review-2416-to-2046", "printf \"%s\\n\" \""+strings.Repeat("中", 800)+"\"", "truncated")
	for cut := 2045; cut <= 2048; cut++ {
		// These fit the hook's character limit: both full and clipped cases
		// traverse the actual hook, rather than declaring a synthetic state.
		prefix := strings.Repeat("中", cut/3) + strings.Repeat("x", cut%3)
		addHook(fmt.Sprintf("utf8-truncated-%d", cut), prefix+"😀tail", "truncated")
		addHook(fmt.Sprintf("utf8-complete-%d", cut), prefix, "complete")
	}
	if target := os.Getenv("LOOM_COMMAND_TEXT_FIXTURES"); target != "" {
		data, err := json.MarshalIndent(rows, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
