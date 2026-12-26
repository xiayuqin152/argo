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

	"loom/internal/gitx"
	"loom/internal/hostenv"
	"loom/internal/paths"
)

// activeRuns maps a worktree path to the active attempt of its running
// initialisation. It only guards this process; a stale "running" row left by
// a crashed daemon is treated as failed when it is read.
var (
	runMu      sync.Mutex
	activeRuns = map[string]*localRun{}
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

// A local run is registered while holding the allocation file lock, before
// publishing the attempt. A stale caller cannot cancel a later attempt.
type localRun struct {
	attempt Allocation
	cancel  context.CancelCauseFunc
}

type setupMode int

const (
	beginSetup setupMode = iota
	skipSetup
	syncSetup
	retrySetup
)

// Begin assigns a port segment to an Argo-created worktree and starts its
// initialisation in the background, returning its persisted status.
func Begin(repoPath, worktreePath string) (Status, error) {
	return startSetup(repoPath, worktreePath, beginSetup, nil)
}

// Skip reserves a port segment without running the initialisation.
func Skip(repoPath, worktreePath string) (Status, error) {
	return startSetup(repoPath, worktreePath, skipSetup, nil)
}

// RunSync initialises a worktree in the caller's goroutine before a task starts.
func RunSync(repoPath, worktreePath string) (Status, error) {
	return startSetup(repoPath, worktreePath, syncSetup, nil)
}

// Retry starts initialisation again for an existing Argo worktree.
func Retry(worktreePath string) (Status, error) {
	return startSetup("", worktreePath, retrySetup, nil)
}

// Retry retries only the attempt observed by the pending launch.
func (st Status) Retry() (Status, error) {
	return startSetup(st.Repo, st.Worktree, retrySetup, &st)
}

// Reconcile, allocate and claim under one file lock. In particular an empty
// configuration or a skip must not overwrite another process's claim.
func startSetup(repoPath, path string, mode setupMode, expected *Status) (Status, error) {
	c, err := Resolve(path)
	if err != nil {
		return Status{}, err
	}
	if !c.Worktree {
		return Status{}, fmt.Errorf("%w：%s 不是仓库的工作树；初始化只能在工作树里运行", ErrInvalid, path)
	}
	if repoPath != "" && repoPath != c.Repo {
		if rc, err := Resolve(repoPath); err != nil || rc.Repo != c.Repo {
			return Status{}, fmt.Errorf("%w：%s 不属于仓库 %s", ErrConflict, path, repoPath)
		}
	}
	var a Allocation
	var cfg Config
	var run *localRun
	var ctx context.Context
	err = withLock(func(f *file) error {
		prev, exists := f.Allocations[c.Path]
		local := currentRun(c.Path)
		if local != nil && !sameRun(local.attempt, prev) {
			return errStaleRun
		}
		if err := c.checkAllocation(prev); err != nil {
			return err
		}
		if expected != nil && (!exists || c.ID != expected.checkoutID || !prev.Started.Equal(expected.Started)) {
			return errStaleRun
		}
		var changed bool
		a, changed = reconcile(prev, time.Now(), local != nil)
		switch a.State {
		case StatePending, StateRunning:
			if mode == beginSetup {
				return errUnchanged
			}
			return fmt.Errorf("%w：工作树正在初始化：%s", ErrConflict, c.Path)
		case StateSucceeded, StateFailed:
			if mode == beginSetup || mode == skipSetup {
				if !changed && a.CheckoutID != "" {
					return errUnchanged
				}
				a.CheckoutID = c.ID
				f.Allocations[c.Path] = a
				return nil
			}
		}
		port := prev.Port
		if !exists {
			if err := reclaimOrphanAllocationsLocked(f, c.Path, time.Now()); err != nil {
				return err
			}
			var err error
			port, err = allocateLocked(f)
			if err != nil {
				return err
			}
			// Port probing can take time.
			if err := c.checkAllocation(prev); err != nil {
				return err
			}
		}
		cfg = f.Repos[c.Repo]
		now := time.Now().UTC()
		a = Allocation{Repo: c.Repo, CheckoutID: c.ID, Port: port, Started: now}
		if mode == skipSetup || len(cfg.Copy) == 0 && strings.TrimSpace(cfg.Init) == "" {
			a.State, a.Finished = StateSucceeded, &now
			if mode == skipSetup {
				a.Command = "（已跳过初始化）"
			}
		} else {
			a.State = StatePending
			a.OwnerPID, a.OwnerStart = ownerIdentity()
			run = &localRun{attempt: a}
			ctx, run.cancel = context.WithCancelCause(context.Background())
			runMu.Lock()
			activeRuns[c.Path] = run
			runMu.Unlock()
		}
		f.Allocations[c.Path] = a
		return nil
	})
	if err != nil {
		if run != nil {
			run.release(c.Path)
		}
		return Status{}, err
	}
	if run == nil {
		return statusFrom(c.Path, a), nil
	}
	execute := func() (Status, error) {
		defer run.release(c.Path)
		ctxRun, cancel := context.WithTimeout(ctx, cfg.timeout())
		defer cancel()
		return executeInContext(ctxRun, c.Path, c.Repo, cfg, a)
	}
	if mode == syncSetup {
		return execute()
	}
	go execute()
	return statusFrom(c.Path, a), nil
}

func (r *localRun) release(path string) {
	runMu.Lock()
	if activeRuns[path] == r {
		delete(activeRuns, path)
	}
	runMu.Unlock()
	r.cancel(nil)
}

// reclaimOrphanAllocationsLocked drops allocation rows whose worktree
// directory is definitively gone (os.ErrNotExist) and whose setup is not
// running in this process or another live owner, freeing their port segment
// and derived logs before a new segment is allocated. Other Lstat errors keep
// the row. f is locked by the caller.
func reclaimOrphanAllocationsLocked(f *file, keep string, now time.Time) error {
	keepCanon := paths.Canonical(keep)
	for key, a := range f.Allocations {
		if key == "" || key == keep {
			continue
		}
		if _, err := os.Lstat(key); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if keepCanon != "" && paths.Canonical(key) == keepCanon {
			continue
		}
		if currentRun(key) != nil {
			continue
		}
		if next, changed := reconcile(a, now, activeRun(key, a)); changed {
			a = next
		}
		if a.State == StatePending || a.State == StateRunning {
			continue
		}
		for _, kind := range []string{"init", "archive"} {
			lp, err := logPath(key, kind)
			if err != nil {
				return err
			}
			if err := os.Remove(lp); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		delete(f.Allocations, key)
	}
	return nil
}

var errStaleRun = fmt.Errorf("%w：初始化记录已被新的执行取代", ErrConflict)

// Wait blocks until path's checkout initialisation reaches succeeded or failed,
// or ctx ends. A worktree without an allocation reports StateNone immediately.
func Wait(ctx context.Context, path string) (Status, error) {
	c, err := Resolve(path)
	if err != nil {
		return Status{}, err
	}
	return c.wait(ctx, nil)
}

func (c Checkout) wait(ctx context.Context, expected *Status) (Status, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		s := c.status()
		if expected != nil && !s.Started.Equal(expected.Started) {
			return s, errStaleRun
		}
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

// Cancel stops the initialisation this process runs for the worktree that
// contains path and waits until its failure (cause ErrCancelled) is recorded.
func Cancel(ctx context.Context, path string) (Status, error) {
	c, err := Resolve(path)
	if err != nil {
		return Status{}, err
	}
	if !c.Worktree {
		return Status{Worktree: c.Path, State: StateNone}, nil
	}
	return c.Status().Cancel(ctx)
}

// Cancel stops only the attempt observed by st.
func (st Status) Cancel(ctx context.Context) (Status, error) {
	c, err := Resolve(st.Worktree)
	if err != nil {
		return Status{}, err
	}
	cur := c.Status()
	if c.ID != st.checkoutID || !cur.Started.Equal(st.Started) {
		return cur, errStaleRun
	}
	if cur.State != StateRunning && cur.State != StatePending {
		return cur, nil
	}
	run := currentRun(c.Path)
	if run == nil || run.attempt.CheckoutID != c.ID || !run.attempt.Started.Equal(st.Started) {
		return cur, fmt.Errorf("%w：初始化由另一个 Argo 进程执行，无法从这里停止", ErrConflict)
	}
	run.cancel(ErrCancelled)
	return c.wait(ctx, &st)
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
		if !sameRun(cur, run) || gitx.CheckWorktreeID(worktree, run.CheckoutID) != nil {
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
	if err := gitx.CheckWorktreeID(worktree, a.CheckoutID); err != nil {
		return unknownStatus(worktree, err), fmt.Errorf("%w：%v", ErrConflict, err)
	}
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
		return statusOf(worktree), errors.Join(cause, err)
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
	if a.CheckoutID != "" {
		if err := gitx.CheckWorktreeID(worktree, a.CheckoutID); err != nil {
			return nil, fmt.Errorf("%w：%v", ErrConflict, err)
		}
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// The command PID is diagnostic. An archive is not a setup attempt.
	var updateErr error
	if a.State == StateRunning {
		_, updateErr = updateRun(worktree, a, func(cur *Allocation) { cur.PID = cmd.Process.Pid })
	}
	err := cmd.Wait()
	if updateErr != nil {
		return nil, errors.Join(err, updateErr)
	}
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
	if !c.Worktree || !paths.SameDir(worktreePath, c.Path) {
		return fmt.Errorf("%w：无法确认待归档的工作树：%s", ErrConflict, worktreePath)
	}
	status := c.status()
	if status.State == StateUnknown || status.State == StateRunning || status.State == StatePending {
		return fmt.Errorf("%w：初始化仍在进行或状态未知：%s", ErrConflict, c.Path)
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
	ctx, cancel := context.WithTimeout(parent, cfg.timeout())
	defer cancel()
	logf := func(format string, args ...any) { fmt.Fprintf(log, format+"\n", args...) }
	logf("=== 工作树归档 %s ===", time.Now().UTC().Format(time.RFC3339))
	logf("工作树：%s", c.Path)
	a := Allocation{Repo: c.Repo, CheckoutID: c.ID, Port: status.Port, State: status.State, Log: lp}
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
// its derived logs are removed. It refuses if setup is still running or if a
// different checkout now occupies the path.
func Release(worktreePath string) error {
	abs, err := filepath.Abs(worktreePath)
	if err != nil {
		return err
	}
	canon := paths.Canonical(abs)
	return withLock(func(f *file) error {
		key := canon
		if _, ok := f.Allocations[key]; !ok {
			for k := range f.Allocations {
				if k == abs || paths.Canonical(k) == canon {
					key = k
					break
				}
			}
		}
		if currentRun(key) != nil {
			return fmt.Errorf("%w：工作树仍在使用：%s", ErrConflict, key)
		}
		a, hasRow := f.Allocations[key]
		_, absErr := os.Lstat(abs)
		_, keyErr := os.Lstat(key)
		exists := !errors.Is(absErr, os.ErrNotExist) || !errors.Is(keyErr, os.ErrNotExist)
		if exists && !hasRow {
			return errUnchanged
		}
		if hasRow {
			if exists {
				c := checkoutAt(key)
				if err := c.checkAllocation(a); err != nil {
					return err
				}
			}
			// A running setup still owns the segment even when its directory
			// was deleted mid-run (the command may be writing to its log or
			// other paths). Reconcile first so a dead owner's stale row can
			// still be released.
			if next, _ := reconcile(a, time.Now(), activeRun(key, a)); next.State == StatePending || next.State == StateRunning {
				return fmt.Errorf("%w：工作树正在初始化：%s", ErrConflict, key)
			}
		}
		// Never unlink a path read from a row: only the derived log paths.
		for _, kind := range []string{"init", "archive"} {
			lp, err := logPath(key, kind)
			if err != nil {
				return err
			}
			if err := os.Remove(lp); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if !hasRow {
			return errUnchanged
		}
		delete(f.Allocations, key)
		return nil
	})
}
