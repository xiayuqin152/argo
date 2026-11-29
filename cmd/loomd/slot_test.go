package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/slots"
)

// The real binary: usage and exit-status contract, and --priority high from
// inside a Leader started by the real `_agent` wrapper (its runtime.json is
// what the check reads), listed as JSON and as text.
func TestSlotCommand(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	bin := sharedLoomd(t)
	base := t.TempDir()
	state := filepath.Join(base, "state")
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "LOOM_") {
			env = append(env, kv)
		}
	}
	env = append(env, "HOME="+base, "XDG_STATE_HOME="+state, "XDG_CONFIG_HOME="+filepath.Join(base, "config"), "XDG_DATA_HOME="+filepath.Join(base, "data"))
	os.MkdirAll(filepath.Join(base, "config", "loom"), 0700)
	if err := os.WriteFile(filepath.Join(base, "config", "loom", "config.json"), []byte(`{"slots":{"heavy":{"max":1}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	loomd := func(extra []string, args ...string) (string, int) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(append([]string{}, env...), extra...)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		return string(out), cmd.ProcessState.ExitCode()
	}
	for _, c := range []struct {
		args []string
		code int
	}{
		{[]string{"slot"}, 2},
		{[]string{"slot", "run", "heavy", "true"}, 2},
		{[]string{"slot", "run", "--priority", "urgent", "heavy", "--", "true"}, 2},
		{[]string{"slot", "run", "nope", "--", "true"}, 2},
		{[]string{"slot", "list", "extra"}, 2},
		{[]string{"slot", "run", "heavy", "--", "sh", "-c", "exit 7"}, 7},
	} {
		if out, code := loomd(nil, c.args...); code != c.code {
			t.Errorf("%v: exit %d, want %d\n%s", c.args, code, c.code, out)
		}
	}

	t.Setenv("XDG_STATE_HOME", state)
	run := "20261106-000000-1eade700"
	if err := store.Create(model.Manifest{Version: 1, ID: run, Created: time.Now().UTC(), Leader: true, LaunchID: "launch-1"}); err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(base, "go")
	wide := strings.Repeat("名", 100)
	// sh -c SCRIPT $0 $1 $2: the glob and the wide argument must reach the
	// holder record verbatim, and the text list clips inside the wide one
	// (the script is short enough for that); $2 is the gate.
	argv := []string{"sh", "-c", `touch "$2.s";while [ ! -e "$2" ];do sleep .05;done`, "a*?[b]", wide, gate}
	lead := exec.Command(bin, append([]string{"_agent", run, "--", bin, "slot", "run", "--priority", "high", "heavy", "--"}, argv...)...)
	lead.Env = append(append([]string{}, env...), "LOOM_RUN_ID="+run)
	var leadOut strings.Builder
	lead.Stdout, lead.Stderr = &leadOut, &leadOut
	if err := lead.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.WriteFile(gate, nil, 0600); lead.Wait() })
	deadline := time.Now().Add(20 * time.Second)
	for _, err := os.Stat(gate + ".s"); err != nil; _, err = os.Stat(gate + ".s") {
		if time.Now().After(deadline) {
			t.Fatalf("Lead never got the place:\n%s", leadOut.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	out, code := loomd(nil, "slot", "list", "--json")
	var got struct{ Slots []slots.Status }
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || len(got.Slots) != 1 || len(got.Slots[0].Holders) != 1 {
		t.Fatalf("list --json: %d %v\n%s", code, err, out)
	}
	h := got.Slots[0].Holders[0]
	if h.Lead != run || h.Priority != slots.PriorityHigh || !h.Alive || strings.Join(h.Command, "\x00") != strings.Join(argv, "\x00") {
		t.Fatalf("holder = %+v", h)
	}
	text, _ := loomd(nil, "slot", "list")
	if !strings.Contains(text, "heavy  占用 1/1 · 0 个在等") || !strings.Contains(text, "a*?[b] 名名") || !strings.Contains(text, "名…  (") ||
		!strings.Contains(text, "Lead "+run) || !utf8.ValidString(text) {
		t.Fatalf("list:\n%s", text)
	}

	os.WriteFile(gate, nil, 0600)
	if err := lead.Wait(); err != nil {
		t.Fatalf("lead: %v\n%s", err, leadOut.String())
	}
}

// GET /api/slots is one of serve's routes; merges rewrite registrars().
func TestSlotsAPIIsMountedInServe(t *testing.T) {
	for _, r := range (&features{}).registrars() {
		if _, ok := r.(slots.API); ok {
			return
		}
	}
	t.Fatal("registrars() does not mount slots.API")
}
