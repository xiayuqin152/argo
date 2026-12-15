package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"loom/internal/binname"
	"loom/internal/control"
	"loom/internal/install"
	"loom/internal/paths"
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
}

func (i updateInstance) superviseDir() string {
	return filepath.Join(i.Dirs.State, "supervise")
}

// The usual serveRunning creates loomd.pid. A check must leave even an empty
// HOME alone, and an unreadable or locked-but-incomplete record is not "off".
func lockedFields(path string) ([]string, error) {
	f, err := paths.OpenRegular(path, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err == nil {
		return nil, nil
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return nil, fmt.Errorf("无法核验已锁定的 %s", path)
	}
	return fields, nil
}

func inspectUpdateInstance() (updateInstance, error) {
	var i updateInstance
	var err error
	i.Dirs, err = statefile.DefaultDirs()
	if err != nil {
		return i, err
	}
	serve, err := lockedFields(filepath.Join(i.Dirs.State, "loomd.pid"))
	if err != nil {
		return i, err
	}
	sdir := i.superviseDir()
	supervisor, err := lockedFields(supervise.PIDFile(sdir))
	if err != nil {
		return i, err
	}
	if serve == nil && supervisor == nil {
		i.Layout, err = stoppedUpdateLayout()
		return i, err
	}
	if len(serve) != 3 || len(supervisor) != 1 {
		return i, errors.New("argo serve 未受看护或正在重启，拒绝切换版本；请在服务停止后或看护进程就绪后重试")
	}
	i.PID, _ = strconv.Atoi(serve[0])
	port, _ := strconv.Atoi(serve[1])
	i.Start = serve[2]
	i.Supervisor, _ = strconv.Atoi(supervisor[0])
	info, ok := procid.StatMeta(i.PID)
	if !ok || info.Start != i.Start || i.Supervisor <= 1 || info.PPID != i.Supervisor || port <= 0 || port > 65535 {
		return i, errors.New("无法核验 argo serve 与看护进程的身份")
	}
	rec, err := verifyRecordedLoomdProcess(i.PID, i.Start, readPIDExec(), "serve", port, false)
	if err != nil {
		return i, err
	}
	i.Exe = procid.ImagePath(i.PID)
	if !sameFile(i.Exe, fmt.Sprintf("/proc/%d/exe", i.PID)) {
		return i, errors.New("运行中的 Argo 可执行文件已被替换，无法安全回滚")
	}
	i.SupervisorStart = procid.Start(i.Supervisor)
	if err := verifySupervisorPID(i.Supervisor, sdir); err != nil {
		// A 1.0.9 supervisor lacks the separate identity files. It must
		// still be this serve's live parent and hold the supervisor lock.
		if !errors.Is(err, errSupervisorUnrecorded) || !legacySupervised(rec.link) || i.SupervisorStart == "" || !isLoomdSubcommand(i.Supervisor, "_supervise") {
			return i, err
		}
	}
	if rec.link != "" && !filepath.IsAbs(rec.link) {
		cwd := procid.Cwd(i.PID)
		if cwd == "" || procid.Start(i.PID) != i.Start {
			return i, errors.New("无法解析看护进程的 --link")
		}
		rec.link = filepath.Join(cwd, rec.link)
	}
	i.Layout, err = serveLayout(rec.link)
	return i, err
}

// A stopped daemon has no authoritative --link. Recognize a managed
// "argo install --link" and the argo -> loomd alias left by an old
// supervisor, without taking ownership of arbitrary wrapper symlinks.
func stoppedUpdateLayout() (install.Layout, error) {
	l, err := install.DefaultLayout()
	if err != nil {
		return l, err
	}
	exe := procid.ImagePath(os.Getpid())
	if !l.Manages(exe) {
		return l, nil
	}
	invoked, err := exec.LookPath(os.Args[0])
	if err != nil && !errors.Is(err, exec.ErrDot) {
		return l, nil
	}
	link, err := filepath.Abs(invoked)
	if err != nil {
		return l, err
	}
	target, err := os.Readlink(link)
	if err != nil {
		return l, nil
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	info, err := os.Lstat(target)
	if err == nil && (info.Mode().IsRegular() || canonicalLink(target) == link) && sameFile(target, "/proc/self/exe") {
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
func updateHandler(supervisor int, updating *atomic.Bool, upgraded chan<- struct{}) control.Handler {
	return func(ctx context.Context, req control.Request) (any, error) {
		var r updateRequest
		if err := json.Unmarshal(req.Params, &r); err != nil {
			return nil, err
		}
		i, err := inspectUpdateInstance()
		if err != nil {
			return nil, err
		}
		if i != r.Instance || i.PID != os.Getpid() || i.Supervisor != supervisor || supervisor != os.Getppid() {
			return nil, errors.New("更新请求与当前受看护的 Argo 实例不符")
		}
		if !updating.CompareAndSwap(false, true) {
			return nil, errors.New("另一个升级正在进行")
		}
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
			return "", fmt.Errorf("旧版服务不支持原地更新。请在这台机器上核对 argo status 和原启动参数，执行 argo stop，用已校验的新程序执行 install --link %s，再按原参数启动服务并检查 argo status：%w", shellQuoteSingle(r.Instance.Layout.Link), err)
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
			if e.Time.Before(started) || e.Exe != exe {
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
