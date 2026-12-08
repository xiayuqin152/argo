package codexqueue

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const supportedScript = `#!/bin/sh
if [ "$1" = queue ] && [ "$2" = --help ]; then
  [ -n "$PROBE_OUT" ] && echo x >> "$PROBE_OUT"
  echo "Usage: codex queue [OPTIONS] --thread <THREAD> --message <TEXT>"
  echo "      --thread <THREAD>"
  echo "      --message <TEXT>"
  exit 0
fi
if [ "$1" = queue ]; then
  : > "$ARGS_OUT"
  for a in "$@"; do printf '%s\036' "$a" >> "$ARGS_OUT"; done
  [ -n "$ENV_OUT" ] && printf '%s' "$CODEX_HOME" > "$ENV_OUT"
  [ -n "$DIR_OUT" ] && printf '%s' "$PWD" > "$DIR_OUT"
  # Parse like clap does: a separate value that starts with "-" is taken
  # for an option and rejected; "--flag=value" takes any value.
  shift
  while [ $# -gt 0 ]; do
    case "$1" in
      --thread=*|--message=*) ;;
      --thread|--message)
        case "$2" in -?*) echo "error: unexpected argument '$2' found" >&2; exit 2;; esac
        shift ;;
      *) echo "error: unexpected argument '$1' found" >&2; exit 2 ;;
    esac
    shift
  done
  exit 0
fi
echo "unexpected: $*" >&2
exit 2
`

func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(path, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func testDeliverer(path string, env ...string) *Deliverer {
	return NewWith(Options{
		LookPath: func(string) (string, error) { return path, nil },
		Env:      append(os.Environ(), env...),
	})
}

func probeCount(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "x")
}

func readArgs(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(string(b), "\x1e")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

func TestDeliverQueuesThroughCodex(t *testing.T) {
	argsOut := filepath.Join(t.TempDir(), "args")
	d := testDeliverer(writeScript(t, supportedScript), "ARGS_OUT="+argsOut)
	handled, err := d.Deliver(context.Background(), Message{
		Command: "codex", Cwd: t.TempDir(), Thread: "thread-1", Text: "hello world",
	})
	if err != nil || !handled {
		t.Fatalf("Deliver: handled=%v err=%v", handled, err)
	}
	want := []string{"queue", "--thread=thread-1", "--message=hello world"}
	if got := readArgs(t, argsOut); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("args: %q, want %q", got, want)
	}
}

// Codex parses its flags with clap, which takes a separate value starting
// with "-" for an option and exits 2 (BG484-01); the queue would then keep
// retrying that message forever.
func TestDeliverPassesTextsStartingWithADash(t *testing.T) {
	for _, text := range []string{"- fix it", "-x", "--help me", "- 先跑测试\n- 再提交", "--help\nrm -rf /; echo done"} {
		t.Run(text, func(t *testing.T) {
			argsOut := filepath.Join(t.TempDir(), "args")
			d := testDeliverer(writeScript(t, supportedScript), "ARGS_OUT="+argsOut)
			handled, err := d.Deliver(context.Background(), Message{Thread: "t", Text: text})
			if err != nil || !handled {
				t.Fatalf("Deliver: handled=%v err=%v", handled, err)
			}
			if got := readArgs(t, argsOut); len(got) != 3 || got[1] != "--thread=t" || got[2] != "--message="+text {
				t.Fatalf("args: %q", got)
			}
		})
	}
}

func TestDeliverPassesCwdAndEnvironment(t *testing.T) {
	dir := t.TempDir()
	argsOut := filepath.Join(t.TempDir(), "args")
	envOut := filepath.Join(t.TempDir(), "env")
	dirOut := filepath.Join(t.TempDir(), "dir")
	d := testDeliverer(writeScript(t, supportedScript), "ARGS_OUT="+argsOut, "ENV_OUT="+envOut, "DIR_OUT="+dirOut)
	env := append(os.Environ(), "CODEX_HOME=/custom/codex", "ARGS_OUT="+argsOut, "ENV_OUT="+envOut, "DIR_OUT="+dirOut)
	handled, err := d.Deliver(context.Background(), Message{Cwd: dir, Thread: "t", Text: "x", Env: env})
	if err != nil || !handled {
		t.Fatalf("Deliver: handled=%v err=%v", handled, err)
	}
	if b, _ := os.ReadFile(envOut); string(b) != "/custom/codex" {
		t.Fatalf("CODEX_HOME: %q", b)
	}
	if b, _ := os.ReadFile(dirOut); string(b) != dir {
		t.Fatalf("cwd: %q, want %q", b, dir)
	}
}

func TestDeliverFallsBackWhenQueueIsNotSupported(t *testing.T) {
	for name, body := range map[string]string{
		"unknown subcommand": "#!/bin/sh\necho \"error: unrecognized subcommand 'queue'\" >&2\nexit 2\n",
		"help without flags": "#!/bin/sh\necho 'Usage: codex [OPTIONS] [PROMPT]'\nexit 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			argsOut := filepath.Join(t.TempDir(), "args")
			d := testDeliverer(writeScript(t, body), "ARGS_OUT="+argsOut)
			handled, err := d.Deliver(context.Background(), Message{Thread: "t", Text: "hello"})
			if err != nil || handled {
				t.Fatalf("Deliver: handled=%v err=%v", handled, err)
			}
			if _, err := os.Stat(argsOut); err == nil {
				t.Fatal("delivery was attempted although queue is unsupported")
			}
		})
	}
}

func TestDeliverFallsBackWithoutCommandOrThread(t *testing.T) {
	called := false
	d := NewWith(Options{LookPath: func(string) (string, error) {
		called = true
		return "/nope", nil
	}})
	for _, m := range []Message{
		{Thread: "", Text: "hello"},
		{Thread: "t", Text: " "},
		{Thread: "thr\need", Text: "hello"},
	} {
		if handled, err := d.Deliver(context.Background(), m); err != nil || handled {
			t.Fatalf("Deliver(%+v): handled=%v err=%v", m, handled, err)
		}
	}
	if called {
		t.Fatal("LookPath called for an unusable message")
	}
}

func TestDeliverFallsBackWhenCodexIsMissing(t *testing.T) {
	d := NewWith(Options{LookPath: func(string) (string, error) { return "", os.ErrNotExist }})
	if handled, err := d.Deliver(context.Background(), Message{Thread: "t", Text: "hello"}); err != nil || handled {
		t.Fatalf("Deliver: handled=%v err=%v", handled, err)
	}
}

func TestDeliverReportsDeliveryFailure(t *testing.T) {
	body := `#!/bin/sh
if [ "$1" = queue ] && [ "$2" = --help ]; then
  echo "--thread <THREAD>"; echo "--message <TEXT>"; exit 0
fi
echo "session not found" >&2
exit 3
`
	d := testDeliverer(writeScript(t, body))
	handled, err := d.Deliver(context.Background(), Message{Thread: "missing", Text: "hello"})
	if handled || !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("Deliver: handled=%v err=%v", handled, err)
	}
	if !strings.Contains(err.Error(), "session not found") {
		t.Fatalf("error does not carry the CLI output: %v", err)
	}
}

func TestProbeIsCached(t *testing.T) {
	probeOut := filepath.Join(t.TempDir(), "probe")
	argsOut := filepath.Join(t.TempDir(), "args")
	d := testDeliverer(writeScript(t, supportedScript), "PROBE_OUT="+probeOut, "ARGS_OUT="+argsOut)
	for i := 0; i < 3; i++ {
		if handled, err := d.Deliver(context.Background(), Message{Thread: "t", Text: "hello"}); err != nil || !handled {
			t.Fatalf("Deliver #%d: handled=%v err=%v", i, handled, err)
		}
	}
	if got := probeCount(t, probeOut); got != 1 {
		t.Fatalf("probe ran %d times, want 1", got)
	}
}

func TestProbeIsRepeatedAfterTTL(t *testing.T) {
	probeOut := filepath.Join(t.TempDir(), "probe")
	argsOut := filepath.Join(t.TempDir(), "args")
	script := writeScript(t, supportedScript)
	now := time.Unix(1000, 0)
	d := NewWith(Options{
		LookPath: func(string) (string, error) { return script, nil },
		Env:      append(os.Environ(), "PROBE_OUT="+probeOut, "ARGS_OUT="+argsOut),
		ProbeTTL: time.Minute,
		Now:      func() time.Time { return now },
	})
	for i := 0; i < 2; i++ {
		if handled, err := d.Deliver(context.Background(), Message{Thread: "t", Text: "hello"}); err != nil || !handled {
			t.Fatalf("Deliver #%d: handled=%v err=%v", i, handled, err)
		}
		now = now.Add(2 * time.Minute)
	}
	if got := probeCount(t, probeOut); got != 2 {
		t.Fatalf("probe ran %d times, want 2", got)
	}
}

func TestDeliverTimesOut(t *testing.T) {
	body := `#!/bin/sh
if [ "$1" = queue ] && [ "$2" = --help ]; then
  echo "--thread <THREAD>"; echo "--message <TEXT>"; exit 0
fi
exec sleep 5
`
	d := NewWith(Options{
		LookPath:       func(string) (string, error) { return writeScript(t, body), nil },
		DeliverTimeout: 100 * time.Millisecond,
	})
	start := time.Now()
	handled, err := d.Deliver(context.Background(), Message{Thread: "t", Text: "hello"})
	if handled || !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("Deliver: handled=%v err=%v", handled, err)
	}
	if !strings.Contains(err.Error(), "codex queue 超时") {
		t.Fatalf("Deliver timeout error = %v, want substring %q", err, "codex queue 超时")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("Deliver took %v", time.Since(start))
	}
}

func TestProbeTimeoutIsNotCached(t *testing.T) {
	probeOut := filepath.Join(t.TempDir(), "probe")
	argsOut := filepath.Join(t.TempDir(), "args")
	// First probe sleeps past ProbeTimeout; second probe succeeds immediately.
	timeoutThenOK := `#!/bin/sh
if [ "$1" = queue ] && [ "$2" = --help ]; then
  echo x >> "$PROBE_OUT"
  if [ "$(wc -l < "$PROBE_OUT")" -eq 1 ]; then
    exec sleep 5
  fi
  echo "--thread <THREAD>"
  echo "--message <TEXT>"
  exit 0
fi
if [ "$1" = queue ]; then
  echo ok > "$ARGS_OUT"
  exit 0
fi
exit 2
`
	script := writeScript(t, timeoutThenOK)
	d := NewWith(Options{
		LookPath:     func(string) (string, error) { return script, nil },
		Env:          append(os.Environ(), "PROBE_OUT="+probeOut, "ARGS_OUT="+argsOut),
		ProbeTimeout: 100 * time.Millisecond,
		ProbeTTL:     5 * time.Minute,
	})
	// First call: probe times out -> fall back to PTY without caching.
	if handled, err := d.Deliver(context.Background(), Message{Thread: "t", Text: "hello"}); err != nil || handled {
		t.Fatalf("first Deliver: handled=%v err=%v, want false, nil", handled, err)
	}
	// Second call immediately after: must re-probe and succeed.
	if handled, err := d.Deliver(context.Background(), Message{Thread: "t", Text: "hello"}); err != nil || !handled {
		t.Fatalf("second Deliver after probe timeout: handled=%v err=%v, want true, nil", handled, err)
	}
	if got := probeCount(t, probeOut); got != 2 {
		t.Fatalf("probe ran %d times, want 2 (timeout not cached)", got)
	}

	// Definitive non-timeout exit-2 must remain cached across calls.
	exit2ProbeOut := filepath.Join(t.TempDir(), "exit2_probe")
	exit2Script := writeScript(t, "#!/bin/sh\necho x >> \"$PROBE_OUT\"\necho \"error: unrecognized subcommand 'queue'\" >&2\nexit 2\n")
	d2 := NewWith(Options{
		LookPath:     func(string) (string, error) { return exit2Script, nil },
		Env:          append(os.Environ(), "PROBE_OUT="+exit2ProbeOut),
		ProbeTimeout: time.Second,
		ProbeTTL:     5 * time.Minute,
	})
	for i := 0; i < 3; i++ {
		if handled, err := d2.Deliver(context.Background(), Message{Thread: "t", Text: "hello"}); err != nil || handled {
			t.Fatalf("exit2 Deliver #%d: handled=%v err=%v, want false, nil", i, handled, err)
		}
	}
	if got := probeCount(t, exit2ProbeOut); got != 1 {
		t.Fatalf("definitive exit-2 probe ran %d times, want 1 (cached)", got)
	}
}

// BG4-01: a message that cannot be one argv string never reaches Codex, so
// the PTY must take it instead of the queue retrying it forever. Table: the
// default limit leaves it to the PTY before running anything; with the limit
// lifted, the real kernel refuses exec (E2BIG) and that also means "not
// handed over" (handled=false, no error) — unlike a CLI that ran and failed.
func TestDeliverLeavesTextsCodexCannotTakeToThePTY(t *testing.T) {
	for _, tc := range []struct {
		name    string
		maxText int
		size    int
	}{
		{"over the default limit", 0, defaultMaxText + 1},
		{"exec refused by the kernel (E2BIG)", 1 << 20, 140 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argsOut := filepath.Join(t.TempDir(), "args")
			path := writeScript(t, supportedScript)
			d := NewWith(Options{LookPath: func(string) (string, error) { return path, nil }, Env: append(os.Environ(), "ARGS_OUT="+argsOut), MaxText: tc.maxText})
			handled, err := d.Deliver(context.Background(), Message{Thread: "t", Text: strings.Repeat("长", tc.size/3+1)})
			if handled || err != nil {
				t.Fatalf("Deliver: handled=%v err=%v, want the PTY fallback", handled, err)
			}
			if _, err := os.Stat(argsOut); !os.IsNotExist(err) {
				t.Fatal("codex queue ran with the message")
			}
		})
	}
}

func TestDeliverPreEnqueueFailuresFallBackToPTY(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exitCode int
		stderr   string
		wantFall bool
	}{
		{"clap usage exit 2", 2, "error: invalid value", true},
		{"thread not found", 1, "Error: Thread not found", true},
		{"no active thread", 1, "no active thread for id", true},
		{"thread not active", 1, "thread is not active", true},
		{"ipc unavailable", 1, "IPC unavailable", true},
		{"connection refused", 1, "failed to connect: Connection refused", true},
		{"socket not found", 1, "IPC socket not found", true},
		{"ipc socket timed out stays unknown", 1, "error reading response from IPC socket: timed out", false},
		{"ipc socket broken pipe stays unknown", 1, "IPC socket: broken pipe", false},
		{"ipc socket connection reset stays unknown", 1, "IPC socket: connection reset by peer", false},
		{"generic session not found stays unknown", 3, "session not found", false},
		{"unknown exit 1 stays unknown", 1, "internal queue error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "#!/bin/sh\n" +
				"if [ \"$1\" = queue ] && [ \"$2\" = --help ]; then\n" +
				"  echo '--thread <THREAD>'; echo '--message <TEXT>'; exit 0\n" +
				"fi\n" +
				"echo '" + tc.stderr + "' >&2\n" +
				"exit " + string(rune('0'+tc.exitCode)) + "\n"
			d := testDeliverer(writeScript(t, body))
			handled, err := d.Deliver(context.Background(), Message{Thread: "thread-1", Text: "hello"})
			if handled {
				t.Fatalf("handled = true, want false")
			}
			if tc.wantFall {
				if err != nil {
					t.Fatalf("err = %v, want nil (fallback to PTY)", err)
				}
			} else if !errors.Is(err, ErrOutcomeUnknown) {
				t.Fatalf("err = %v, want ErrOutcomeUnknown", err)
			}
		})
	}
	if isDefinitePreEnqueueFailure(-1, []byte("thread not found")) {
		t.Fatal("signal-killed exit (-1) must not classify as definite pre-enqueue failure")
	}
}
