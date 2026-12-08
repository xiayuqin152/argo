// Package codexqueue hands a complete instruction to a running Codex session
// through Codex's own message queue (docs/api.md v1.26 #11) instead of
// pasting it into the Agent's terminal.
//
// The installed Codex must know `codex queue`; older versions are detected
// with `<codex> queue --help` and reported as unsupported, so the caller
// falls back to the v1.22 #6 PTY delivery. The probe is cached per binary
// (path, size and mtime) and re-checked after probeTTL, so upgrading Codex
// under a running loomd takes effect without a restart.
package codexqueue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
)

const (
	defaultProbeTimeout   = 3 * time.Second
	defaultDeliverTimeout = 10 * time.Second
	defaultProbeTTL       = 5 * time.Minute
	outputMax             = 4 << 10
	// defaultMaxText is the longest text passed as `--message`. Linux caps one
	// argv string at MAX_ARG_STRLEN (128 KiB, exec fails with E2BIG) and
	// `codex queue` has no stdin or file form (codex-cli 0.163 `queue --help`),
	// so a longer message goes to the PTY like any other paste (BG4-01).
	defaultMaxText = 100 << 10
)

// ErrOutcomeUnknown means the queue process started but its acknowledgement
// failed. It may already have accepted the instruction; resending through
// either the native queue or the PTY could duplicate the Agent's input.
var ErrOutcomeUnknown = errors.New("Codex 原生队列投递结果未知")

// Options configure a Deliverer; zero values are the production defaults.
type Options struct {
	// LookPath resolves the Codex command (default exec.LookPath). Tests use
	// it to point at a fake codex without touching PATH.
	LookPath func(string) (string, error)
	// Env is the child environment (default os.Environ). It must already be
	// safe for a child CLI (providers.ChildEnvironment).
	Env []string
	// ProbeTimeout bounds `codex queue --help`.
	ProbeTimeout time.Duration
	// DeliverTimeout bounds one `codex queue` call.
	DeliverTimeout time.Duration
	// ProbeTTL is how long a probe result is reused.
	ProbeTTL time.Duration
	// Now is the clock for ProbeTTL (default time.Now).
	Now func() time.Time
	// MaxText is the longest message handed to `codex queue` (default
	// defaultMaxText); longer ones are left to the PTY.
	MaxText int
}

// Message is one instruction for a Codex thread.
type Message struct {
	// Command is the resolved Codex executable (the Agent's profile.path,
	// else its command resolved on PATH and ~/.local/bin); "" means "codex".
	Command string
	// Cwd is the Agent's working directory; the CLI runs there so wrappers
	// resolve the same project configuration.
	Cwd string
	// Thread is the Codex session UUID (or exact session name).
	Thread string
	// Text is the instruction, already cleaned by the queue.
	Text string
	// Env overrides the Deliverer's environment for this call (nil keeps the
	// Deliverer's).
	Env []string
}

// Deliverer delivers messages with `codex queue`.
type Deliverer struct {
	lookPath       func(string) (string, error)
	env            []string
	probeTimeout   time.Duration
	deliverTimeout time.Duration
	probeTTL       time.Duration
	now            func() time.Time
	maxText        int

	mu     sync.Mutex
	probes map[string]probe
}

type probe struct {
	ok bool
	at time.Time
}

// New returns a Deliverer with the production defaults.
func New() *Deliverer { return NewWith(Options{}) }

// NewWith returns a Deliverer configured by o.
func NewWith(o Options) *Deliverer {
	d := &Deliverer{
		lookPath:       o.LookPath,
		env:            o.Env,
		probeTimeout:   o.ProbeTimeout,
		deliverTimeout: o.DeliverTimeout,
		probeTTL:       o.ProbeTTL,
		now:            o.Now,
		maxText:        o.MaxText,
		probes:         map[string]probe{},
	}
	if d.maxText <= 0 {
		d.maxText = defaultMaxText
	}
	if d.lookPath == nil {
		d.lookPath = exec.LookPath
	}
	if d.env == nil {
		d.env = os.Environ()
	}
	if d.probeTimeout <= 0 {
		d.probeTimeout = defaultProbeTimeout
	}
	if d.deliverTimeout <= 0 {
		d.deliverTimeout = defaultDeliverTimeout
	}
	if d.probeTTL <= 0 {
		d.probeTTL = defaultProbeTTL
	}
	if d.now == nil {
		d.now = time.Now
	}
	return d
}

// Deliver hands m to Codex's own queue. handled reports whether Codex took
// the message: false with a nil error means it certainly did not reach Codex
// (this Codex cannot queue natively, the text is too long for one argument,
// or the CLI could not be started) and the caller must paste into the PTY.
// An error means `codex queue` ran and failed or timed out: it may still
// have queued the text, so the caller keeps it and must not paste it.
func (d *Deliverer) Deliver(ctx context.Context, m Message) (handled bool, err error) {
	if !usableThread(m.Thread) || strings.TrimSpace(m.Text) == "" || len(m.Text) > d.maxText {
		return false, nil
	}
	command := m.Command
	if command == "" {
		command = "codex"
	}
	path, err := d.lookPath(command)
	if err != nil {
		return false, nil // not installed (or no longer): the PTY is the delivery path
	}
	env := m.Env
	if env == nil {
		env = d.env
	}
	ok, err := d.supportsQueue(ctx, path, m.Cwd, env)
	if err != nil || !ok {
		// An old Codex, a wrapper that does not pass `queue` through, or a
		// probe that failed: never lose the message over it.
		return false, nil
	}
	// The `=` form: clap takes a separate value starting with "-" ("- fix
	// it", "--help me") for an option and exits 2 (BG484-01).
	out, started, err := d.run(ctx, d.deliverTimeout, m.Cwd, env, path, "queue", "--thread="+m.Thread, "--message="+m.Text)
	if err != nil {
		if !started {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			// exec itself failed (E2BIG, ENOENT, EACCES …): nothing ran, so
			// nothing was queued; the PTY may take it.
			return false, nil
		}
		if ctx.Err() != nil {
			return false, fmt.Errorf("%w: %w", ErrOutcomeUnknown, ctx.Err())
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return false, fmt.Errorf("%w: codex queue 超时", ErrOutcomeUnknown)
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && isDefinitePreEnqueueFailure(exit.ExitCode(), out) {
			return false, nil
		}
		return false, fmt.Errorf("%w: codex queue 失败：%s%s", ErrOutcomeUnknown, err, detail(out))
	}
	return true, nil
}

var preEnqueueFailurePhrases = []string{
	"thread not found",
	"no active thread",
	"thread is not active",
	"thread not active",
	"thread not running",
	"ipc unavailable",
	"ipc socket",
	"failed to connect",
	"connection refused",
	"not listening",
	"no running codex",
	"socket not found",
}

var ambiguousTransportFailurePhrases = []string{
	"timed out",
	"timeout",
	"broken pipe",
	"connection reset",
	"unexpected eof",
}

// isDefinitePreEnqueueFailure reports CLI exits that definitely failed before
// any message was accepted into Codex's queue (clap usage exit 2 or explicit
// pre-connect / inactive-thread IPC rejections). Signal kills, ambiguous
// post-connect I/O failures, generic errors such as "session not found",
// timeouts, and cancellations remain ErrOutcomeUnknown.
func isDefinitePreEnqueueFailure(exitCode int, out []byte) bool {
	if exitCode <= 0 {
		return false
	}
	if exitCode == 2 {
		return true
	}
	if len(out) == 0 {
		return false
	}
	lower := strings.ToLower(string(out))
	for _, phrase := range ambiguousTransportFailurePhrases {
		if strings.Contains(lower, phrase) {
			return false
		}
	}
	for _, phrase := range preEnqueueFailurePhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// usableThread rejects an empty thread and control characters, which cannot
// be safely passed as one argument.
func usableThread(thread string) bool {
	if strings.TrimSpace(thread) == "" {
		return false
	}
	return !strings.ContainsFunc(thread, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// supportsQueue probes `<path> queue --help` for the flags Deliver passes.
// The probe is cached per binary identity for probeTTL.
func (d *Deliverer) supportsQueue(ctx context.Context, path, dir string, env []string) (bool, error) {
	key := probeKey(path)
	d.mu.Lock()
	p, seen := d.probes[key]
	d.mu.Unlock()
	if seen && d.now().Sub(p.at) < d.probeTTL {
		return p.ok, nil
	}
	out, _, err := d.run(ctx, d.probeTimeout, dir, env, path, "queue", "--help")
	ok := err == nil && bytes.Contains(out, []byte("--thread")) && bytes.Contains(out, []byte("--message"))
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// An exit status is definitive (an older Codex rejects `queue`). A
		// timeout or a failure to start is transient: fall back now but probe
		// again next time instead of caching the result.
		var exit *exec.ExitError
		if !errors.As(err, &exit) || errors.Is(err, context.DeadlineExceeded) {
			return false, nil
		}
	}
	d.mu.Lock()
	d.probes[key] = probe{ok: ok, at: d.now()}
	d.mu.Unlock()
	return ok, nil
}

// probeKey identifies the executable; an upgrade changes size or mtime and
// forces a new probe.
func probeKey(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return path
	}
	return fmt.Sprintf("%s|%d|%d", path, info.Size(), info.ModTime().UnixNano())
}

// run executes one bounded CLI call in its own session, so a wrapper's
// children are killed with it on timeout. started reports that the process
// was created (an error before that means it never ran).
func (d *Deliverer) run(ctx context.Context, timeout time.Duration, dir string, env []string, path string, args ...string) (out []byte, started bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	cmd.Env = env
	var buf limitedBuffer
	buf.max = outputMax
	cmd.Stdout, cmd.Stderr = &buf, &buf // stdin stays /dev/null
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return buf.Bytes(), cmd.Process != nil, err
}

// detail turns a command's output into a short, printable suffix for errors.
func detail(out []byte) string {
	line := model.OneLine(string(out))
	if line == "" {
		return ""
	}
	return "：" + model.Clip(line, 200)
}

// limitedBuffer keeps at most max bytes of a CLI's output.
type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }
