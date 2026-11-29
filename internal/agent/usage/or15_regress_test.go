package usage

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/store"
)

// OR-15 (docs/api.md v1.25 #1, added to the v1.15 regression list): Loom's
// statusLine is built in. One execution stays under 10 ms and starts no
// jq/node/shell child process; the session-scoped command is this binary's
// own `statusline` subcommand with no pipeline. Reverting to a command like
// `loomd statusline | jq …` or one that shells out makes this test red.
func TestRegressOR15StatusLineForksNothingAndIsFast(t *testing.T) {
	m := newRun(t, "or15-run")
	t.Setenv("LOOM_RUN_ID", m.ID)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)

	// A PATH that reports every helper the old implementations used. The
	// status line must not run any of them.
	marker := filepath.Join(t.TempDir(), "forked")
	bin := t.TempDir()
	for _, name := range []string{"jq", "node", "sh", "bash", "python3"} {
		body := "#!/bin/sh\nprintf '%s\\n' " + name + " >> " + marker + "\nexit 0\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	// LaunchArgs reads the profile's CLI from PATH to tell Claude Code from a
	// wrapper that owns its settings; a stand-in without a node/bun shebang
	// or a --settings mention is Claude Code.
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+oldPath)

	input := []byte(`{"session_id":"root-session","model":{"id":"claude-x"},` +
		`"context_window":{"context_window_size":200000,"current_usage":{"input_tokens":2000}},` +
		`"prompt_cache":{"warm":true,"hit_ratio":0.9},` +
		`"rate_limits":{"five_hour":{"used_percentage":12}}}`)

	var out bytes.Buffer
	runs := make([]time.Duration, 0, 25)
	for i := 0; i < 25; i++ {
		out.Reset()
		start := time.Now()
		if err := Receive(bytes.NewReader(input), &out); err != nil {
			t.Fatal(err)
		}
		runs = append(runs, time.Since(start))
		if !strings.Contains(out.String(), "Argo") || !strings.Contains(out.String(), "1%") {
			t.Fatalf("status line = %q", out.String())
		}
	}
	if b, err := os.ReadFile(marker); err == nil {
		t.Fatalf("statusLine started a helper process: %q", b)
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i] < runs[j] })
	if runs[0] > 10*time.Millisecond {
		t.Fatalf("one statusLine execution took %s, want <10ms (fastest of %d)", runs[0], len(runs))
	}

	// The injected command is exactly `<loomd> statusline`: no shell pipeline
	// and no second program.
	args, err := LaunchArgs(m, "/opt/loom/bin/argo", m.Profile.Command, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 2 || args[0] != "--settings" {
		t.Fatalf("launch args = %q", args)
	}
	b, err := os.ReadFile(args[1])
	if err != nil {
		t.Fatal(err)
	}
	cmd := string(b)
	if !strings.Contains(cmd, `"command": "'/opt/loom/bin/argo' statusline"`) {
		t.Fatalf("injected statusLine = %s", cmd)
	}
	for _, bad := range []string{"|", "jq", "node", "sh -c", "`"} {
		if strings.Contains(cmd, bad) {
			t.Fatalf("injected statusLine contains %q: %s", bad, cmd)
		}
	}
}

// TestStatusLineStartsNoChildProcess is a second, platform-independent
// guard: while Receive runs, the process must not gain a child. Linux keeps
// the count in /proc; other platforms only rely on the PATH check above.
func TestStatusLineStartsNoChildProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux exposes children in /proc")
	}
	t.Setenv("LOOM_RUN_ID", "")
	input := []byte(`{"context_window":{"context_window_size":1000},"prompt_cache":{}}`)
	before := childCount(t)
	if err := Receive(bytes.NewReader(input), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if after := childCount(t); after > before {
		t.Fatalf("statusLine started %d child process(es)", after-before)
	}
}

// childCount is the number of children of every thread of this process.
func childCount(t *testing.T) int {
	t.Helper()
	files, err := filepath.Glob("/proc/self/task/*/children")
	if err != nil || len(files) == 0 {
		t.Skipf("no /proc children file: %v", err)
	}
	total := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		total += len(strings.Fields(string(b)))
	}
	return total
}

// OR-15 measures an execution that finds nothing to store. The one that does
// store — every status line after a reply changes the numbers — must meet the
// same budget, and must not wait for the disk: the snapshot is replaced
// atomically but never fsynced (the next status line overwrites it).
func TestStatusLineThatStoresStaysUnder10msAndDoesNotFsync(t *testing.T) {
	m := newRun(t, "or15-write-run")
	t.Setenv("LOOM_RUN_ID", m.ID)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	syncsBefore := store.Syncs()
	runs := make([]time.Duration, 0, 25)
	for i := 0; i < 25; i++ {
		input := []byte(fmt.Sprintf(`{"session_id":"root-session","context_window":{"context_window_size":200000,"current_usage":{"input_tokens":%d}}}`, 2000+i*1000))
		var out bytes.Buffer
		start := time.Now()
		if err := Receive(bytes.NewReader(input), &out); err != nil {
			t.Fatal(err)
		}
		runs = append(runs, time.Since(start))
		var st Status
		if err := store.Read(m.ID, StatusFile, &st); err != nil || st.Context != 2000+i*1000 {
			t.Fatalf("execution %d did not store its numbers: %+v %v", i, st, err)
		}
	}
	if got := store.Syncs() - syncsBefore; got != 0 {
		t.Fatalf("the status line fsynced %d times; it runs on every refresh of the CLI", got)
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i] < runs[j] })
	if runs[0] > 10*time.Millisecond {
		t.Fatalf("a storing statusLine execution took %s, want <10ms (fastest of %d)", runs[0], len(runs))
	}
}

// Manual measurement (set LOOM_STATUSLINE_BIN to a built loomd): the whole
// process — start, parse, store, print — for a status line that changed the
// stored numbers, which is what Claude Code waits for after every reply.
func TestZZStatusLineProcessWithAStoredChange(t *testing.T) {
	bin := os.Getenv("LOOM_STATUSLINE_BIN")
	if bin == "" {
		t.Skip("set LOOM_STATUSLINE_BIN to measure a built Argo")
	}
	m := newRun(t, "bench-run")
	runs := make([]time.Duration, 0, 200)
	for i := 0; i < 200; i++ {
		input := fmt.Sprintf(`{"session_id":"root-session","context_window":{"context_window_size":200000,"current_usage":{"input_tokens":%d}},"prompt_cache":{"hit_ratio":0.9}}`, 2000+i*500)
		cmd := exec.Command(bin, "statusline")
		cmd.Stdin = strings.NewReader(input)
		cmd.Env = append(os.Environ(), "LOOM_RUN_ID="+m.ID, "LOOM_LAUNCH_ID="+m.LaunchID)
		start := time.Now()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		} else if !strings.Contains(string(out), "Argo") {
			t.Fatalf("status line = %q", out)
		}
		runs = append(runs, time.Since(start))
		var st Status
		if err := store.Read(m.ID, StatusFile, &st); err != nil || st.Context != 2000+i*500 {
			t.Fatalf("execution %d stored %+v %v", i, st, err)
		}
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i] < runs[j] })
	at := func(p float64) time.Duration { return runs[int(float64(len(runs)-1)*p)].Round(10 * time.Microsecond) }
	t.Logf("%d processes that stored a change: min=%s p50=%s p90=%s p99=%s max=%s", len(runs), at(0), at(0.5), at(0.9), at(0.99), at(1))
}

// Manual measurement (set LOOM_STATUSLINE_WRITE_BENCH=1): one write of the
// status line snapshot, forced to disk (the Sync write every state file used)
// against the cache write the status line uses now. Run it with TMPDIR on the
// filesystem of ~/.local/state.
func TestZZStatusLineSnapshotWriteCost(t *testing.T) {
	if os.Getenv("LOOM_STATUSLINE_WRITE_BENCH") == "" {
		t.Skip("set LOOM_STATUSLINE_WRITE_BENCH=1 to measure the snapshot write")
	}
	m := newRun(t, "bench-write-run")
	time_ := func(write func(string, string, any) error) []time.Duration {
		out := make([]time.Duration, 0, 500)
		for i := 0; i < 500; i++ {
			st := Status{Received: time.Now(), SessionID: "root-session", Context: 2000 + i, Window: 200000, Cache: &Cache{HitRatio: 0.9}}
			start := time.Now()
			if err := write(m.ID, StatusFile, st); err != nil {
				t.Fatal(err)
			}
			out = append(out, time.Since(start))
		}
		sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
		return out
	}
	show := func(name string, d []time.Duration) {
		at := func(p float64) time.Duration { return d[int(float64(len(d)-1)*p)].Round(time.Microsecond) }
		t.Logf("%-10s 500 writes: min=%s p50=%s p90=%s p99=%s max=%s", name, at(0), at(0.5), at(0.9), at(0.99), at(1))
	}
	show("fsync", time_(store.Write))
	show("no fsync", time_(store.WriteCache))
}
