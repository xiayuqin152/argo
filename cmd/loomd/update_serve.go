package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"loom/internal/binname"
	"loom/internal/control"
	"loom/internal/install"
	"loom/internal/procid"
	"loom/internal/statefile"
	"loom/internal/supervise"
)

// Bind the request to the serve that owns this state directory and the
// supervisor that will receive its ExitUpgrade. Never discover a daemon by
// port, follow a redirected control socket blindly or signal a process.
type updateInstance struct {
	Dirs            statefile.Dirs
	Layout          install.Layout
	PID             int
	Start           string
	Exe             string
	Supervisor      int
	SupervisorStart string

	stoppedLink string // explicit CLI selection to recheck locally under the store lock
}

func (i updateInstance) superviseDir() string {
	return filepath.Join(i.Dirs.State, "supervise")
}

// Serve pins XDG_STATE_HOME at startup. The CLI may still name that
// directory through the original alias. Compare every other field exactly.
func (i updateInstance) matches(request updateInstance) bool {
	state := request.Dirs.State
	request.Dirs.State = i.Dirs.State
	return request == i && (state == i.Dirs.State || sameFile(state, i.Dirs.State))
}

func inspectUpdateInstance() (updateInstance, error) {
	return readUpdateInstance(false, "")
}

// A read-only check can compare a foreground serve. A switch also needs
// its live supervisor and a path the supervisor can roll back to.
func readUpdateInstance(check bool, link string) (updateInstance, error) {
	var i updateInstance
	var err error
	i.Dirs, err = statefile.DefaultDirs()
	if err != nil {
		return i, err
	}
	rec, err := lockedServe()
	if err != nil {
		return i, err
	}
	sdir := i.superviseDir()
	i.Supervisor, err = supervise.RunningPID(sdir)
	if err != nil {
		return i, err
	}
	if rec.pid == 0 {
		if i.Supervisor != 0 {
			return i, errors.New("Argo 看护进程正在启动或重启服务，请在服务就绪后重试")
		}
		i.stoppedLink = link
		i.Layout, err = stoppedUpdateLayout(link)
		return i, err
	}
	i.PID, i.Start = rec.pid, rec.start
	if i.Supervisor != 0 {
		info, ok := procid.StatMeta(i.PID)
		if !ok || info.Start != i.Start || i.Supervisor <= 1 || info.PPID != i.Supervisor {
			return i, errors.New("无法核验 argo serve 与看护进程的身份")
		}
		i.SupervisorStart, err = verifySupervisorPID(i.Supervisor, sdir)
		if err != nil {
			// A 1.0.9 supervisor lacks the separate identity files. It must
			// still be this serve's live parent and hold the supervisor lock.
			i.SupervisorStart = procid.Start(i.Supervisor)
			if !errors.Is(err, errSupervisorUnrecorded) || !legacySupervised(rec.link) || i.SupervisorStart == "" ||
				!isLoomdSubcommand(i.Supervisor, "_supervise") || !ownsPIDLock(i.Supervisor, i.SupervisorStart, "_supervise") {
				return i, err
			}
		}
	}
	rec.link, err = rec.resolvePath("--link", rec.link)
	if err != nil {
		return i, err
	}
	i.Layout, err = serveLayout(rec.link)
	if err != nil {
		return i, err
	}
	// Keep the service's spelling of the rollback link even when the
	// caller names its directory through an alias.
	if link != "" && !install.SameLink(link, i.Layout.Link) {
		return i, fmt.Errorf("--link %s 与运行中 Argo 的回滚链接 %s 不符，请核对 argo status 和启动参数", link, i.Layout.Link)
	}
	if !check && i.Supervisor == 0 {
		return i, errors.New("argo serve 未受看护，拒绝切换版本；请在服务停止后重试")
	}
	i.Exe = procid.ImagePath(i.PID)
	if !check && !sameFile(i.Exe, serveImage(i.PID)) {
		return i, errors.New("运行中的 Argo 可执行文件已被替换，无法安全回滚")
	}
	return i, nil
}

// Without an explicit target, recognize a managed invocation link and
// the argo -> loomd alias left by an old supervisor, leaving wrappers alone.
func stoppedUpdateLayout(requested string) (install.Layout, error) {
	l, err := serveLayout(requested)
	if err != nil {
		return l, err
	}
	if requested != "" {
		if filepath.Base(requested) == "argo-cli" {
			return l, fmt.Errorf("--link %s 是 CLI 别名，请指定原安装链接", requested)
		}
		// Under an old supervisor both public names follow loomd. Once
		// stopped, a leftover loomd must not take over a newer install.
		if l.FollowsLegacy() {
			public := canonicalLink(requested)
			if _, err := os.Lstat(public); !os.IsNotExist(err) && !install.DirectAlias(public, requested) {
				return l, fmt.Errorf("--link %s 与独立安装 %s 冲突，请核对安装链接", requested, public)
			}
		}
		return l, validateUpdateFile("--link", requested)
	}
	exe := procid.ImagePath(os.Getpid())
	if !l.Manages(exe) {
		return l, nil
	}
	invoked, err := install.LookupInvocation(os.Args[0])
	if err != nil && !errors.Is(err, exec.ErrDot) {
		return l, nil
	}
	link, err := install.AbsPath(invoked)
	if err != nil {
		return l, err
	}
	target, err := os.Readlink(link)
	if err != nil {
		return l, nil
	}
	if !filepath.IsAbs(target) {
		target = filepath.Dir(link) + "/" + target
	}
	target, err = install.AbsPath(target)
	if err != nil {
		return l, err
	}
	info, err := os.Lstat(target)
	if err == nil && (info.Mode().IsRegular() || install.SameLink(canonicalLink(target), link)) && sameFile(target, "/proc/self/exe") {
		l.Link = canonicalLink(link)
	}
	return l, nil
}

func sameFile(a, b string) bool {
	x, xerr := os.Stat(a)
	y, yerr := os.Stat(b)
	return xerr == nil && yerr == nil && os.SameFile(x, y)
}

const updateMethod = "supervise.update"

// Registered only on the same-uid control socket. ControlGate applies the
// same caller and task restrictions as for other privileged local methods.
func updateHandler(parent supervisorInfo, updating *atomic.Bool, upgraded chan<- struct{}) control.Handler {
	return func(ctx context.Context, req control.Request) (any, error) {
		var r updateRequest
		if err := json.Unmarshal(req.Params, &r); err != nil {
			return nil, err
		}
		i, err := inspectUpdateInstance()
		if err != nil {
			return nil, err
		}
		if !i.matches(r.Instance) || i.PID != os.Getpid() || i.Supervisor != parent.pid || parent.pid != os.Getppid() {
			return nil, errors.New("更新请求与当前受看护的 Argo 实例不符")
		}
		if !updating.CompareAndSwap(false, true) {
			return nil, errors.New("另一个升级正在进行")
		}
		r.Instance = i // write the handover under serve's pinned root
		r.stageUpdates = parent.stageUpdates
		_, err = r.install(ctx, func(exe string) error {
			// Emit waits for CallStream to acknowledge the selected path.
			// A disconnected caller cannot leave a switched link behind.
			return control.Emit(ctx, "stdout", []byte(exe))
		})
		if err != nil {
			updating.Store(false)
			return nil, err
		}
		upgraded <- struct{}{}
		return true, nil
	}
}

func (r updateRequest) restart(ctx context.Context) (string, error) {
	name, err := install.DirName(r.Target.Version, r.SHA256)
	if err != nil {
		return "", err
	}
	exe := filepath.Join(r.Instance.Layout.Base, name, binname.Name)
	started := time.Now()
	ack := false
	err = control.CallStream(ctx, updateMethod, r, nil, func(chunk control.Chunk) error {
		if ack || chunk.Stream != "stdout" || string(chunk.Data) != exe {
			return errors.New("Argo 升级确认路径不匹配")
		}
		ack = true
		return nil
	})
	// Closing serve can race the final response after an acknowledged
	// handover. Only the supervisor's result can establish success.
	if err != nil && !(ack && control.ExitCode(err) == control.CodeDisconnected) {
		if control.ExitCode(err) == control.CodeUsage && strings.Contains(err.Error(), "未知方法") {
			link := shellQuoteSingle(r.Instance.Layout.Link)
			return "", fmt.Errorf("旧版服务不支持原地更新。请沿用原用户、HOME 和 XDG 环境，核对 argo status 并记下原启动参数（--port、--token-file、--local）。执行 argo stop，用已校验的新程序执行 install --link %s，再按原参数执行 serve --daemon --link %s 并检查 argo status：%w", link, link, err)
		}
		return "", fmt.Errorf("Argo 服务更新失败：%w", err)
	}
	if !ack {
		return "", errors.New("Argo 服务未确认升级交接")
	}
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := r.waitUpgrade(wait, started, exe); err != nil {
		return "", err
	}
	return exe, nil
}

func (r updateRequest) waitUpgrade(ctx context.Context, started time.Time, exe string) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		events, err := supervise.ReadEvents(r.Instance.superviseDir(), supervise.MaxEvents)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		var handed bool
		var healthy int
		for _, e := range events {
			if e.Time.Before(started) {
				continue
			}
			if e.Kind == supervise.KindCrash && e.PID == r.Instance.PID {
				return fmt.Errorf("原 Argo 服务在完成升级交接前退出：%s", e.Message)
			}
			if e.Exe != exe {
				continue
			}
			switch e.Kind {
			case supervise.KindUpgrade:
				handed = e.PID == r.Instance.PID
				healthy = 0
			case supervise.KindUpgradeRefused:
				if e.PID == r.Instance.PID {
					return errors.New(e.Message)
				}
			case supervise.KindRollback:
				if handed {
					return errors.New(e.Message)
				}
			case supervise.KindCrash:
				// If rollback was impossible the supervisor retries the
				// candidate as a normal restart, with no upgraded event.
				if handed && healthy == 0 {
					return errors.New(e.Message)
				}
			case supervise.KindUpgraded:
				if handed {
					healthy = e.PID
				}
			}
		}
		if healthy != 0 {
			i, err := inspectUpdateInstance()
			if err != nil {
				return err
			}
			if i.Supervisor != r.Instance.Supervisor || i.SupervisorStart != r.Instance.SupervisorStart ||
				i.PID != healthy || i.PID == r.Instance.PID || i.Layout != r.Instance.Layout ||
				!sameFile(i.Exe, exe) || !sameFile(i.Layout.Link, exe) {
				return errors.New("健康检查后的 Argo 实例或安装链接与目标不符")
			}
			got, err := install.FileSHA(exe)
			if err != nil {
				return err
			}
			if got != r.SHA256 {
				return errors.New("健康检查后的 Argo 与目标 sha256 不符")
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("未确认 Argo 升级通过健康检查，请查看 argo logs --component supervise：%w", ctx.Err())
		case <-tick.C:
		}
	}
}
