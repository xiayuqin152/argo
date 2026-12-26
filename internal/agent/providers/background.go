package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
)

// BackgroundSession is the attachable --bg part of `claude agents --json`.
// Claude Code 2.1.289 also returns kind:"interactive" entries; those are not
// background jobs. id is the job's short attach handle, not sessionId.
type BackgroundSession struct {
	ID        string `json:"id"`
	CWD       string `json:"cwd"`
	Name      string `json:"name,omitempty"`
	State     string `json:"state,omitempty"`
	Status    string `json:"status,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	StartedAt int64  `json:"startedAt,omitempty"`
	// WaitingFor is what a blocked job waits for ("input needed").
	WaitingFor string `json:"waitingFor,omitempty"`
}

var backgroundID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func ValidBackgroundID(id string) bool { return backgroundID.MatchString(id) }

// ListBackground only runs a management command, without profile launch
// arguments (which belong to a new conversation, not agents/attach). A wrapper
// is invoked by its own executable so its provider environment is preserved.
// cwd is an optional --cwd filter; callers check its workspace scope. --all
// keeps stopped and finished jobs: they can still be attached, read or removed.
func ListBackground(ctx context.Context, p model.Profile, cwd string) ([]BackgroundSession, error) {
	args := []string{"agents", "--json", "--all"}
	if cwd != "" {
		args = append(args, "--cwd", cwd)
	}
	data, err := runBackground(ctx, p, cwd, 3*time.Second, args...)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		BackgroundSession
		Kind string `json:"kind"`
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '[' {
		return nil, fmt.Errorf("%s agents --json 未返回 JSON 数组，请检查 CLI 是否支持后台会话", p.Name)
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("%s agents --json 返回无效 JSON：%w", p.Name, err)
	}
	result := []BackgroundSession{}
	for _, row := range rows {
		if row.Kind == "" {
			return nil, fmt.Errorf("%s agents --json 的会话缺少 kind 字段", p.Name)
		}
		if row.Kind != "background" {
			continue
		}
		// Legacy background process records have no job id and cannot be
		// opened by `claude attach`. Only --bg jobs have an attach handle.
		if row.ID == "" {
			continue
		}
		if !ValidBackgroundID(row.ID) || !filepath.IsAbs(row.CWD) {
			return nil, fmt.Errorf("%s agents --json 的后台会话 id 或 cwd 无效", p.Name)
		}
		row.Name = model.OneLine(row.Name)
		row.WaitingFor = model.OneLine(row.WaitingFor)
		result = append(result, row.BackgroundSession)
	}
	return result, nil
}

// BackgroundRefused is a management command the CLI declined (non-zero exit).
// Output is the CLI's own text, which explains why and what to do next.
type BackgroundRefused struct {
	Command string
	Output  string
	// Discard and ForceRemove are the --discard-unpushed and
	// --force-remove-worktree values `claude rm` reported for this job. They
	// are only ever copied from the CLI's output, never assembled by Loom.
	Discard     string
	ForceRemove string
}

func (e *BackgroundRefused) Error() string {
	return fmt.Sprintf("%s 未执行：%s", e.Command, model.Clip(e.Output, 1000))
}

// BackgroundLogs is `claude logs <id>`: the job's recent raw terminal output.
func BackgroundLogs(ctx context.Context, p model.Profile, id string) ([]byte, error) {
	return runBackground(ctx, p, "", 10*time.Second, "logs", id)
}

// StopBackground is `claude stop <id>`; the conversation is kept.
func StopBackground(ctx context.Context, p model.Profile, id string) (string, error) {
	out, err := runBackground(ctx, p, "", 20*time.Second, "stop", id)
	return model.Clean(string(out)), err
}

// ErrBackgroundValue rejects a rm value that is not of the shape the CLI reports.
var ErrBackgroundValue = errors.New("--discard-unpushed / --force-remove-worktree 的值无效")

// RemoveBackground is `claude rm <id>`, which also removes the job's worktree
// when that is safe. discard/forceRemove pass back a value an earlier refusal
// reported; the CLI checks that the worktree is still the same.
func RemoveBackground(ctx context.Context, p model.Profile, id, discard, forceRemove string) (string, error) {
	args := []string{"rm", id}
	if discard != "" {
		if !discardValue.MatchString(discard) {
			return "", ErrBackgroundValue
		}
		args = append(args, "--discard-unpushed", discard)
	}
	if forceRemove != "" {
		if !ValidBackgroundID(forceRemove) {
			return "", ErrBackgroundValue
		}
		args = append(args, "--force-remove-worktree", forceRemove)
	}
	out, err := runBackground(ctx, p, "", 60*time.Second, args...)
	var refused *BackgroundRefused
	if errors.As(err, &refused) {
		refused.Discard, refused.ForceRemove = offeredValue(refused.Output, id, "--discard-unpushed", discardValue), offeredValue(refused.Output, id, "--force-remove-worktree", backgroundID)
	}
	return model.Clean(string(out)), err
}

// A commit and a worktree id, as `claude rm` 2.1.289 reports them:
// --discard-unpushed 96b6fb84…@43b37600dfefe8858486be45e3430eb5.
var discardValue = regexp.MustCompile(`^[0-9a-f]{7,64}@[A-Za-z0-9_-]{1,128}$`)

// offeredValue finds `rm <id> <flag> <value>` in the CLI's advice. The id
// must be this job's, so advice about another job is never applied here.
func offeredValue(output, id, flag string, valid *regexp.Regexp) string {
	fields := strings.Fields(output)
	for i := 0; i+3 < len(fields); i++ {
		if fields[i] == "rm" && fields[i+1] == id && fields[i+2] == flag && valid.MatchString(fields[i+3]) {
			return fields[i+3]
		}
	}
	return ""
}

// Test hooks for verifying that process-group signals are never sent after
// cmd.Wait has reaped the leader PID.
var (
	killBackgroundProcessGroup = func(pid int, sig syscall.Signal) error {
		return syscall.Kill(-pid, sig)
	}
	waitBackgroundCmd = func(cmd *exec.Cmd) error {
		return cmd.Wait()
	}
)

type backgroundGroup struct {
	mu     sync.Mutex
	pid    int
	reaped bool
}

func (g *backgroundGroup) kill() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped || g.pid <= 0 {
		return
	}
	_ = killBackgroundProcessGroup(g.pid, syscall.SIGKILL)
}

func (g *backgroundGroup) killAndRelease(killRemaining bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped {
		return
	}
	if killRemaining && g.pid > 0 {
		_ = killBackgroundProcessGroup(g.pid, syscall.SIGKILL)
	}
	g.reaped = true
}

// runBackground runs one management subcommand and returns its stdout. A
// non-zero exit is a *BackgroundRefused carrying the CLI's text. The child is
// in its own process group, so cancellation or a timeout leaves no wrapper
// children behind.
func runBackground(ctx context.Context, p model.Profile, dir string, timeout time.Duration, args ...string) ([]byte, error) {
	argv, err := backgroundCommand(p, true, args...)
	if err != nil {
		return nil, err
	}
	if !p.Alias {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = ChildEnvironment(os.Environ())
	cmd.Dir = dir
	if cmd.Dir == "" {
		cmd.Dir, err = os.UserHomeDir()
		if err != nil {
			return nil, err
		}
	}
	// A hung wrapper must not leave children behind or keep a socket handler
	// alive after its viewer disconnected.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = 250 * time.Millisecond
	out, stderr := backgroundBuffer{limit: 4 << 20}, backgroundBuffer{limit: 8 << 10}
	if p.Alias {
		err = runBackgroundAlias(ctx, cmd, &out, &stderr, timeout)
	} else {
		cmd.Stdout, cmd.Stderr = &out, &stderr
		err = runBackgroundDirect(ctx, cmd)
	}
	name := p.Name + " " + strings.Join(args[:min(len(args), 2)], " ")
	if err != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("%s：%w", name, ctx.Err())
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		text := strings.TrimSpace(model.Clean(out.data.String() + "\n" + stderr.data.String()))
		return nil, &BackgroundRefused{Command: name, Output: model.Clip(text, 8000)}
	}
	if err != nil {
		return nil, fmt.Errorf("%s 失败：%w", name, err)
	}
	if out.exceeded {
		return nil, fmt.Errorf("%s 输出超过 4 MiB", name)
	}
	return out.data.Bytes(), nil
}

func runBackgroundDirect(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	group := &backgroundGroup{pid: cmd.Process.Pid}
	if !hasWaitChildExitNoReap {
		done := make(chan error, 1)
		go func() { done <- waitBackgroundCmd(cmd) }()
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			if !errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
				group.kill()
			}
			err := <-done
			if err == nil {
				return ctx.Err()
			}
			return err
		}
	}
	exited := make(chan error, 1)
	go func() { exited <- waitChildExitNoReap(group.pid) }()
	var (
		waitNoReapErr error
		canceled      bool
	)
	select {
	case waitNoReapErr = <-exited:
	case <-ctx.Done():
		canceled = true
		group.kill()
		waitNoReapErr = <-exited
	}
	// While the leader pid is still an unreaped zombie pinning PGID pid,
	// terminate any lingering wrapper children and disable further signals
	// before cmd.Wait reaps pid.
	group.killAndRelease(waitNoReapErr == nil)
	err := waitBackgroundCmd(cmd)
	if canceled && err == nil {
		return ctx.Err()
	}
	return err
}

// The shell's stdio goes to /dev/null during startup. Only the command group
// writes to the capture descriptors, starting with a readiness byte on stdout.
func backgroundManagementScript(shell, command string) string {
	ready := "command printf ."
	switch shellBase(shell) {
	case "bash", "zsh", "fish":
		ready = "builtin printf ."
	}
	return shellCommandGroup(shell, ready+" && "+command) + " >&3 2>&4 3>&- 4>&-"
}

func runBackgroundAlias(ctx context.Context, cmd *exec.Cmd, out, stderr *backgroundBuffer, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var readers [2]*os.File
	for i := range readers {
		read, write, err := os.Pipe()
		if err != nil {
			return err
		}
		readers[i] = read
		cmd.ExtraFiles = append(cmd.ExtraFiles, write)
		defer read.Close()
		defer write.Close()
	}
	timer := time.NewTimer(aliasTimeout)
	defer timer.Stop()
	if err := cmd.Start(); err != nil {
		return err
	}
	for _, write := range cmd.ExtraFiles {
		_ = write.Close()
	}
	ready := make(chan struct{})
	out.ready = ready
	copied := make(chan error, len(readers))
	for i, target := range []*backgroundBuffer{out, stderr} {
		go func() {
			_, err := io.Copy(target, readers[i])
			copied <- err
		}()
	}
	group := &backgroundGroup{pid: cmd.Process.Pid}
	var (
		err      error
		timedOut bool
		canceled bool
		phase    = "登录 shell"
	)
	if !hasWaitChildExitNoReap {
		done := make(chan error, 1)
		go func() { done <- waitBackgroundCmd(cmd) }()
	waitFallback:
		for {
			select {
			case err = <-done:
				break waitFallback
			case <-ready:
				ready = nil
				timer.Reset(timeout)
				phase = "后台命令"
			case <-timer.C:
				timedOut = true
				if !errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
					group.kill()
				}
				err = <-done
				break waitFallback
			case <-ctx.Done():
				canceled = true
				if !errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
					group.kill()
				}
				err = <-done
				break waitFallback
			}
		}
	} else {
		exited := make(chan error, 1)
		go func() { exited <- waitChildExitNoReap(group.pid) }()
		var waitNoReapErr error
	wait:
		for {
			select {
			case waitNoReapErr = <-exited:
				break wait
			case <-ready:
				ready = nil
				timer.Reset(timeout)
				phase = "后台命令"
			case <-timer.C:
				timedOut = true
				group.kill()
				waitNoReapErr = <-exited
				break wait
			case <-ctx.Done():
				canceled = true
				group.kill()
				waitNoReapErr = <-exited
				break wait
			}
		}
		// A process started by an rc file can inherit the capture descriptors.
		// Signal the group while the login shell leader pid is still an unreaped
		// zombie pinning PGID pid, before cmd.Wait reaps it.
		group.killAndRelease(waitNoReapErr == nil)
		err = waitBackgroundCmd(cmd)
	}
	if timedOut {
		err = fmt.Errorf("%s 超时：%w", phase, context.DeadlineExceeded)
	} else if canceled {
		err = ctx.Err()
	}
	deadline := time.Now().Add(cmd.WaitDelay)
	for _, read := range readers {
		if err := read.SetReadDeadline(deadline); err != nil {
			_ = read.Close()
		}
	}
	readErr := errors.Join(<-copied, <-copied)
	var exit *exec.ExitError
	if !timedOut && !canceled && out.ready != nil && (err == nil || errors.As(err, &exit)) {
		return errors.New("登录 shell 退出，未执行管理命令")
	}
	if err != nil {
		return err
	}
	return readErr
}

// BackgroundCommand selects the same CLI and declared home for listing and
// attachment. The home is part of the terminal command so a job ID in a
// different declared home cannot reuse an existing attached terminal.
func BackgroundCommand(p model.Profile, args ...string) ([]string, error) {
	return backgroundCommand(p, false, args...)
}

func backgroundCommand(p model.Profile, management bool, args ...string) ([]string, error) {
	if p.Engine != "claude" {
		return nil, fmt.Errorf("只有 Claude 系 CLI 支持后台会话")
	}
	var env []string
	if p.NativeHome != "" {
		home, _, err := taskHome(p)
		if err != nil {
			return nil, err
		}
		env = nativeHomeEnvironment(nil, p.Engine, home)
	}
	var argv []string
	if p.Alias {
		argv = LoginShellCommand(append([]string{p.Command}, args...), env...)
		if management {
			argv[2] = backgroundManagementScript(argv[0], argv[2])
		}
	} else {
		cli, err := Executable(p)
		if err != nil {
			return nil, fmt.Errorf("%s 未安装或不在 PATH 中：%w", p.Name, err)
		}
		argv = append([]string{cli}, args...)
	}
	// An rc file may choose the alias definition based on this directory.
	if len(env) != 0 {
		argv = append(append([]string{"/usr/bin/env"}, env...), argv...)
	}
	return argv, nil
}

type backgroundBuffer struct {
	data     bytes.Buffer
	limit    int
	exceeded bool
	ready    chan struct{}
}

func (b *backgroundBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.ready != nil && n != 0 {
		close(b.ready)
		b.ready = nil
		p = p[1:]
	}
	if len(p) > b.limit-b.data.Len() {
		p = p[:b.limit-b.data.Len()]
		b.exceeded = true
	}
	b.data.Write(p)
	return n, nil
}

// BackgroundHome is one native home and the profile that lists its --bg jobs.
type BackgroundHome struct {
	Path    string
	Profile model.Profile
}

// BackgroundHomes picks one lister per native home, so a host observer runs a
// single `agents --json` per home rather than one per wrapper. A declared
// native_home is its own home. Native claude and a wrapper without one share
// the default home (the wrapper execs claude with its own provider env); that
// home is listed through native claude when it is in list.
func BackgroundHomes(list []model.Profile) []BackgroundHome {
	var out []BackgroundHome
	index := map[string]int{}
	for _, p := range list {
		if p.Engine != "claude" {
			continue
		}
		home, _, err := taskHome(p)
		if err != nil {
			continue
		}
		i, seen := index[home]
		if !seen {
			index[home] = len(out)
			out = append(out, BackgroundHome{Path: home, Profile: p})
			continue
		}
		if !IsNativeCommand(out[i].Profile) && IsNativeCommand(p) {
			out[i].Profile = p
		}
	}
	return out
}

// BackgroundJobsStamp fingerprints <home>/jobs without running the CLI: one
// entry per job directory with its state.json size and mtime. Claude Code
// 2.1.289 creates jobs/<id>/ for every --bg job, rewrites state.json on each
// state change and removes the directory on `claude rm`. "" means no job.
func BackgroundJobsStamp(home string) string {
	entries, err := os.ReadDir(filepath.Join(home, "jobs"))
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		fmt.Fprintf(&b, "%s;", e.Name())
		if st, err := os.Stat(filepath.Join(home, "jobs", e.Name(), "state.json")); err == nil {
			fmt.Fprintf(&b, "%d;%d", st.Size(), st.ModTime().UnixNano())
		}
		b.WriteByte('\n')
	}
	return b.String()
}
