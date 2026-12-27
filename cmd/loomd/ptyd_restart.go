package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/binname"
	"loom/internal/paths"
	"loom/internal/preflight"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/statefile"
)

const ptydRestartHelp = `Usage:
  argo ptyd
      run the terminal daemon (unchanged; normally started by serve)
  argo ptyd restart [--binary PATH] [--confirm-restart CODE]
      default: read-only preview; PATH defaults to this CLI's real binary
      CODE: confirm this entire daemon incarnation and selected binary for
      10 minutes, including every terminal created during confirmation

将结束这个终端服务的全部终端，包括确认期间新建的终端。
从该服务之外的终端执行；旧 PTY 会中断，不会自动恢复 native 会话。
`

const ptydRestartTTL = 10 * time.Minute

var runPTYDCommand = ptydCommand

func ptydCLICommand(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		restoreScope := func() {}
		if isVerifiedServeParent() {
			restoreScope = providers.IgnoreInheritedTermScopeTemporary()
		}
		err := requireOperatorCLI("argo ptyd", false, "启动本地 ptyd 终端守护进程属于高权限运维操作，仅允许服务自身或用户交互终端执行")
		restoreScope()
		if err != nil {
			return err
		}
		return runPTYDCommand()
	}
	if len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h") {
		fmt.Fprint(stdout, ptydRestartHelp)
		return flag.ErrHelp
	}
	if args[0] != "restart" {
		return usageError(errors.New("usage: argo ptyd [restart [--binary PATH] [--confirm-restart CODE]]"))
	}
	f := flag.NewFlagSet("argo ptyd restart", flag.ContinueOnError)
	f.SetOutput(stdout)
	f.Usage = func() { fmt.Fprint(stdout, ptydRestartHelp) }
	binary := f.String("binary", "", "selected argo binary (default: this CLI's real binary)")
	confirm := f.String("confirm-restart", "", "confirm the entire daemon, including terminals created during confirmation")
	if err := parseCommand(f, args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("unexpected arguments to argo ptyd restart"))
	}
	if err := requireOperatorCLI("argo ptyd restart", false, "重启 ptyd 终端守护进程属于破坏性运维操作，仅允许用户交互终端直接执行"); err != nil {
		return err
	}
	selected := *binary
	if selected == "" {
		var err error
		selected, err = paths.Executable()
		if err != nil {
			return err
		}
	}
	ops, err := newPTYDRestartOps()
	if err != nil {
		return err
	}
	return restartPTYD(selected, *confirm, stdout, ops)
}

type ptydRestartIdentity struct {
	PID   int
	Start string
	Image string
}

func (d ptydRestartIdentity) key() string {
	return fmt.Sprintf("%d\n%s\n%s", d.PID, d.Start, d.Image)
}

type ptydRestartSnapshot struct {
	Daemon    ptydRestartIdentity
	Terminals []ptyd.Info
	Lossless  bool
	Unclaimed int
}

type ptydRestartBinary struct {
	Path   string
	Digest string
	Target preflight.Target
	info   os.FileInfo
}

func (b ptydRestartBinary) key() string {
	return fmt.Sprintf("%s\n%s\n%s\n%s\n%d\n%d", b.Path, b.Digest, b.Target.Version, b.Target.Commit, b.Target.Build, b.Target.PTYD)
}

// These narrow effects let lifecycle tests use process stand-ins. There is
// deliberately no serve, task-scope, user-state or terminal mutation operation.
type ptydRestartOps struct {
	inspect       func() (ptydRestartSnapshot, error)
	binary        func(string) (ptydRestartBinary, error)
	runningBinary func(ptydRestartIdentity) (ptydRestartBinary, error)
	readable      func(preflight.Target) error
	inside        func(ptydRestartSnapshot) bool
	stop          func(ptydRestartIdentity) error
	spawn         func(string) error
	now           func() time.Time
	pause         func()
}

func newPTYDRestartOps() (ptydRestartOps, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return ptydRestartOps{}, err
	}
	// Resolve is pure: preview must not create/chmod state dirs or aliases.
	socket, err := paths.ResolveSocketPath(filepath.Join(dir, ptyd.SocketName))
	if err != nil {
		return ptydRestartOps{}, err
	}
	c := &ptyd.Client{Socket: socket} // never auto-spawn during observation
	return ptydRestartOps{
		inspect: func() (ptydRestartSnapshot, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			list, hello, unclaimed, err := c.ListNoSpawnWithHelloContext(ctx)
			if err != nil {
				return ptydRestartSnapshot{}, err
			}
			d, err := readPTYDRestartIdentity(hello.PID)
			return ptydRestartSnapshot{
				Daemon:    d,
				Terminals: list,
				Lossless:  ptyd.HelloSupportsLosslessDetach(hello),
				Unclaimed: unclaimed,
			}, err
		},
		binary:        probePTYDRestartBinary,
		runningBinary: probeRunningPTYDRestartBinary,
		readable: func(t preflight.Target) error {
			e, err := preflight.DefaultEnv()
			if err != nil {
				return err
			}
			problems, err := statefile.CheckReadable(e.Dirs, t.State)
			if err != nil {
				return err
			}
			return (preflight.Report{State: problems}).Err(t, "")
		},
		inside: func(s ptydRestartSnapshot) bool {
			return ptydRestartCallerInside(s, os.Getenv("LOOM_TERMINAL_ID"), os.Getpid(), inTree)
		},
		stop: func(d ptydRestartIdentity) error {
			current, err := readPTYDRestartIdentity(d.PID)
			if err != nil {
				return err
			}
			if current != d {
				return errors.New("ptyd 实例已改变，没有发送停止信号；请重新预览")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			list, hello, unclaimed, err := c.ListNoSpawnWithHelloContext(ctx)
			if err != nil {
				return fmt.Errorf("重启前核验运行中 ptyd 失败（现有终端未受影响）：%w", err)
			}
			if hello.PID != d.PID {
				return errors.New("ptyd 实例已改变，没有发送停止信号；请重新预览")
			}
			if ptyd.HelloSupportsLosslessDetach(hello) {
				if ok, reason := ptyd.CheckTransientLaunchGuards(hello, list, unclaimed); !ok {
					return fmt.Errorf("暂不能无损热重启（%s），现有终端未受影响", reason)
				}
				if err := c.VerifyHerdrCoreParity(ctx, d.PID, d.Start, list); err != nil {
					return err
				}
				// STRICT SAFETY INVARIANT: when lossless detach is supported, NEVER
				// fall back to stopPTYDStarted (SIGTERM) on any error or slow exit.
				if err := c.DetachShutdownPID(ctx, d.PID); err != nil {
					return fmt.Errorf("发送无损交接指令失败（现有终端未受影响）：%w", err)
				}
				deadline := time.Now().Add(30 * time.Second)
				waitCtx, waitCancel := context.WithDeadline(context.Background(), deadline)
				defer waitCancel()
				for time.Now().Before(deadline) {
					exited := procid.Start(d.PID) != d.Start || procid.Zombie(d.PID)
					lockFree := ptyd.DaemonLockFree(socket)
					_, statErr := os.Lstat(socket)
					sockGone := errors.Is(statErr, os.ErrNotExist)
					if exited && lockFree && sockGone {
						return nil
					}
					if exited && !sockGone {
						if reply, perr := c.ProbeHelloWithin(waitCtx, 200*time.Millisecond, 500*time.Millisecond); perr == nil && reply.PID > 0 && reply.PID != d.PID {
							return nil
						}
					}
					time.Sleep(20 * time.Millisecond)
				}
				return fmt.Errorf("旧 ptyd（pid %d）30 秒内未完成无损交接退出（未发送强制停止信号）", d.PID)
			}
			return stopPTYDStarted(d.PID, d.Start)
		},
		spawn: func(exe string) error {
			logPath, err := paths.State("ptyd.log")
			if err != nil {
				return err
			}
			return ptyd.SpawnDaemon(exe, logPath)
		},
		now:   time.Now,
		pause: func() { time.Sleep(100 * time.Millisecond) },
	}, nil
}

func readPTYDRestartIdentity(pid int) (ptydRestartIdentity, error) {
	st, ok := procid.Stat(pid)
	if !ok || !isLoomdSubcommand(pid, "ptyd") {
		return ptydRestartIdentity{}, fmt.Errorf("ptyd（pid %d）身份无法验证", pid)
	}
	return checkedPTYDRestartIdentity(pid, st, procid.ImagePath(pid), procid.Args(pid), procid.Start(pid))
}

func checkedPTYDRestartIdentity(pid int, st procid.Info, image string, args []string, lastStart string) (ptydRestartIdentity, error) {
	if pid <= 0 || st.PID != pid || st.UID != uint32(os.Getuid()) || st.Zombie || st.Start == "" || st.Start != lastStart ||
		!filepath.IsAbs(image) || !binname.IsPath(image) || len(args) != 2 || args[1] != "ptyd" {
		return ptydRestartIdentity{}, fmt.Errorf("ptyd（pid %d）身份或启动代次无法验证", pid)
	}
	return ptydRestartIdentity{PID: pid, Start: st.Start, Image: image}, nil
}

func ptydRestartCallerInside(s ptydRestartSnapshot, terminalID string, caller int, tree func(int, int) bool) bool {
	if tree(s.Daemon.PID, caller) {
		return true
	}
	for _, t := range s.Terminals {
		if terminalID != "" && t.ID == terminalID || t.Alive && t.PID > 0 && tree(t.PID, caller) {
			return true // also covers terminal shells reparented by systemd scopes
		}
	}
	return false
}

func probePTYDRestartBinary(path string) (ptydRestartBinary, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return ptydRestartBinary{}, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return ptydRestartBinary{}, err
	}
	before, err := os.Stat(path)
	if err != nil {
		return ptydRestartBinary{}, err
	}
	if !before.Mode().IsRegular() || before.Mode().Perm()&0111 == 0 || !binname.IsPath(path) {
		return ptydRestartBinary{}, errors.New("--binary 必须选择 Argo 可执行文件")
	}
	target, err := preflight.Probe(path)
	if err != nil {
		return ptydRestartBinary{}, fmt.Errorf("读取所选 binary 版本失败：%w", err)
	}
	if target.PTYD != ptyd.Version {
		return ptydRestartBinary{}, fmt.Errorf("此入口只支持更换 ptyd 协议 v%d 的 binary，目标为 v%d", ptyd.Version, target.PTYD)
	}
	f, err := os.Open(path)
	if err != nil {
		return ptydRestartBinary{}, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ptydRestartBinary{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return ptydRestartBinary{}, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return ptydRestartBinary{}, errors.New("所选 binary 在读取时改变，请重新预览")
	}
	return ptydRestartBinary{Path: path, Digest: fmt.Sprintf("%x", h.Sum(nil)), Target: target, info: after}, nil
}

func probeRunningPTYDRestartBinary(d ptydRestartIdentity) (ptydRestartBinary, error) {
	b, err := probePTYDRestartBinary(d.Image)
	if err != nil {
		return b, err
	}
	if runtime.GOOS == "linux" {
		// Executable/ImagePath remove " (deleted)" for identity checks. A
		// replacement at that spelling must never be mistaken for the image.
		image, err := os.Stat(fmt.Sprintf("/proc/%d/exe", d.PID))
		if err != nil {
			return b, err
		}
		if !os.SameFile(image, b.info) {
			return b, errors.New("运行中的 binary 已被替换，版本未知")
		}
	}
	current, err := readPTYDRestartIdentity(d.PID)
	if err != nil || current != d {
		return b, errors.New("版本读回期间 ptyd 实例改变或无法验证")
	}
	return b, nil
}

func ptydRestartCode(d ptydRestartIdentity, b ptydRestartBinary, until int64) string {
	return strconv.FormatInt(until, 10) + "." + preflight.DaemonRestartConfirmation(d.key(), b.key(), until)
}

func checkPTYDRestartCode(code string, d ptydRestartIdentity, b ptydRestartBinary, now time.Time) error {
	stamp, _, ok := strings.Cut(code, ".")
	until, err := strconv.ParseInt(stamp, 10, 64)
	if !ok || err != nil || until <= now.Unix() || until > now.Add(ptydRestartTTL).Unix() || code != ptydRestartCode(d, b, until) {
		return errors.New("重启确认已失效、实例或 binary 已改变；请重新预览，不能使用旧确认码")
	}
	return nil
}

func printPTYDRestartTerminals(w io.Writer, list []ptyd.Info) {
	alive := 0
	for _, t := range list {
		if t.Alive {
			alive++
		}
	}
	fmt.Fprintf(w, "当前终端 %d 个，其中 %d 个运行中（告知清单，不锁定后续创建）：\n", len(list), alive)
	for _, t := range list {
		label := preflight.Terminal{ID: t.ID, Title: t.Title, CWD: t.CWD, PTYD: ptyd.Version}
		fmt.Fprintf(w, "  id=%q alive=%t %q\n", t.ID, t.Alive, label.Label())
	}
}

func restartPTYD(selected, confirm string, stdout io.Writer, ops ptydRestartOps) error {
	b, err := ops.binary(selected)
	if err != nil {
		return err
	}
	if err := ops.readable(b.Target); err != nil {
		return err
	}
	s, err := ops.inspect()
	if err != nil {
		return fmt.Errorf("无法读取已核验的运行中 ptyd；没有重启：%w", err)
	}
	fmt.Fprintf(stdout, "ptyd pid=%d start=%q binary=%q（旧 daemon 未报告版本）\n", s.Daemon.PID, s.Daemon.Start, s.Daemon.Image)
	fmt.Fprintf(stdout, "目标 binary=%q version=%q build=%d commit=%q sha256=%s\n", b.Path, b.Target.Version, b.Target.Build, b.Target.Commit, b.Digest)
	printPTYDRestartTerminals(stdout, s.Terminals)
	if s.Lossless {
		fmt.Fprintln(stdout, "支持无损热交接（detach-shutdown）：升级期间现有终端与 Agent 会话保持运行、不会挂断。")
	} else {
		fmt.Fprintln(stdout, "将结束这个终端服务的全部终端，包括确认期间新建的终端。旧 PTY 会中断，不会自动恢复 native 会话。")
	}
	if confirm == "" {
		code := ptydRestartCode(s.Daemon, b, ops.now().Add(ptydRestartTTL).Unix())
		fmt.Fprintf(stdout, "只读预览；确认整个实例重启时，10分钟内重新执行同一命令并加 --confirm-restart %s\n", code)
		return nil
	}
	if err := checkPTYDRestartCode(confirm, s.Daemon, b, ops.now()); err != nil {
		return err
	}
	if !s.Lossless && ops.inside(s) {
		return errors.New("调用者属于将被结束的终端服务；请从该服务之外的 SSH/系统终端执行，没有停止任何进程")
	}
	// Re-read the chosen file and daemon immediately before the boundary.
	// The list may change: confirmation covers this whole instance.
	b, err = ops.binary(selected)
	if err != nil {
		return err
	}
	latest, err := ops.inspect()
	if err != nil {
		return err
	}
	if latest.Daemon != s.Daemon {
		return errors.New("ptyd 实例在确认后改变，没有停止它；请重新预览")
	}
	if !latest.Lossless && ops.inside(latest) {
		return errors.New("调用者属于将被结束的终端服务；请从该服务之外的 SSH/系统终端执行，没有停止任何进程")
	}
	if err := ops.readable(b.Target); err != nil {
		return err
	}
	if err := checkPTYDRestartCode(confirm, latest.Daemon, b, ops.now()); err != nil {
		return err
	}
	printPTYDRestartTerminals(stdout, latest.Terminals)
	if err := ops.stop(latest.Daemon); err != nil {
		return fmt.Errorf("停止旧 ptyd 失败，未启动目标 binary：%w", err)
	}
	fmt.Fprintln(stdout, "旧 ptyd 已退出。")
	// Stopping can take 30 seconds. Re-probe the selected path after that
	// wait so a parallel rebuild cannot send unconfirmed bytes to spawn.
	launch, err := ops.binary(selected)
	if err != nil {
		return fmt.Errorf("旧终端服务已停止，目标程序无法核验，未启动：%w", err)
	}
	if launch.key() != b.key() {
		return errors.New("旧终端服务已停止，目标程序已变化，未启动")
	}
	if err := ops.spawn(launch.Path); err != nil {
		return fmt.Errorf("旧 ptyd 已停止，启动目标 binary 失败：%w", err)
	}
	verifyWait := 10 * time.Second
	if latest.Lossless {
		verifyWait = 20 * time.Second
	}
	deadline := ops.now().Add(verifyWait)
	for {
		winner, err := ops.inspect()
		if err == nil {
			if winner.Daemon == s.Daemon {
				return errors.New("停止后仍读到旧 ptyd 实例，目标版本未验证")
			}
			actual, err := ops.runningBinary(winner.Daemon)
			if err != nil {
				return fmt.Errorf("ptyd pid=%d binary=%q 已响应，实际版本无法验证：%w", winner.Daemon.PID, winner.Daemon.Image, err)
			}
			if actual.key() != b.key() {
				return fmt.Errorf("实际胜出 ptyd pid=%d binary=%q version=%q build=%d 与目标 %q 不一致；未停止胜出实例，目标未启用", winner.Daemon.PID, actual.Path, actual.Target.Version, actual.Target.Build, b.Path)
			}
			fmt.Fprintf(stdout, "ptyd 重启完成：pid=%d start=%q binary=%q version=%q build=%d commit=%q protocol=%d\n", winner.Daemon.PID, winner.Daemon.Start, actual.Path, actual.Target.Version, actual.Target.Build, actual.Target.Commit, actual.Target.PTYD)
			return nil
		}
		if !ops.now().Before(deadline) {
			return fmt.Errorf("旧 ptyd 已停止，启动后%d秒内未能读回已核验实例，目标未验证：%w", int(verifyWait/time.Second), err)
		}
		ops.pause()
	}
}
