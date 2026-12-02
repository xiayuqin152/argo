package worktreesetup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/hostenv"
	"loom/internal/paths"
)

// activeRuns maps a worktree path to the cancel function of its running
// initialisation. It only guards this process; a stale "running" row left by
// a crashed daemon is treated as failed when it is read.
var (
	runMu      sync.Mutex
	activeRuns = map[string]context.CancelCauseFunc{}
)

// ErrCancelled is the cause recorded when the user stops a running
// initialisation (「跳过初始化直接启动」, FT72-01).
var ErrCancelled = errors.New("初始化已被用户停止（跳过初始化直接启动）")

func logDir() (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "worktree-setup")
	if err := paths.PrivateDir(p); err != nil {
		return "", err
	}
	return p, nil
}

func logPath(worktree, kind string) (string, error) {
	dir, err := logDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(worktree))
	return filepath.Join(dir, hex.EncodeToString(sum[:])[:16]+"-"+kind+".log"), nil
}

// Begin assigns a port segment to an Argo-created worktree and starts its
// initialisation in the background. It returns as soon as the state is
// persisted; callers that must not start an Agent before the checkout is
// ready use RunSync instead.
func Begin(repoPath, worktreePath string) (Status, error) {
	c, cfg, a, err := ensureAllocation(repoPath, worktreePath)
	if err != nil {
		return Status{}, err
	}
	// statusOf reconciles an attempt whose owner is gone. A live run (this
	// process's active table or another loomd's owner identity) is left alone.
	st := statusOf(c.Path)
	switch st.State {
	case StateRunning, StatePending, StateSucceeded, StateFailed:
		return st, nil
	}
	if cfg.Empty() {
		return finishEmpty(c.Path, a)
	}
	run, ctx, cancel, err := claimRun(c.Path, a)
	if err != nil {
		return statusOf(c.Path), err
	}
	executeAsync(ctx, cancel, c.Path, c.Repo, cfg, run)
	return statusFrom(c.Path, run), nil
}

func finishEmpty(worktree string, a Allocation) (Status, error) {
	now := time.Now().UTC()
	a.State = StateSucceeded
	a.Finished = &now
	if a.Started.IsZero() {
		a.Started = now
	}
	err := withLock(func(f *file) error {
		f.Allocations[worktree] = a
		return nil
	})
	return statusFrom(worktree, a), err
}

// Skip allocates a port segment for a worktree whose initialisation the user
// explicitly chose not to run. It records a succeeded state with the marker
// command so ARGO_* variables still work and the UI does not claim it ran.
func Skip(repoPath, worktreePath string) (Status, error) {
	c, _, a, err := ensureAllocation(repoPath, worktreePath)
	if err != nil {
		return Status{}, err
	}
	st := statusOf(c.Path)
	switch st.State {
	case StateRunning, StatePending:
		return st, fmt.Errorf("%w：工作树正在初始化：%s", ErrConflict, c.Path)
	case StateSucceeded, StateFailed:
		return st, nil
	}
	now := time.Now().UTC()
	a.State, a.Started, a.Finished = StateSucceeded, now, &now
	a.Command = "（已跳过初始化）"
	a.Error, a.ExitCode = "", nil
	if err := saveAllocation(c.Path, a); err != nil {
		return Status{}, err
	}
	return statusFrom(c.Path, a), nil
}

// RunSync initialises a worktree in the caller's goroutine. LD task starts use
// it so the Agent process is never spawned before a failed setup is known.
func RunSync(repoPath, worktreePath string) (Status, error) {
	c, cfg, a, err := ensureAllocation(repoPath, worktreePath)
	if err != nil {
		return Status{}, err
	}
	st := statusOf(c.Path)
	if st.State == StateRunning || st.State == StatePending {
		return st, fmt.Errorf("%w：工作树正在初始化：%s", ErrConflict, c.Path)
	}
	if cfg.Empty() {
		return finishEmpty(c.Path, a)
	}
	run, ctx, cancel, err := claimRun(c.Path, a)
	if err != nil {
		return statusOf(c.Path), err
	}
	defer releaseRun(c.Path, cancel)
	ctxRun, cancelRun := context.WithTimeout(ctx, cfg.timeout())
	defer cancelRun()
	return executeInContext(ctxRun, c.Path, c.Repo, cfg, run)
}

// Retry starts initialisation again for an existing Argo worktree. The
// previous segment is reused. It returns immediately with the running state.
func Retry(worktreePath string) (Status, error) {
	c, err := Resolve(worktreePath)
	if err != nil {
		return Status{}, err
	}
	if !c.Worktree {
		return Status{}, fmt.Errorf("%w：%s 不是仓库的工作树；初始化只能在工作树里运行", ErrInvalid, worktreePath)
	}
	c2, cfg, a, err := ensureAllocation(c.Repo, c.Path)
	if err != nil {
		return Status{}, err
	}
	c = c2
	// statusOf reconciles a row left behind by a crashed daemon; retrying such
	// a worktree must not be refused forever.
	cur := statusOf(c.Path)
	if cur.State == StateRunning || cur.State == StatePending {
		return cur, fmt.Errorf("%w：工作树正在初始化：%s", ErrConflict, c.Path)
	}
	if cur.Port != 0 {
		a.Port = cur.Port
	}
	if cfg.Empty() {
		return finishEmpty(c.Path, a)
	}
	run, ctx, cancel, err := claimRun(c.Path, a)
	if err != nil {
		return statusOf(c.Path), err
	}
	executeAsync(ctx, cancel, c.Path, c.Repo, cfg, run)
	return statusFrom(c.Path, run), nil
}

// Wait blocks until path's initialisation reaches succeeded or failed, or ctx
// ends. A worktree without an allocation reports StateNone immediately.
func Wait(ctx context.Context, path string) (Status, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		c, err := Resolve(path)
		if err != nil {
			return Status{}, err
		}
		s := statusOf(c.Path)
		switch s.State {
		case StateNone, StateSucceeded, StateFailed:
			return s, nil
		case StateUnknown:
			return s, errors.New(s.Error)
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-ticker.C:
		}
	}
}

func ensureAllocation(repoPath, worktreePath string) (Checkout, Config, Allocation, error) {
	c, err := Resolve(worktreePath)
	if err != nil {
		return Checkout{}, Config{}, Allocation{}, err
	}
	if !c.Worktree {
		return Checkout{}, Config{}, Allocation{}, fmt.Errorf("%w：%s 不是仓库的工作树；初始化只能在工作树里运行", ErrInvalid, worktreePath)
	}
	if repoPath != "" {
		if rc, err := Resolve(repoPath); err == nil && rc.Repo != c.Repo {
			return Checkout{}, Config{}, Allocation{}, fmt.Errorf("%s 不属于仓库 %s", worktreePath, rc.Repo)
		}
	}
	var cfg Config
	var a Allocation
	err = withLock(func(f *file) error {
		cfg = f.Repos[c.Repo]
		if existing, ok := f.Allocations[c.Path]; ok {
			a = existing
			return nil
		}
		port, err := allocateLocked(f)
		if err != nil {
			return err
		}
		a = Allocation{Repo: c.Repo, Port: port, State: StateNone, Started: time.Now().UTC()}
		f.Allocations[c.Path] = a
		return nil
	})
	return c, cfg, a, err
}

var errStaleRun = errors.New("初始化记录已被新的执行取代")

// claimRun registers the attempt in this process's active table *before* it
// writes "pending": a concurrent status query then sees a live owner instead
// of treating the row as an orphan.
func claimRun(worktree string, a Allocation) (Allocation, context.Context, context.CancelCauseFunc, error) {
	ctx, cancel := context.WithCancelCause(context.Background())
	runMu.Lock()
	if activeRuns[worktree] != nil {
		runMu.Unlock()
		cancel(nil)
		return a, nil, nil, fmt.Errorf("%w：工作树正在初始化：%s", ErrConflict, worktree)
	}
	activeRuns[worktree] = cancel
	runMu.Unlock()
	now := time.Now().UTC()
	a.State = StatePending
	a.Started = now
	a.OwnerPID, a.OwnerStart = ownerIdentity()
	a.Command, a.Error = "", ""
	a.ExitCode, a.Finished, a.PID = nil, nil, 0
	if err := withLock(func(f *file) error {
		f.Allocations[worktree] = a
		return nil
	}); err != nil {
		releaseRun(worktree, cancel)
		return a, nil, nil, err
	}
	return a, ctx, cancel, nil
}

func releaseRun(worktree string, cancel context.CancelCauseFunc) {
	runMu.Lock()
	delete(activeRuns, worktree)
	runMu.Unlock()
	cancel(nil)
}

// Cancel stops the initialisation this process runs for the worktree that
// contains path and waits until its failure (cause ErrCancelled) is recorded.
// A worktree that is not initialising returns its current state; a run owned
// by another loomd process cannot be stopped from here (ErrConflict).
func Cancel(ctx context.Context, path string) (Status, error) {
	c, err := Resolve(path)
	if err != nil {
		return Status{}, err
	}
	runMu.Lock()
	cancel := activeRuns[c.Path]
	runMu.Unlock()
	if cancel == nil {
		st := statusOf(c.Path)
		if st.State == StateRunning || st.State == StatePending {
			return st, fmt.Errorf("%w：初始化由另一个 Argo 进程执行，无法从这里停止", ErrConflict)
		}
		return st, nil
	}
	cancel(ErrCancelled)
	return Wait(ctx, c.Path)
}

func executeAsync(ctx context.Context, cancel context.CancelCauseFunc, worktree, repo string, cfg Config, a Allocation) {
	go func() {
		defer releaseRun(worktree, cancel)
		ctxRun, cancelRun := context.WithTimeout(ctx, cfg.timeout())
		defer cancelRun()
		_, _ = executeInContext(ctxRun, worktree, repo, cfg, a)
	}()
}

// updateRun applies fn only when the stored row is still the same attempt.
// The runner's terminal write therefore cannot be overwritten by a stale
// orphan judgement, and an old attempt cannot overwrite a newer run.
func updateRun(worktree string, run Allocation, fn func(*Allocation)) (Allocation, error) {
	var out Allocation
	err := withLock(func(f *file) error {
		cur, ok := f.Allocations[worktree]
		if !ok {
			return fmt.Errorf("工作树没有初始化记录：%s", worktree)
		}
		if !sameRun(cur, run) {
			return errStaleRun
		}
		fn(&cur)
		f.Allocations[worktree] = cur
		out = cur
		return nil
	})
	return out, err
}

// executeInContext runs copy + init and records the terminal state.
func executeInContext(ctx context.Context, worktree, repo string, cfg Config, a Allocation) (Status, error) {
	lp, err := logPath(worktree, "init")
	if err != nil {
		return recordFailure(worktree, a, err, nil, "")
	}
	log, err := os.OpenFile(lp, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return recordFailure(worktree, a, fmt.Errorf("创建初始化日志失败：%v", err), nil, "")
	}
	defer log.Close()
	logf := func(format string, args ...any) {
		fmt.Fprintf(log, format+"\n", args...)
	}
	started := time.Now().UTC()
	command := cfg.Init
	if command == "" {
		command = "（只复制文件，没有初始化命令）"
	}
	logf("=== 工作树初始化 %s（run %s）===", started.Format(time.RFC3339), a.Started.Format(time.RFC3339))
	logf("仓库：%s", repo)
	logf("工作树：%s", worktree)
	logf("端口段：%s", a.PortRange())
	logf("ARGO_PORT=%d", a.Port)
	logf("ARGO_ROOT_PATH=%s", repo)
	logf("ARGO_WORKTREE_PATH=%s", worktree)

	// a.Started and the owner identity are the run identity; they are not
	// rewritten here. Every write below is conditional on that identity.
	a, err = updateRun(worktree, a, func(cur *Allocation) {
		cur.State = StateRunning
		cur.Command = command
		cur.Log = lp
		cur.Error, cur.ExitCode, cur.Finished = "", nil, nil
	})
	if err != nil {
		return statusOf(worktree), err
	}

	results, err := copyWorktreeFilesContext(ctx, repo, worktree, cfg)
	for _, r := range results {
		line := fmt.Sprintf("复制 %s：%s", r.Path, r.Action)
		if r.Detail != "" {
			line += "（" + r.Detail + "）"
		}
		logf("%s", line)
	}
	if err != nil {
		logf("初始化失败：%v", err)
		return recordFailure(worktree, a, err, nil, command)
	}

	if strings.TrimSpace(cfg.Init) != "" {
		code, runErr := runShell(ctx, repo, worktree, cfg.Init, a, log)
		if code != nil && *code != 0 {
			a.ExitCode = code
		}
		if runErr != nil {
			msg := runErr.Error()
			switch {
			case errors.Is(context.Cause(ctx), ErrCancelled):
				msg = ErrCancelled.Error()
				a.ExitCode = nil
				code = nil
			case ctx.Err() == context.DeadlineExceeded:
				msg = fmt.Sprintf("初始化命令超时（%s）", cfg.timeout())
				a.ExitCode = nil
				code = nil
			}
			logf("初始化失败：%s", msg)
			return recordFailure(worktree, a, errors.New(msg), code, cfg.Init)
		}
		logf("初始化命令完成")
	}
	// Deterministic regression hook: the command's process has been reaped,
	// but the runner has not written the terminal state yet.
	afterInitCommand(worktree)
	now := time.Now().UTC()
	a, err = updateRun(worktree, a, func(cur *Allocation) {
		cur.State, cur.Finished, cur.Error = StateSucceeded, &now, ""
	})
	if err != nil {
		return statusOf(worktree), err
	}
	logf("=== 初始化成功 %s ===", now.Format(time.RFC3339))
	s := statusFrom(worktree, a)
	return s, nil
}

// afterInitCommand is replaced by tests to widen the window between the
// command exiting and the runner recording success. Production is a no-op.
var afterInitCommand = func(string) {}

func saveAllocation(worktree string, a Allocation) error {
	return withLock(func(f *file) error {
		f.Allocations[worktree] = a
		return nil
	})
}

func recordFailure(worktree string, a Allocation, cause error, code *int, command string) (Status, error) {
	now := time.Now().UTC()
	if a.Log == "" {
		a.Log, _ = logPath(worktree, "init")
	}
	updated, err := updateRun(worktree, a, func(cur *Allocation) {
		cur.State, cur.Finished, cur.Error = StateFailed, &now, cause.Error()
		if code != nil {
			cur.ExitCode = code
		}
		if command != "" {
			cur.Command = command
		}
	})
	if err != nil {
		return statusOf(worktree), cause
	}
	return statusFrom(worktree, updated), cause
}

// runShell executes a configured command in the worktree through the user's
// login shell, streaming stdout and stderr into log. It returns the process
// exit code when one is known.
func runShell(ctx context.Context, repo, worktree, command string, a Allocation, log *os.File) (*int, error) {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	script := command
	switch filepath.Base(shell) {
	case "sh", "bash", "zsh", "dash", "ksh":
		// U175: the login files may set PATH afresh; the user's tool
		// directories come back before the command (the log shows it alone).
		script = hostenv.ToolPathShell + command
	}
	cmd := exec.CommandContext(ctx, shell, "-lc", script)
	cmd.Dir = worktree
	cmd.Env = append(withoutArgoEnv(os.Environ()), envFor(statusFrom(worktree, a), worktree)...)
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	fmt.Fprintf(log, "$ %s -lc %q\n", shell, command)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// Publish the pid so a daemon restart can tell a live run from a stale row.
	_, _ = updateRun(worktree, a, func(cur *Allocation) { cur.PID = cmd.Process.Pid })
	err := cmd.Wait()
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
			return &code, fmt.Errorf("命令退出码 %d", code)
		}
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, err
	}
	return &code, nil
}

// ArchiveError is a failed archive command. It carries the structured facts
// the API/UI shows (command, exit code, log tail) without flattening them into
// one string, and its Error() still contains all of them for the CLI.
type ArchiveError struct {
	Command  string
	ExitCode *int
	LogTail  string
	Cause    error
}

func (e *ArchiveError) Error() string {
	msg := "归档命令失败，工作树未删除"
	if e.Command != "" {
		msg += "：命令 " + e.Command
	}
	if e.ExitCode != nil {
		msg += fmt.Sprintf("（退出码 %d）", *e.ExitCode)
	}
	if e.Cause != nil && e.ExitCode == nil {
		msg += "：" + e.Cause.Error()
	}
	if e.LogTail != "" {
		msg += "\n日志尾部：\n" + e.LogTail
	}
	return msg
}

func (e *ArchiveError) Unwrap() error { return e.Cause }

// Summary is the one line an error response shows; Error() with the command
// and log tail becomes its detail.
func (e *ArchiveError) Summary() string {
	if e.ExitCode != nil {
		return fmt.Sprintf("归档命令失败（退出码 %d），工作树未删除", *e.ExitCode)
	}
	return "归档命令失败，工作树未删除"
}

// Code is the error response's machine code.
func (e *ArchiveError) Code() string { return "archive_failed" }

// Detail is the structured body attached to a 409 response and to a failed
// batch item.
func (e *ArchiveError) Detail() map[string]any {
	out := map[string]any{"kind": "archive", "command": e.Command, "logTail": e.LogTail}
	if e.ExitCode != nil {
		out["exitCode"] = *e.ExitCode
	}
	return out
}

// BeforeRemove runs the archive command in the worktree. A failure returns an
// *ArchiveError and the caller must keep the worktree.
func BeforeRemove(worktreePath string) error {
	return BeforeRemoveContext(context.Background(), worktreePath)
}

// BeforeRemoveContext is BeforeRemove bounded by the caller's context as well
// as the configured timeout (the worktree delete request can be cancelled).
func BeforeRemoveContext(parent context.Context, worktreePath string) error {
	// A checkout that is already gone has nothing to archive; callers (race
	// cleanup, prune, a manual rm -rf) still need to finish the removal record.
	if _, err := os.Stat(worktreePath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	c, err := Resolve(worktreePath)
	if err != nil {
		return err
	}
	cfg, _, err := LoadConfig(c.Repo)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Archive) == "" {
		return nil
	}
	lp, err := logPath(c.Path, "archive")
	if err != nil {
		return err
	}
	log, err := os.OpenFile(lp, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return fmt.Errorf("创建归档日志失败：%v", err)
	}
	defer log.Close()
	status := statusOf(c.Path)
	ctx, cancel := context.WithTimeout(parent, cfg.timeout())
	defer cancel()
	logf := func(format string, args ...any) { fmt.Fprintf(log, format+"\n", args...) }
	logf("=== 工作树归档 %s ===", time.Now().UTC().Format(time.RFC3339))
	logf("工作树：%s", c.Path)
	a := Allocation{Repo: c.Repo, Port: status.Port, State: status.State, Log: lp}
	code, runErr := runShell(ctx, c.Repo, c.Path, cfg.Archive, a, log)
	if runErr != nil {
		msg := runErr.Error()
		if ctx.Err() == context.DeadlineExceeded {
			msg = fmt.Sprintf("归档命令超时（%s）", cfg.timeout())
			code = nil
		}
		logf("归档失败：%s", msg)
		ae := &ArchiveError{Command: cfg.Archive, ExitCode: code, LogTail: tail(lp, 20, 4<<10), Cause: fmt.Errorf("%s", msg)}
		logf("%s", ae.Error())
		return ae
	}
	logf("归档命令完成")
	return nil
}

// Release forgets an Argo worktree: its segment becomes available again and
// its log is removed. It is called only after the directory is gone.
func Release(worktreePath string) error {
	abs, err := filepath.Abs(worktreePath)
	if err != nil {
		return err
	}
	rawKey := filepath.Clean(abs)
	canonKey := paths.Canonical(abs)
	keys := []string{canonKey}
	if rawKey != canonKey {
		keys = append(keys, rawKey)
	}
	runMu.Lock()
	for _, k := range keys {
		if cancel := activeRuns[k]; cancel != nil {
			cancel(nil)
		}
	}
	for k, cancel := range activeRuns {
		if paths.Canonical(k) == canonKey {
			cancel(nil)
		}
	}
	runMu.Unlock()
	var lp string
	var matchedKey string
	err = withLock(func(f *file) error {
		for _, k := range keys {
			if a, ok := f.Allocations[k]; ok {
				lp = a.Log
				matchedKey = k
				delete(f.Allocations, k)
				return nil
			}
		}
		// A symlink/path spelling difference must not leak the segment.
		for k, a := range f.Allocations {
			if ck := filepath.Clean(k); ck == canonKey || ck == rawKey || paths.Canonical(k) == canonKey {
				lp = a.Log
				matchedKey = k
				delete(f.Allocations, k)
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	logKeys := keys
	if matchedKey != "" && matchedKey != canonKey && matchedKey != rawKey {
		logKeys = append(logKeys, matchedKey)
	}
	if lp != "" {
		_ = os.Remove(lp)
	}
	for _, k := range logKeys {
		if il, _ := logPath(k, "init"); il != "" && il != lp {
			_ = os.Remove(il)
		}
		if al, _ := logPath(k, "archive"); al != "" {
			_ = os.Remove(al)
		}
	}
	return nil
}
