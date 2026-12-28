// Package supervise keeps `loomd serve --daemon` running (docs/api.md v1.22
// #9). A supervisor process starts serve as its child, restarts it with
// backoff when it panics, is killed or exits, and records each crash. After
// a host update, serve exits with ExitUpgrade; the supervisor starts the
// new binary. It switches back to the previous binary if the health check
// fails to pass within UpgradeGrace, or if the new binary repeatedly exits
// or fails consecutive health checks during UpgradeWatch.
// ptyd is a separate process that the supervisor only watches:
// it never stops or restarts it, and reports its exit as its own alert.
// Events reach serve (GET /api/supervise) and the Mac (a ui.notify) once
// serve answers again.
package supervise

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"loom/internal/install"
	"loom/internal/logrotate"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/statefile"
)

// ExitUpgrade is serve's exit code after an upgrade installed a new
// binary and wrote upgrade.json (EX_TEMPFAIL).
const ExitUpgrade = 75

// ServeDrainGrace is how long serve gives in-flight HTTP requests to
// finish after it stops accepting health checks.
const ServeDrainGrace = 2 * time.Second

// EnvSupervised tells serve the pid of its supervisor; serve removes it
// from its environment so ptyd and terminals do not inherit it.
const EnvSupervised = "LOOM_SUPERVISED"

// EnvStageUpdate names the parent that can publish a PendingUpdate.
// A supervisor can outlive many versions of serve.
const EnvStageUpdate = "LOOM_SUPERVISE_STAGE_UPDATE"

// CallerEnv lists per-terminal, per-run and per-task environment variables
// that belong to the process that launched a daemon. They must never leak
// into serve or the processes serve starts. Daemon control variables such as
// EnvSupervised and EnvStageUpdate are deliberately absent and are injected
// explicitly by the supervisor.
var CallerEnv = []string{
	"LOOM_TERMINAL_ID",
	"LOOM_RUN_ID",
	"LOOM_RUN_DIR",
	"LOOM_LAUNCH_ID",
	"LOOM_TASK_ID",
	"LOOM_CONTEXT",
	"LOOM_WORKSPACE_ID",
	"ARGO_WORKSPACE_ID",
	"LOOM_USER_ZDOTDIR",
	"HC_TERMINAL_ID",
	"HC_TERMINAL_SOCKET",
	"HC_SCOPE",
}

// StripCallerEnv returns env without any CallerEnv entry.
func StripCallerEnv(env []string) []string {
	kept := make([]string, 0, len(env))
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		if slices.Contains(CallerEnv, key) {
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// Event kinds; the ones in alertKinds are pushed to the Mac.
const (
	KindCrash   = "crash"   // serve panicked, was killed or exited
	KindUpgrade = "upgrade" // serve exited to run a new binary
	// KindUpgradeRefused: the handover preflight refused the new binary.
	KindUpgradeRefused = "upgrade-refused"
	KindUpgraded       = "upgraded"  // the new binary passed its health check
	KindRollback       = "rollback"  // the new binary failed; back to the previous one
	KindPTYDExit       = "ptyd_exit" // ptyd exited (the terminals with it)
	KindLogError       = "log_error" // writing loomd.log failed (ENOSPC …)
	KindStartFail      = "start_failed"
)

var alertKinds = map[string]bool{KindCrash: true, KindRollback: true, KindPTYDExit: true, KindLogError: true}

// Event is one record of the supervisor (state/supervise/events.jsonl).
type Event struct {
	ID       string    `json:"id"`
	Time     time.Time `json:"time"`
	Kind     string    `json:"kind"`
	Message  string    `json:"message"`
	Exe      string    `json:"exe,omitempty"`
	PID      int       `json:"pid,omitempty"`
	ExitCode *int      `json:"exitCode,omitempty"`
	Signal   string    `json:"signal,omitempty"`
	Uptime   float64   `json:"uptimeSeconds,omitempty"`
	Tail     string    `json:"tail,omitempty"` // the end of loomd.log when serve ended
	Notified bool      `json:"notified,omitempty"`
}

// Alert reports whether the event is pushed to the Mac.
func (e Event) Alert() bool { return alertKinds[e.Kind] }

// Status is what the supervisor reports to serve.
type Status struct {
	Supervisor int       `json:"supervisor"`
	Since      time.Time `json:"since"`
	Exe        string    `json:"exe"`
	Serve      int       `json:"serve"`
	Restarts   int       `json:"restarts"`
	Rollbacks  int       `json:"rollbacks"`
	PTYD       int       `json:"ptyd,omitempty"` // pid, 0 when not running
	Events     []Event   `json:"events"`         // newest last, at most MaxEvents
}

// StartAttempts bounds the starts of a supervisor whose serve never
// answered.
const StartAttempts = 3

// UpgradeCrashes exits of a new binary within UpgradeWatch of its first
// health check roll the upgrade back; one exit is restarted on the new
// binary. Only exits serve caused itself count (result.selfInflicted).
const UpgradeCrashes = 2

const upgradeHealthFailures = 2

// BackupKeep bounds the rollback backups (StateDir/rollback-backups).
const BackupKeep = 5

// MaxEvents bounds the events kept in memory and reported.
const MaxEvents = 50

// Options of Run. Exe, Args, StateDir, Log and Health are required.
type Options struct {
	Exe      string   // the binary to run first
	Args     []string // serve's arguments, e.g. serve --port N --token-file F
	Env      []string // serve's environment (default os.Environ())
	Dir      string
	StateDir string // <state>/supervise, containing upgrade.json and events.jsonl
	// Link is the loomd link an upgrade switched (~/.local/bin/loomd); a
	// rollback points it back at the previous binary.
	Link string
	// Backup names the roots (state, config) whose files the new binary
	// wrote are copied aside before a rollback (BG21-03); StateDir, Log and
	// executables (unpacked helpers, not state) are never copied.
	Backup map[string]string
	// Skip are directories under Backup that are not state to copy: the
	// user's own files (uploads, browser downloads, BG213-01) and the D68
	// snapshots, rotated by their owner (BG226-02).
	Skip []string
	// ShallowDirs maps a directory path to the exact child filenames inside
	// each immediate subdirectory that belong to rollback state (e.g.
	// state/tasks -> ["meta.json", "review.json"]), avoiding recursive Lstat
	// walks across tens of thousands of append-only transcript/log files.
	ShallowDirs map[string][]string
	// SkipFile, when non-nil, excludes non-state append-only log/lock files
	// inside Backup roots (such as sessions/*/events.jsonl, *.log, *.lock).
	SkipFile func(rel, base string) bool
	Log      *logrotate.Writer // loomd.log: serve's output and the supervisor's own lines
	// LogOptions are the rotation bounds of Log (for reading its tail).
	LogOptions logrotate.Options
	Health     func(ctx context.Context, pid int) error // pid of the child being checked
	// PTYDPing returns ptyd's pid; nil does not watch ptyd (unless PTYDPingContext is set).
	PTYDPing func() (int, error)
	// PTYDPingContext is the cancellable form of PTYDPing; when set, watchPTYD
	// uses it instead of PTYDPing so shutdown cancels any in-flight ping.
	PTYDPingContext func(ctx context.Context) (int, error)
	// PTYDConsumeHandoff reports whether oldPID exited via an intentional
	// lossless detach-shutdown so watchPTYD logs the handoff without firing a
	// false crash alert claiming terminals ended.
	PTYDConsumeHandoff func(oldPID int) bool
	// Preflight admits the binary of an upgrade handover (D68) with the
	// confirmation code serve recorded; an error keeps the current binary.
	Preflight func(exe, confirm string) error
	// BeforeRollback makes the state readable by the next executable after
	// the candidate's writes are backed up. On cancellation this is the old
	// installation. An error aborts rollback before publishing the link.
	BeforeRollback func(prev string, image os.FileInfo) (string, error)
	// Report gives serve the status; Notify shows an alert on the Mac.
	// Both run only while serve is healthy and may fail (no page open).
	Report func(ctx context.Context, s Status) error
	Notify func(ctx context.Context, e Event) error

	StartTimeout time.Duration // first start: 15 s
	UpgradeGrace time.Duration // a new binary's health check: 30 s
	// UpgradeWatch follows a new binary's first successful health check.
	// Repeated exits or consecutive failed checks roll it back (2 min).
	UpgradeWatch  time.Duration
	BackoffMin    time.Duration // 1 s
	BackoffMax    time.Duration // 30 s
	HealthyUptime time.Duration // backoff resets after this: 1 min
	StopGrace     time.Duration // SIGTERM → SIGKILL: 5 s
	HealthEvery   time.Duration // 200 ms
	PTYDEvery     time.Duration // 3 s
	NotifyEvery   time.Duration // 10 s
}

func (o *Options) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&o.StartTimeout, 15*time.Second)
	set(&o.UpgradeGrace, 30*time.Second)
	set(&o.UpgradeWatch, 2*time.Minute)
	set(&o.BackoffMin, time.Second)
	set(&o.BackoffMax, 30*time.Second)
	set(&o.HealthyUptime, time.Minute)
	set(&o.StopGrace, 5*time.Second)
	set(&o.HealthEvery, 200*time.Millisecond)
	set(&o.PTYDEvery, 3*time.Second)
	set(&o.NotifyEvery, 10*time.Second)
	if o.Env == nil {
		o.Env = StripCallerEnv(os.Environ())
	}
}

// Upgrade is upgrade.json, written by serve before it exits with
// ExitUpgrade.
type Upgrade struct {
	Exe      string    `json:"exe"`
	Previous string    `json:"previous"`
	At       time.Time `json:"at"`
	// Confirm is the user's confirmation code for the terminals the new
	// binary strands (D68 preflight), "" when none was needed.
	Confirm string `json:"confirm,omitempty"`
	// A staged Linux update leaves Link untouched until ExitUpgrade.
	Pending *PendingUpdate `json:"pending,omitempty"`
}

// PendingUpdate binds the staged image to its child and the checked install.
type PendingUpdate struct {
	PID     int               `json:"pid"`
	Version string            `json:"version"`
	SHA256  string            `json:"sha256"`
	Link    install.LinkState `json:"link"`
}

// UpgradeFile is where serve leaves upgrade.json.
func UpgradeFile(stateDir string) string { return filepath.Join(stateDir, "upgrade.json") }

// EventsFile is the supervisor's crash and upgrade record.
func EventsFile(stateDir string) string { return filepath.Join(stateDir, "events.jsonl") }

// EventsLog bounds events.jsonl.
var EventsLog = logrotate.Options{MaxSize: 1 << 20, Files: 2}

// WriteUpgrade is serve's side of an upgrade: it records the new binary
// for the supervisor (atomically, mode 0600).
func WriteUpgrade(stateDir string, u Upgrade) error {
	b, err := json.Marshal(u)
	if err != nil {
		return err
	}
	return statefile.WriteAtomic(UpgradeFile(stateDir), b)
}

// takeUpgrade reads and removes upgrade.json; the new binary must be an
// absolute path to an executable regular file.
func takeUpgrade(stateDir string) (Upgrade, error) {
	path := UpgradeFile(stateDir)
	b, err := os.ReadFile(path)
	if err != nil {
		return Upgrade{}, err
	}
	if err := os.Remove(path); err != nil {
		return Upgrade{}, err
	}
	var u Upgrade
	if err := json.Unmarshal(b, &u); err != nil {
		return Upgrade{}, fmt.Errorf("upgrade.json：%w", err)
	}
	if !filepath.IsAbs(u.Exe) {
		return Upgrade{}, fmt.Errorf("upgrade.json 的 exe %q 不是绝对路径", u.Exe)
	}
	info, err := os.Stat(u.Exe)
	if err != nil {
		return Upgrade{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return Upgrade{}, fmt.Errorf("%s 不是可执行文件", u.Exe)
	}
	return u, nil
}

// ReadEvents returns the recorded events, oldest first (for loomd status
// when no supervisor runs).
func ReadEvents(stateDir string, n int) ([]Event, error) {
	lines, err := logrotate.Tail(EventsFile(stateDir), n, EventsLog)
	if err != nil {
		return nil, err
	}
	var out []Event
	for _, l := range lines {
		var e Event
		if json.Unmarshal([]byte(l), &e) == nil {
			out = append(out, e)
		}
	}
	return out, nil
}

type supervisor struct {
	o Options

	upgradeSHA   string                 // digest at handover, before the candidate can move or replace itself
	upgradeAt    time.Time              // cut-off for pre-upgrade snapshots
	upgradeFiles map[string]backupStamp // retained through the upgrade watch

	procStart func(int) string // optional test hook; defaults to procid.Start
	procAlive func(int) bool   // optional test hook; defaults to defaultProcAlive

	flushCh chan struct{}
	flushWG sync.WaitGroup

	mu         sync.Mutex
	status     Status
	pending    []string // ids of alerts not yet shown on the Mac
	healthy    bool     // the running serve answered
	flushCtx   context.Context
	reportErrs map[string]*reportErrState // per-message windows for Report failures
}

// reportErrorWindow bounds how often the same status-report failure is
// logged. Package variable so tests can shorten it.
var reportErrorWindow = 60 * time.Second

// reportErrState is the logging window of one Report error message.
type reportErrState struct {
	windowStart time.Time
	suppressed  int
}

func reportSuppressedLine(n int, msg string) string {
	return fmt.Sprintf("向 serve 报告状态失败（此前 %d 次重复已抑制；最近错误：%s）", n, msg)
}

// noteReportError records a failed status report at now. It reports whether
// msg should be logged now and any summaries of suppressed repeats whose
// windows ended.
func (s *supervisor) noteReportError(msg string, now time.Time) (bool, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reportErrs == nil {
		s.reportErrs = map[string]*reportErrState{}
	}
	var summaries []string
	for m, st := range s.reportErrs {
		if now.Sub(st.windowStart) >= reportErrorWindow {
			if st.suppressed > 0 {
				summaries = append(summaries, reportSuppressedLine(st.suppressed, m))
			}
			delete(s.reportErrs, m)
		}
	}
	if st := s.reportErrs[msg]; st != nil {
		st.suppressed++
		return false, summaries
	}
	s.reportErrs[msg] = &reportErrState{windowStart: now}
	return true, summaries
}

// resetReportErrorsLocked clears the per-message windows and returns the
// summaries of suppressed repeats. s.mu is held.
func (s *supervisor) resetReportErrorsLocked() []string {
	var summaries []string
	for m, st := range s.reportErrs {
		if st.suppressed > 0 {
			summaries = append(summaries, reportSuppressedLine(st.suppressed, m))
		}
	}
	s.reportErrs = nil
	return summaries
}

// Run supervises serve until ctx ends, then stops serve and undoes any
// unconfirmed staged switch. Startup fails after StartAttempts unanswered
// starts. A refused handover also stops supervision if the original is gone.
func Run(ctx context.Context, o Options) error {
	if o.Exe == "" || len(o.Args) == 0 || o.StateDir == "" || o.Log == nil || o.Health == nil {
		return errors.New("supervise: Exe, Args, StateDir, Log and Health are required")
	}
	o.defaults()
	if o.Link != "" {
		// Resolve relative links from the child's directory once, before
		// publication and rollback can see different parents.
		if !filepath.IsAbs(o.Link) && o.Dir != "" {
			o.Link = o.Dir + "/" + o.Link
		}
		link, err := install.AbsPath(o.Link)
		if err != nil {
			return err
		}
		o.Link = link
	}
	if err := os.MkdirAll(o.StateDir, 0700); err != nil {
		return err
	}
	s := &supervisor{o: o, status: Status{Supervisor: os.Getpid(), Since: time.Now().UTC(), Exe: o.Exe}}
	defer s.discardUpgrade() // a failed child can leave a record even if we stop in backoff
	o.Log.OnError(func(err error) {
		s.record(Event{Kind: KindLogError, Message: err.Error()})
	})
	watch, stopWatch := context.WithCancel(ctx)
	s.startFlushWorker(watch)
	defer func() {
		stopWatch()
		s.flushWG.Wait()
	}()
	if o.PTYDPingContext != nil || o.PTYDPing != nil {
		s.flushWG.Add(1)
		go func() {
			defer s.flushWG.Done()
			s.watchPTYD(watch)
		}()
	}
	exe := o.Exe
	var prev previousBinary
	m := modeFirst
	backoff := o.BackoffMin
	// Until a serve has answered once, StartAttempts starts in a row that
	// never answer end the supervisor with the reason (`serve --daemon`
	// reports it). Once one answered, it restarts serve for good.
	everHealthy, failed := false, 0
	// The new binary's first successful check sets the watch deadline for
	// all its restarts (BG6-01).
	var watchUntil time.Time
	crashes := 0
	for ctx.Err() == nil {
		// Accept only a record this child could have written.
		cleared := s.discardUpgrade()
		r := s.runChild(ctx, exe, m, watchUntil)
		if ctx.Err() != nil {
			if r.healthy {
				m = modeNormal
			}
			break
		}
		if m == modeUpgrade && r.healthy {
			watchUntil, crashes = r.watchUntil, 0
		}
		// Decide on the restart at exit or timeout, before shutdown delays
		// and backoff. Keep its startup limit until a child answers, even
		// if the original watch has expired by then.
		inWatch := r.at.Before(watchUntil)
		if m == modeWatch && !inWatch && !r.healthLost {
			// Restarts can keep missing readiness past the watch deadline.
			s.upgradeFiles = nil
		}
		if r.healthy {
			everHealthy = true
			m = modeNormal
			if inWatch {
				m = modeWatch
			}
		} else if !everHealthy {
			if failed++; failed >= StartAttempts {
				s.record(Event{Kind: KindStartFail, Message: fmt.Sprintf("serve 连续 %d 次启动失败：%s", failed, r.describe()), Exe: exe, PID: r.pid, ExitCode: r.code, Signal: r.signal, Tail: r.tail})
				return fmt.Errorf("serve 启动失败：%s", r.describe())
			}
		}
		// Wait may deliver a completed handover even after TERM or while
		// health probes were failing during HTTP shutdown.
		if cleared && r.code != nil && *r.code == ExitUpgrade {
			u, err := takeUpgrade(o.StateDir)
			if err != nil {
				r.note = fmt.Sprintf("升级交接记录不可用：%v", err)
			} else {
				previous := previousBinary{exe: exe, saved: u.Previous, image: r.image}
				if err := s.acceptUpgrade(ctx, u, r.pid, &previous); err != nil {
					if ctx.Err() != nil {
						break
					}
					old, oldErr := previous.executable(u.Exe)
					msg := fmt.Sprintf("拒绝切换到 %s：%v", u.Exe, err)
					if oldErr != nil {
						err = fmt.Errorf("%s；无法重启旧版本：%w", msg, oldErr)
						s.record(Event{Kind: KindUpgradeRefused, Message: err.Error(), Exe: u.Exe, PID: r.pid})
						return err
					}
					// Only a non-staged handover has already moved Link.
					if u.Pending == nil {
						msg += s.restoreLinkNote(u.Exe, old)
					}
					s.record(Event{Kind: KindUpgradeRefused, Message: msg + "；继续运行 " + old.Path, Exe: u.Exe, PID: r.pid})
					exe, backoff = old.Path, o.BackoffMin
					continue
				}
				s.record(Event{Kind: KindUpgrade, Message: fmt.Sprintf("升级到 %s，%s 内健康检查不通过、或通过后 %s 内退出 %d 次或连续 %d 次健康检查失败将回滚", u.Exe, o.UpgradeGrace, o.UpgradeWatch, UpgradeCrashes, upgradeHealthFailures), Exe: u.Exe, PID: r.pid})
				exe, prev, m, backoff, watchUntil = u.Exe, previous, modeUpgrade, o.BackoffMin, time.Time{}
				s.beginUpgrade()
				continue
			}
		}
		rollback := r.healthLost || (m == modeUpgrade && !r.healthy)
		if inWatch && !rollback {
			since := r.at.Sub(watchUntil.Add(-o.UpgradeWatch)).Round(100 * time.Millisecond)
			if !r.selfInflicted() {
				r.note = fmt.Sprintf("通过健康检查 %s 后被外部结束（不计入回滚）", since)
			} else {
				crashes++
				r.note = fmt.Sprintf("通过健康检查 %s 后第 %d 次退出（观察期 %s 内退出 %d 次即回滚）", since, crashes, o.UpgradeWatch, UpgradeCrashes)
				rollback = crashes >= UpgradeCrashes
			}
		}
		reason := r.describe()
		if rollback {
			watchUntil = time.Time{}
			old, err := s.rollback(exe, prev, r)
			s.upgradeFiles = nil
			if err == nil {
				exe, m, backoff = old, modeNormal, o.BackoffMin
				if !everHealthy {
					m = modeFirst
				}
				continue
			}
			// A different installation may own Link now. Retry the admitted
			// executable with backoff, without attempting another rollback.
			reason += fmt.Sprintf("；回滚失败（%v），继续使用 %s", err, exe)
			m = modeWatch
		}
		if r.uptime >= o.HealthyUptime {
			backoff = o.BackoffMin
		}
		s.record(Event{Kind: KindCrash, Message: "serve " + reason + "，" + backoff.String() + " 后重启", Exe: exe, PID: r.pid, ExitCode: r.code, Signal: r.signal, Uptime: r.uptime.Seconds(), Tail: r.tail})
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		s.mu.Lock()
		s.status.Restarts++
		s.mu.Unlock()
		backoff = min(backoff*2, o.BackoffMax)
	}
	if m == modeUpgrade && prev.link.Path != "" {
		if err := s.cancelUpgrade(exe, prev.link); err != nil {
			return fmt.Errorf("取消升级时恢复链接失败：%w", err)
		}
	}
	return nil
}

func (s *supervisor) discardUpgrade() bool {
	if err := os.Remove(UpgradeFile(s.o.StateDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.logf("清理升级交接记录失败：%v", err)
		return false
	}
	return true
}

// Publish and restore under the same store lock, using the supervisor's
// configured link even when an older child has already moved it.
func (s *supervisor) installLayout() (install.Layout, error) {
	layout, err := install.DefaultLayout()
	if err != nil {
		return layout, err
	}
	layout.Link = s.o.Link
	return layout, nil
}

// Recheck the staged bytes and the original installation under the same
// lock as publication. Never use a link supplied by the child as the store.
func (s *supervisor) acceptUpgrade(ctx context.Context, u Upgrade, pid int, previous *previousBinary) error {
	check := func() error {
		if s.o.Preflight != nil {
			return s.o.Preflight(u.Exe, u.Confirm)
		}
		return nil
	}
	p := u.Pending
	if p == nil {
		if err := check(); err != nil {
			return err
		}
		sum, err := install.FileSHA(u.Exe)
		if err != nil {
			return err
		}
		s.upgradeSHA = sum
		return nil
	}
	if p.PID != pid || s.o.Link == "" {
		return errors.New("升级交接与当前服务不符")
	}
	layout, err := s.installLayout()
	if err != nil {
		return err
	}
	_, err = layout.InstallChecked(u.Exe, p.Version, p.SHA256, func(bin, savedPlain string) error {
		if bin != u.Exe {
			return errors.New("升级交接路径与安装目录不符")
		}
		if err := check(); err != nil {
			return err
		}
		target, err := layout.CheckLink(p.Link)
		if err != nil {
			return err
		}
		old, err := previous.executable(u.Exe)
		if err != nil {
			return err
		}
		if savedPlain != "" {
			target.Path = savedPlain
			if sameLinkTarget(layout.Link, old.Path) {
				previous.saved = savedPlain
			}
		}
		previous.link = cmp.Or(target, old)
		return ctx.Err()
	}, previous.exe, previous.saved)
	if err == nil {
		s.upgradeSHA = p.SHA256 // verified by InstallChecked under the store lock
	}
	return err
}

type mode int

const (
	modeFirst mode = iota
	modeNormal
	modeUpgrade
	modeWatch // a restart triggered during UpgradeWatch, bounded by UpgradeGrace
)

type result struct {
	healthy    bool // answered its health check at least once
	pid        int
	image      os.FileInfo // identity at launch, before an install can move the executable
	code       *int
	signal     string
	err        error     // start failed
	at         time.Time // exit or missed deadline, before waiting for shutdown
	uptime     time.Duration
	tail       string
	timeout    bool      // stopped for not answering in time
	healthLost bool      // consecutive failed health checks during UpgradeWatch
	watchUntil time.Time // set when a new binary first answers
	note       string    // why an exit fails an upgrade, ahead of describe
}

// selfInflicted reports whether serve ended by its own fault: it could not
// start or answer in time, exited non-zero (a Go panic exits 2) or got a
// crash signal. SIGKILL (the OOM killer, kill -9), SIGTERM, SIGINT and
// SIGHUP (pkill, a stop) and a clean exit come from outside and do not fail
// an upgrade (BG21-03). A watch restart that does not answer counts once
// like a crash, not as a rollback of its own (BG48-02).
func (r result) selfInflicted() bool {
	if r.err != nil || r.timeout {
		return true
	}
	if r.code != nil {
		return *r.code != 0
	}
	switch r.signal {
	case "", syscall.SIGKILL.String(), syscall.SIGTERM.String(), syscall.SIGINT.String(), syscall.SIGHUP.String():
		return false
	}
	return true
}

func (r result) describe() string {
	if r.note != "" {
		n := r.note
		r.note = ""
		return n + "：" + r.describe()
	}
	switch {
	case r.err != nil:
		return "无法启动：" + r.err.Error()
	case r.timeout:
		return "没有在时限内通过健康检查"
	case r.healthLost:
		return fmt.Sprintf("观察期内连续 %d 次健康检查失败", upgradeHealthFailures)
	case r.signal != "":
		return "被信号 " + r.signal + " 结束"
	case r.code != nil:
		return "退出（代码 " + strconv.Itoa(*r.code) + "）"
	}
	return "退出"
}

// runChild runs one serve until it exits, ctx ends, or it fails startup or
// upgrade health checks. serve writes loomd.log itself
// (its stdout and stderr are the log file, which it takes over with
// rotation): it keeps running and logging when the supervisor dies.
func (s *supervisor) runChild(ctx context.Context, exe string, m mode, watchUntil time.Time) result {
	o := s.o
	image, err := os.Stat(exe)
	if err != nil {
		return result{err: err, at: time.Now()}
	}
	logFile, err := os.OpenFile(o.Log.Path(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return result{err: err, at: time.Now()}
	}
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		logFile.Close()
		return result{err: err, at: time.Now()}
	}
	cmd := exec.Command(exe, o.Args...)
	parent := strconv.Itoa(os.Getpid())
	cmd.Env = append(StripCallerEnv(o.Env), EnvSupervised+"="+parent, EnvStageUpdate+"="+parent)
	cmd.Dir = o.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logFile, logFile
	started := time.Now()
	err = cmd.Start()
	logFile.Close()
	devnull.Close()
	if err != nil {
		s.logf("无法启动 %s：%v", exe, err)
		return result{err: err, at: time.Now()}
	}
	pid := cmd.Process.Pid
	s.mu.Lock()
	s.healthy = false
	summaries := s.resetReportErrorsLocked()
	s.status.Serve, s.status.Exe = pid, exe
	s.mu.Unlock()
	for _, line := range summaries {
		s.logf("%s", line)
	}
	s.logf("serve %d 已启动（%s）", pid, exe)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	childCtx, cancelChild := context.WithCancel(ctx)
	defer cancelChild()
	healthy := make(chan time.Time)
	healthLost := make(chan time.Time, 1)
	go s.probeChild(childCtx, pid, m, watchUntil, healthy, healthLost)
	var deadline <-chan time.Time
	switch m {
	case modeFirst:
		deadline = time.After(o.StartTimeout)
	case modeUpgrade, modeWatch:
		deadline = time.After(o.UpgradeGrace)
	}
	notify := time.NewTicker(o.NotifyEvery)
	defer notify.Stop()
	r := result{pid: pid, image: image}
	finish := func(at time.Time, err error) result {
		cancelChild()
		r.at = at
		r.uptime = time.Since(started)
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				r.signal = ws.Signal().String()
			} else {
				c := exit.ExitCode()
				r.code = &c
			}
		} else if err == nil {
			c := 0
			r.code = &c
		}
		r.tail = s.logTail(40)
		s.mu.Lock()
		s.healthy = false
		s.status.Serve = 0
		s.flushCtx = nil
		s.mu.Unlock()
		return r
	}
	for {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			s.healthy = false
			s.flushCtx = nil
			s.mu.Unlock()
			cancelChild()
			s.stop(cmd, done)
			return r
		case err := <-done:
			r := finish(time.Now(), err)
			// A clean or external exit while draining isn't health loss.
			// After we send TERM ourselves the original failure stands.
			if r.healthLost && !r.selfInflicted() {
				r.healthLost = false
			}
			return r
		case until := <-healthy:
			deadline = nil
			r.healthy = true
			if m == modeUpgrade {
				r.watchUntil = until
				s.record(Event{Kind: KindUpgraded, Message: fmt.Sprintf("新版本 %s 已通过健康检查；%s 内退出 %d 次或连续 %d 次健康检查失败仍会回滚", exe, o.UpgradeWatch, UpgradeCrashes, upgradeHealthFailures), Exe: exe, PID: pid})
			}
			s.mu.Lock()
			s.healthy = true
			s.flushCtx = childCtx
			s.mu.Unlock()
			s.logf("serve %d 健康检查通过", pid)
			s.triggerFlush()
		case at := <-deadline:
			cancelChild()
			r.timeout = !r.healthy
			s.logf("serve %d %s，结束它", pid, r.describe())
			return finish(at, s.stop(cmd, done))
		case since, ok := <-healthLost:
			healthLost = nil
			if !ok {
				// A healthy child may outlive the watch indefinitely.
				s.upgradeFiles = nil
				continue
			}
			// Both a handover and a clean shutdown close the listener first.
			// Charge time spent probing since the first failure to the drain.
			cancelChild()
			notify.Stop()
			r.healthLost = true
			deadline = time.After(time.Until(since.Add(ServeDrainGrace)))
		case <-notify.C:
			s.triggerFlush()
		}
	}
}

// probeChild reports readiness once. An upgrade keeps the same probe loop
// until its original watch deadline, including across child restarts.
func (s *supervisor) probeChild(ctx context.Context, pid int, m mode, until time.Time, healthy, lost chan<- time.Time) {
	started := time.Now()
	timer := time.NewTimer(0)
	defer timer.Stop()
	watching, failures := false, 0
	var firstFailure time.Time
	// A response can arrive at the deadline before the context's timer
	// has run. Only the post-readiness probes are bound by watchUntil.
	ended := func() bool {
		return ctx.Err() != nil || watching && !time.Now().Before(until)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if ended() {
			return
		}
		hc, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := s.o.Health(hc, pid)
		cancel()
		if ended() {
			return // a stop or the end of the watch is not a failed check
		}
		wait := s.o.HealthEvery
		switch {
		case !watching && err != nil:
			if time.Since(started) < time.Second {
				wait = min(20*time.Millisecond, wait)
			}
		case !watching:
			if m == modeUpgrade {
				until = time.Now().Add(s.o.UpgradeWatch)
			}
			select {
			case healthy <- until:
				defer close(lost) // the watch ends only after readiness
			case <-ctx.Done():
				return
			}
			if !time.Now().Before(until) {
				return
			}
			watching = true
			var stop context.CancelFunc
			ctx, stop = context.WithDeadline(ctx, until)
			defer stop()
		case err == nil:
			failures = 0
		default:
			if failures == 0 {
				firstFailure = time.Now()
			}
			failures++
			if failures >= upgradeHealthFailures {
				lost <- firstFailure
				return
			}
		}
		timer.Reset(wait)
	}
}

// logTail is the end of loomd.log (serve's last words and the
// supervisor's own lines) for a crash record.
func (s *supervisor) logTail(n int) string {
	lines, err := logrotate.Tail(s.o.Log.Path(), n, s.o.LogOptions)
	if err != nil {
		return ""
	}
	return strings.Join(lines, "\n")
}

// stop ends serve: SIGTERM, SIGKILL after StopGrace. Only serve itself is
// signalled; ptyd and the terminals run in their own sessions.
func (s *supervisor) stop(cmd *exec.Cmd, done <-chan error) error {
	cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-done:
		return err
	case <-time.After(s.o.StopGrace):
		cmd.Process.Kill()
		return <-done
	}
}

// A plain-file install renames the running binary to Upgrade.Previous and
// replaces its original path with a link. Only the file we ran can tell us
// which state to restore, even if a later install has changed both paths.
type previousBinary struct {
	exe, saved string
	image      os.FileInfo
	link       install.RollbackTarget // the installation may differ from the running image
}

// CheckRollbackBinary verifies that path still names the captured executable.
func CheckRollbackBinary(path string, image os.FileInfo) error {
	return (install.RollbackTarget{Path: path, Image: image}).Check()
}

func (p previousBinary) executable(failed string) (install.RollbackTarget, error) {
	old := install.RollbackTarget{Path: p.exe, Image: p.image}
	check := func() error {
		if sameLinkTarget(old.Path, failed) {
			return fmt.Errorf("无效的旧版本路径 %q", old.Path)
		}
		return old.Check()
	}
	err := check()
	if err == nil {
		return old, nil
	}
	if p.saved == "" || p.saved == p.exe {
		return install.RollbackTarget{}, err
	}
	old.Path = p.saved
	if savedErr := check(); savedErr != nil {
		return install.RollbackTarget{}, errors.Join(err, savedErr)
	}
	return old, nil
}

// The candidate has stopped. Preserve its writes before restoring files
// the next executable cannot read.
func (s *supervisor) prepareRollback(prev install.RollbackTarget) (string, error) {
	note := s.backupNewState()
	if s.o.BeforeRollback != nil {
		state, err := s.o.BeforeRollback(prev.Path, prev.Image)
		if err != nil {
			return "", fmt.Errorf("%w%s", err, note)
		}
		note += state
	}
	return note, nil
}

// A stop before readiness restores the installation without restarting
// serve or recording a failed build. A later install owns its own state.
func (s *supervisor) cancelUpgrade(failed string, prev install.RollbackTarget) error {
	layout, err := s.installLayout()
	if err != nil {
		return err
	}
	_, err = layout.RestoreLink(failed, prev, func() error {
		note, err := s.prepareRollback(prev)
		if note != "" {
			s.logf("取消升级%s", note)
		}
		return err
	})
	return err
}

func (s *supervisor) rollback(failed string, previous previousBinary, r result) (string, error) {
	prev, err := previous.executable(failed)
	if err != nil {
		return "", err
	}
	note, err := s.prepareRollback(prev)
	if err != nil {
		return "", err
	}
	// State restoration can outlive the executable we intend to restart.
	// RestoreLink checks the installation, which may be a different image.
	if err := prev.Check(); err != nil {
		return "", fmt.Errorf("%w%s", err, note)
	}
	record := RolledBack{SHA256: s.upgradeSHA, Exe: failed, Reason: r.describe()}
	if err := recordRolledBack(s.o.StateDir, record); err != nil {
		s.logf("记录已回滚的版本失败：%v", err)
	}
	msg := fmt.Sprintf("新版本 %s %s，已回滚到 %s", failed, record.Reason, prev.Path)
	msg += s.restoreLinkNote(failed, cmp.Or(previous.link, prev)) + note
	s.mu.Lock()
	s.status.Rollbacks++
	s.mu.Unlock()
	s.record(Event{Kind: KindRollback, Message: msg, Exe: failed, PID: r.pid, ExitCode: r.code, Signal: r.signal, Uptime: r.uptime.Seconds(), Tail: r.tail})
	return prev.Path, nil
}

// A newer install or the user may already have moved the link.
func (s *supervisor) restoreLinkNote(failed string, prev install.RollbackTarget) string {
	link := s.o.Link
	if link == "" {
		return ""
	}
	layout, err := s.installLayout()
	var changed bool
	if err == nil {
		changed, err = layout.RestoreLink(failed, prev, nil)
	}
	if err != nil {
		return fmt.Sprintf("；切回 %s 失败：%v", link, err)
	}
	if !changed {
		return fmt.Sprintf("（%s 已不指向新版本，未改动）", link)
	}
	return ""
}

// A new file can have an mtime earlier than the switch. Compare files
// across the handover instead of comparing filesystem and wall clocks.
type backupStamp struct {
	dev, ino           uint64
	size, mtime, ctime int64
}

func (s *supervisor) beginUpgrade() {
	if len(s.o.Backup) == 0 {
		return
	}
	s.upgradeAt = time.Now()
	s.upgradeFiles = make(map[string]backupStamp)
	errs := s.walkBackupFiles(func(_, rel string, stamp backupStamp) error {
		s.upgradeFiles[rel] = stamp
		return nil
	})
	if len(errs) > 0 {
		s.logf("升级前未能检查的文件将在回滚时一并备份：%s", strings.Join(errs, "；"))
	}
}

func (s *supervisor) walkBackupFiles(visit func(path, rel string, stamp backupStamp) error) []string {
	own, _ := filepath.EvalSymlinks(s.o.StateDir)
	skip := map[string]bool{}
	for _, dir := range s.o.Skip {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			skip[real] = true
		}
	}
	shallow := map[string][]string{}
	for dir, names := range s.o.ShallowDirs {
		if real, err := filepath.EvalSymlinks(dir); err == nil && len(names) > 0 {
			shallow[real] = names
		}
	}
	logs := map[string]bool{} // the log is not state; the events keep its tail
	for _, p := range logrotate.Files(s.o.Log.Path(), s.o.LogOptions) {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			logs[real] = true
		}
	}
	var errs []string
	statVisit := func(name, root, p string) {
		if logs[p] {
			return
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return
		}
		if s.o.SkipFile != nil && s.o.SkipFile(filepath.ToSlash(filepath.Join(name, rel)), filepath.Base(p)) {
			return
		}
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Sprintf("%s: %v", p, err))
			}
			return
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0111 != 0 {
			return
		}
		stamp := backupStamp{uint64(st.Dev), uint64(st.Ino), st.Size, st.Mtim.Nano(), st.Ctim.Nano()}
		if err := visit(p, filepath.Join(name, rel), stamp); err != nil {
			errs = append(errs, err.Error())
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.o.Backup)) {
		root, err := filepath.EvalSymlinks(s.o.Backup[name])
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err.Error())
			}
			continue
		}
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				errs = append(errs, err.Error())
				return nil
			case d.IsDir() && (p == own || skip[p]):
				return filepath.SkipDir
			case d.IsDir() && shallow[p] != nil:
				allowed := shallow[p]
				children, rerr := os.ReadDir(p)
				if rerr != nil {
					if !errors.Is(rerr, os.ErrNotExist) {
						errs = append(errs, fmt.Sprintf("%s: %v", p, rerr))
					}
					return filepath.SkipDir
				}
				for _, child := range children {
					if !child.IsDir() {
						statVisit(name, root, filepath.Join(p, child.Name()))
						continue
					}
					sub := filepath.Join(p, child.Name())
					for _, fname := range allowed {
						statVisit(name, root, filepath.Join(sub, fname))
					}
				}
				return filepath.SkipDir
			case !d.Type().IsRegular() || logs[p]:
				return nil
			}
			statVisit(name, root, p)
			return nil
		})
	}
	return errs
}

// An in-place migration can preserve every timestamp and the size. For
// registered state use the digest already captured by upgrade preflight.
func (s *supervisor) preUpgradeHashes() map[string]string {
	root := cmp.Or(s.o.Backup["state"], filepath.Dir(s.o.StateDir))
	snaps, err := statefile.Snapshots(statefile.Dirs{State: root})
	if err != nil {
		s.logf("读取升级前快照失败：%v", err)
		return nil
	}
	for _, snap := range snaps {
		if snap.Reason == statefile.ReasonPreUpgrade && !snap.Created.After(s.upgradeAt) {
			hashes := make(map[string]string, len(snap.Files))
			for _, f := range snap.Files {
				hashes[filepath.Join(string(f.Root), f.Rel)] = f.SHA256
			}
			return hashes
		}
	}
	return nil
}

// Keep the newest BackupKeep sets. Report individual copy failures in
// the rollback note and continue with the other files.
func (s *supervisor) backupNewState() string {
	if s.upgradeFiles == nil {
		return ""
	}
	base := filepath.Join(s.o.StateDir, "rollback-backups")
	dest := filepath.Join(base, time.Now().UTC().Format("20060102T150405.000000000Z"))
	hashes := s.preUpgradeHashes()
	n := 0
	errs := s.walkBackupFiles(func(path, rel string, stamp backupStamp) error {
		old, existed := s.upgradeFiles[rel]
		sameStamp := existed && old == stamp
		if sameStamp && hashes[rel] == "" {
			return nil
		}
		in, err := paths.OpenRegular(path, os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		defer in.Close()
		if sameStamp {
			h := sha256.New()
			if _, err := io.Copy(h, io.NewSectionReader(in, 0, stamp.size)); err != nil {
				return err
			}
			if fmt.Sprintf("%x", h.Sum(nil)) == hashes[rel] {
				return nil
			}
		}
		if err := copyFile(in, filepath.Join(dest, rel)); err != nil {
			return err
		}
		n++
		return nil
	})
	if entries, err := os.ReadDir(base); err == nil {
		for _, e := range entries[:max(len(entries)-BackupKeep, 0)] {
			os.RemoveAll(filepath.Join(base, e.Name()))
		}
	}
	var note string
	if n > 0 {
		note = fmt.Sprintf("；新版本写过的 %d 个文件已备份到 %s", n, dest)
	}
	if len(errs) > 0 {
		note += fmt.Sprintf("；%d 个文件没能备份：%s", len(errs), strings.Join(errs, "；"))
	}
	return note
}

func copyFile(in *os.File, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

func sameLinkTarget(link, target string) bool {
	if link == target {
		return true
	}
	li, lerr := os.Lstat(link)
	ti, terr := os.Lstat(target)
	return lerr == nil && terr == nil && os.SameFile(li, ti)
}

func defaultProcAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	if uid, ok := procid.UID(pid); ok && uid != uint32(os.Getuid()) {
		return false
	}
	return !procid.Zombie(pid)
}

// watchPTYD reports ptyd going away; it never starts or stops ptyd.
func (s *supervisor) watchPTYD(ctx context.Context) {
	startOf := s.procStart
	if startOf == nil {
		startOf = procid.Start
	}
	aliveOf := s.procAlive
	if aliveOf == nil {
		aliveOf = defaultProcAlive
	}
	ping := s.o.PTYDPingContext
	if ping == nil {
		if s.o.PTYDPing == nil {
			return
		}
		ping = func(context.Context) (int, error) {
			return s.o.PTYDPing()
		}
	}
	last := 0
	lastStart := ""
	unresponsive := false
	for {
		if ctx.Err() != nil {
			return
		}
		pid, err := ping(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			pid = 0
		}
		if pid <= 0 {
			stillAlive := false
			if last > 0 && lastStart != "" {
				curStart := startOf(last)
				if curStart == lastStart || (curStart == "" && aliveOf(last)) {
					stillAlive = true
				}
			}
			if stillAlive {
				if !unresponsive {
					unresponsive = true
					if err != nil {
						s.logf("ptyd（pid %d）暂未响应健康检查，进程仍在运行：%v", last, err)
					} else {
						s.logf("ptyd（pid %d）暂未响应健康检查，进程仍在运行", last)
					}
				}
			} else {
				if last > 0 {
					if s.o.PTYDConsumeHandoff != nil && s.o.PTYDConsumeHandoff(last) {
						s.logf("ptyd（pid %d）已按无损交接退出，终端保留情况由 Argo 服务比对", last)
					} else {
						s.record(Event{Kind: KindPTYDExit, Message: fmt.Sprintf("ptyd（pid %d）已退出，远程上的终端随之结束", last), PID: last})
					}
				}
				last = 0
				lastStart = ""
				unresponsive = false
				s.mu.Lock()
				s.status.PTYD = 0
				s.mu.Unlock()
			}
		} else {
			start := startOf(pid)
			replaced := last > 0 && (pid != last || (lastStart != "" && start != "" && start != lastStart))
			if replaced {
				if s.o.PTYDConsumeHandoff != nil && s.o.PTYDConsumeHandoff(last) {
					s.logf("ptyd（pid %d -> %d）已按无损交接重启，终端保留情况由 Argo 服务比对", last, pid)
				} else {
					s.record(Event{Kind: KindPTYDExit, Message: fmt.Sprintf("ptyd（pid %d）已退出，现在运行的是新的 ptyd %d；之前的终端已结束", last, pid), PID: last})
				}
			} else if unresponsive {
				s.logf("ptyd（pid %d）已恢复响应健康检查", pid)
			}
			if pid != last || replaced {
				lastStart = start
			} else if lastStart == "" && start != "" {
				lastStart = start
			}
			last = pid
			unresponsive = false
			s.mu.Lock()
			s.status.PTYD = pid
			s.mu.Unlock()
		}
		timer := time.NewTimer(s.o.PTYDEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// record logs, persists and queues an event.
func (s *supervisor) record(e Event) {
	e.Time = time.Now().UTC()
	e.ID = fmt.Sprintf("supervise-%s-%d", e.Kind, e.Time.UnixNano())
	s.logf("%s", e.Message) // serve's own last lines are in the log already
	b, _ := json.Marshal(e)
	if err := logrotate.Append(EventsFile(s.o.StateDir), append(b, '\n'), EventsLog); err != nil {
		s.logf("记录事件失败：%v", err)
		if e.Kind != KindLogError && logrotate.IsNoSpace(err) {
			defer s.record(Event{Kind: KindLogError, Message: err.Error()})
		}
	}
	s.mu.Lock()
	s.status.Events = append(s.status.Events, e)
	if n := len(s.status.Events); n > MaxEvents {
		copy(s.status.Events, s.status.Events[n-MaxEvents:])
		clear(s.status.Events[MaxEvents:])
		s.status.Events = s.status.Events[:MaxEvents]
		if len(s.pending) > 0 {
			kept := s.pending[:0]
			for _, id := range s.pending {
				for i := range s.status.Events {
					if s.status.Events[i].ID == id {
						kept = append(kept, id)
						break
					}
				}
			}
			clear(s.pending[len(kept):])
			s.pending = kept
		}
	}
	if e.Alert() {
		s.pending = append(s.pending, e.ID)
	}
	s.mu.Unlock()
}

// startFlushWorker runs status reporting and alert notification on a single
// background goroutine so runChild never blocks <-done behind control.sock
// timeouts.
func (s *supervisor) startFlushWorker(ctx context.Context) {
	s.flushCh = make(chan struct{}, 1)
	s.flushWG.Add(1)
	go func() {
		defer s.flushWG.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.flushCh:
			}
			if ctx.Err() != nil {
				return
			}
			s.mu.Lock()
			fctx := s.flushCtx
			healthy := s.healthy
			s.mu.Unlock()
			if !healthy || fctx == nil {
				continue
			}
			s.flush(fctx)
		}
	}()
}

// triggerFlush coalesces a flush request for the single-flight background
// worker without blocking the caller.
func (s *supervisor) triggerFlush() {
	if s.flushCh == nil {
		return
	}
	select {
	case s.flushCh <- struct{}{}:
	default:
	}
}

// flush reports the status to serve and shows pending alerts on the Mac;
// an alert stays pending until a page took it.
func (s *supervisor) flush(ctx context.Context) {
	s.mu.Lock()
	if !s.healthy {
		s.mu.Unlock()
		return
	}
	st := s.snapshot()
	var todo []Event
	for _, id := range s.pending {
		for _, e := range st.Events {
			if e.ID == id {
				todo = append(todo, e)
			}
		}
	}
	s.mu.Unlock()
	if s.o.Report != nil {
		rc, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.o.Report(rc, st)
		cancel()
		if ctx.Err() == nil {
			if err != nil {
				log, summaries := s.noteReportError(err.Error(), time.Now())
				for _, line := range summaries {
					s.logf("%s", line)
				}
				if log {
					s.logf("向 serve 报告状态失败：%v", err)
				}
			} else {
				s.mu.Lock()
				summaries := s.resetReportErrorsLocked()
				s.mu.Unlock()
				for _, line := range summaries {
					s.logf("%s", line)
				}
			}
		}
	}
	if s.o.Notify == nil || ctx.Err() != nil {
		return
	}
	for _, e := range todo {
		if ctx.Err() != nil {
			return
		}
		nc, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.o.Notify(nc, e)
		cancel()
		if err != nil {
			return // no page yet; try again on the next tick
		}
		s.mu.Lock()
		s.pending = removeID(s.pending, e.ID)
		for i := range s.status.Events {
			if s.status.Events[i].ID == e.ID {
				s.status.Events[i].Notified = true
			}
		}
		s.mu.Unlock()
	}
}

func removeID(ids []string, id string) []string {
	out := ids[:0]
	for _, v := range ids {
		if v != id {
			out = append(out, v)
		}
	}
	return out
}

// snapshot copies the status; s.mu is held.
func (s *supervisor) snapshot() Status {
	st := s.status
	st.Events = append([]Event(nil), s.status.Events...)
	return st
}

func (s *supervisor) logf(format string, args ...any) {
	fmt.Fprintf(s.o.Log, "%s supervise: %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, args...))
}

// RolledBack is one loomd binary the supervisor rolled back, kept in
// rolledback.json until explicitly cleared on this host.
type RolledBack struct {
	SHA256 string    `json:"sha256"`
	Exe    string    `json:"exe"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// MaxRolledBack bounds rolledback.json; the oldest records go first.
const MaxRolledBack = 16

// RolledBackFile is the persistent list of rolled-back binaries.
func RolledBackFile(stateDir string) string { return filepath.Join(stateDir, "rolledback.json") }

// LoadRolledBack distinguishes an empty history from a history an updater
// cannot verify.
func LoadRolledBack(stateDir string) ([]RolledBack, error) {
	b, err := os.ReadFile(RolledBackFile(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []RolledBack
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("rolledback.json: %w", err)
	}
	return list, nil
}

// ClearRolledBack allows an explicit update to retry a failed release.
func ClearRolledBack(stateDir string) error {
	if err := os.Remove(RolledBackFile(stateDir)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func recordRolledBack(stateDir string, failed RolledBack) error {
	history, err := LoadRolledBack(stateDir)
	if err != nil {
		return err
	}
	list := history[:0]
	for _, r := range history {
		if r.SHA256 != failed.SHA256 {
			list = append(list, r)
		}
	}
	failed.At = time.Now().UTC()
	list = append(list, failed)
	if n := len(list); n > MaxRolledBack {
		list = list[n-MaxRolledBack:]
	}
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return statefile.WriteAtomic(RolledBackFile(stateDir), b)
}
