package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/drift"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/server"
	"loom/internal/statefile"
	"loom/internal/supervise"
)

// stackArgs are the serve flags a restarted serve stack starts with.
type stackArgs struct {
	supervisor int    // pid, 0 when serve is not supervised
	sdir       string // the supervisor's state (identity records)
	serveOptions
}

// newDrift is the 设置 › 关于 component board (UD-03): serve itself, its
// supervisor (restartable with serve when nothing is in flight), ptyd
// (restartable when it has no terminal) and the Agent wrappers (never:
// they end with their Agent).
func (f *features) newDrift(args stackArgs) (*drift.Board, error) {
	id, err := drift.NewProc()
	if err != nil {
		return nil, err
	}
	self := []int{os.Getpid()}
	sources := []drift.Source{
		{Name: "serve", Label: "Argo 服务", PIDs: func() []int { return self }},
		{Name: "supervise", Label: "看护进程", PIDs: args.supervisorPIDs,
			Why: "这个 Argo 不是由看护进程启动的",
			Restart: &drift.Restarter{Idle: f.stackIdle, Run: func(context.Context) error { return spawnStackRestart(args) },
				KeepPendingOnSuccess: true,
				Why:                  "和 Argo 服务一起重启，页面和 Mac 会断开几秒后自动重连；终端和 Agent 不受影响"}},
		{Name: "ptyd", Label: "终端守护进程", PIDs: f.ptydPIDs, TransientAbsent: f.ptydTransientAbsent,
			Restart: &drift.Restarter{Idle: f.ptydIdle, Run: f.restartPTYD, ModeFunc: f.ptydRestartMode,
				Requires:    "supervise",
				RequiresWhy: "旧版看护进程不识别无损交接标记，会误报终端已结束；请先重启看护进程并确认已是当前版本，再重启终端守护进程",
				Gate:        args.ptydRestartGate,
				Why:         "热交接升级终端守护进程，现有终端与 Agent 会话保持不断连"}},
		{Name: "agents", Label: "Agent 包装进程", PIDs: liveWrapperPIDs,
			Why: "包装进程随 Agent 一起运行，不能单独重启；结束这个 Agent 并续接后，它会用新版本启动"},
	}
	board := drift.New(id, drift.SelfLabel(server.Version, server.Commit), sources...)
	board.Guard = func(ctx context.Context, _ string) error {
		if server.IsCLIAgent(ctx) {
			return errors.New("Agent 不能重启 Argo 组件")
		}
		return nil
	}
	return board, nil
}

// supervisorPIDs is the supervisor serve was started by, checked against
// its recorded start time and executable on every call (BG60-02): after it
// died its pid may name any other program.
func (a stackArgs) supervisorPIDs() []int {
	if a.supervisor <= 0 {
		return nil
	}
	if _, err := verifySupervisorPID(a.supervisor, a.sdir); err != nil {
		return nil
	}
	return []int{a.supervisor}
}

func (f *features) ptydNoSpawnClient() *ptyd.Client {
	s := f.srv.Load()
	if s == nil || s.PTY == nil || s.PTY.Socket == "" {
		return nil
	}
	return &ptyd.Client{Socket: s.PTY.Socket}
}

func (f *features) ptydPIDs() []int {
	s := f.srv.Load()
	if s == nil || s.PTY == nil {
		return nil
	}
	pid, err := s.PTY.PingWithin(time.Second, time.Second)
	if err != nil || pid <= 0 {
		return nil
	}
	return []int{pid}
}

func (f *features) ptydTransientAbsent() bool {
	c := f.ptydNoSpawnClient()
	if c == nil {
		return false
	}
	return !ptyd.DaemonLockFree(c.Socket)
}

func (f *features) ptydRestartMode() (string, string) {
	s := f.srv.Load()
	if s != nil && s.PTY != nil && s.PTY.SupportsDetachShutdown() {
		return "hot", "热交接升级终端守护进程，现有终端与 Agent 会话保持不断连"
	}
	return "idle", "没有终端时才重启，不会结束任何终端"
}

func (f *features) ptydIdle() (bool, string) {
	s := f.srv.Load()
	c := f.ptydNoSpawnClient()
	if s == nil || s.PTY == nil || c == nil {
		return false, "Argo 尚未就绪"
	}
	if f.updating.Load() {
		return false, "正在升级 Argo"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	list, hello, unclaimed, err := c.ListNoSpawnWithHelloContext(ctx)
	if err != nil {
		return false, "读不到终端列表：" + err.Error()
	}
	if ptyd.HelloSupportsLosslessDetach(hello) {
		if ok, reason := ptyd.CheckTransientLaunchGuards(hello, list, unclaimed); !ok {
			return false, reason
		}
		if s.HasPendingPromotes() {
			return false, "有终端正在切换 Agent 原位托管"
		}
		return true, ""
	}
	if unclaimed > 0 {
		return false, fmt.Sprintf("还有 %d 个待接管终端", unclaimed)
	}
	ownedCount := 0
	for _, t := range list {
		if !t.External {
			ownedCount++
		}
	}
	if ownedCount > 0 {
		return false, fmt.Sprintf("还有 %d 个终端", ownedCount)
	}
	return true, ""
}

func (f *features) restartPTYD(ctx context.Context) error {
	s := f.srv.Load()
	c := f.ptydNoSpawnClient()
	if s == nil || s.PTY == nil || c == nil {
		err := errors.New("Argo 尚未就绪")
		f.failHandoff(err)
		return err
	}
	if f.updating.Load() {
		err := errors.New("正在升级 Argo，请稍后重试")
		f.failHandoff(err)
		return err
	}
	hello, err := c.ProbeHelloWithin(ctx, 2*time.Second, 3*time.Second)
	if err != nil {
		f.failHandoff(err)
		return err
	}
	if ptyd.HelloSupportsLosslessDetach(hello) {
		return f.restartPTYDLossless(ctx, s, c)
	}
	return s.PTY.RestartIfIdle(func(pid int) error {
		if !isLoomdSubcommand(pid, "ptyd") {
			return fmt.Errorf("pid %d 不是 argo ptyd", pid)
		}
		return syscall.Kill(pid, syscall.SIGTERM)
	})
}

// restartPTYDLossless performs the detach-shutdown handoff and compares the
// real terminal IDs and Agent runs on this host before and after.
func (f *features) restartPTYDLossless(ctx context.Context, s *server.Server, c *ptyd.Client) error {
	var before handoffSnapshot
	var beforeKnown bool
	var oldPID int
	err := s.PTY.RestartDetach(ctx, func(pid int, list []ptyd.Info) error {
		if f.updating.Load() {
			return errors.New("正在升级 Argo，已取消终端守护进程热重启")
		}
		if s.HasPendingPromotes() {
			return errors.New("有终端正在切换 Agent 原位托管，请稍后重试")
		}
		oldPID = pid
		before = snapshotHandoff(list)
		beforeKnown = true
		f.setHandoff(drift.HandoffReport{Status: drift.HandoffRunning})
		return nil
	})
	if err != nil {
		if !beforeKnown {
			f.setHandoff(drift.HandoffReport{Status: drift.HandoffFailed, Reason: "未执行无损交接：" + err.Error()})
			return err
		}
		// The handoff may or may not have happened. If the old daemon still
		// answers, nothing changed; otherwise compare whatever answers now.
		if _, hello, _, perr := probeHandoffOnce(ctx, c); perr == nil && hello.PID == oldPID {
			f.setHandoff(drift.HandoffReport{Status: drift.HandoffFailed, Reason: "未完成无损交接：" + err.Error()})
			return err
		}
		afterList, obsErr := observeHandoffAfter(ctx, c, oldPID)
		if obsErr != nil {
			f.setHandoff(drift.HandoffReport{
				Status:          drift.HandoffUnknown,
				BeforeTerminals: len(before.Terminals),
				BeforeAgents:    len(before.Agents),
				Reason:          "交接后无法确认终端列表：" + obsErr.Error(),
			})
			return err
		}
		after := snapshotHandoff(afterList)
		keptT, keptA := compareHandoff(before, after)
		if keptT != len(before.Terminals) || keptA != len(before.Agents) {
			f.setHandoff(drift.HandoffReport{
				Status:          drift.HandoffPartial,
				BeforeTerminals: len(before.Terminals),
				KeptTerminals:   keptT,
				BeforeAgents:    len(before.Agents),
				KeptAgents:      keptA,
				Reason:          "无损交接命令返回错误：" + err.Error(),
			})
		} else {
			f.setHandoff(drift.HandoffReport{
				Status:          drift.HandoffUnknown,
				BeforeTerminals: len(before.Terminals),
				BeforeAgents:    len(before.Agents),
				Reason:          "无损交接命令返回错误：" + err.Error(),
			})
		}
		return err
	}
	afterList, obsErr := observeHandoffAfter(ctx, c, oldPID)
	if obsErr != nil {
		f.setHandoff(drift.HandoffReport{
			Status:          drift.HandoffUnknown,
			BeforeTerminals: len(before.Terminals),
			BeforeAgents:    len(before.Agents),
			Reason:          "交接后无法确认终端列表：" + obsErr.Error(),
		})
		return nil
	}
	after := snapshotHandoff(afterList)
	keptT, keptA := compareHandoff(before, after)
	status := drift.HandoffPreserved
	if keptT != len(before.Terminals) || keptA != len(before.Agents) {
		status = drift.HandoffPartial
	}
	f.setHandoff(drift.HandoffReport{
		Status:          status,
		BeforeTerminals: len(before.Terminals),
		KeptTerminals:   keptT,
		BeforeAgents:    len(before.Agents),
		KeptAgents:      keptA,
	})
	return nil
}

// stackIdle: nothing would notice serve going away for a few seconds. Agents
// keep running in ptyd, but a working one may be in the middle of a browser
// or task call to serve.
func (f *features) stackIdle() (bool, string) {
	s := f.srv.Load()
	if s == nil {
		return false, "Argo 尚未就绪"
	}
	b := busyOf(s.WorkingAgents, providers.ListTasksLenient)
	if f.sched != nil {
		b.scheduled = f.sched.Running()
	}
	b.upgrading = f.updating.Load()
	return b.idle()
}

// stackBusy is what a serve restart would interrupt; unknown are the lists
// that could not be read.
type stackBusy struct {
	agents, tasks, scheduled int
	upgrading                bool
	unknown                  []string
}

// busyOf counts working Agents and running tasks. A list that cannot be
// read makes the stack busy (BG60-01), even if what was read is empty.
func busyOf(agents func() ([]server.WorkingAgent, error), tasks func() ([]providers.TaskMeta, error)) stackBusy {
	var b stackBusy
	list, err := agents()
	if err != nil {
		b.unknown = append(b.unknown, "读不到 Agent 状态（"+err.Error()+"）")
	}
	b.agents = len(list)
	all, err := tasks()
	if err != nil {
		b.unknown = append(b.unknown, "读不到后台任务列表（"+err.Error()+"）")
	}
	for _, t := range all {
		if !t.Ended() && t.Status != providers.TaskQueued {
			b.tasks++
		}
	}
	return b
}

func (b stackBusy) idle() (bool, string) {
	busy := append([]string{}, b.unknown...)
	if b.agents > 0 {
		busy = append(busy, fmt.Sprintf("%d 个 Agent 在工作", b.agents))
	}
	if b.tasks > 0 {
		busy = append(busy, fmt.Sprintf("%d 个后台任务在跑", b.tasks))
	}
	if b.scheduled > 0 {
		busy = append(busy, fmt.Sprintf("%d 个定时任务在跑", b.scheduled))
	}
	if b.upgrading {
		busy = append(busy, "正在升级 Argo")
	}
	return len(busy) == 0, strings.Join(busy, "、")
}

type driftFileStamp struct {
	mod       int64
	size      int64
	dev       uint64
	ino       uint64
	ctimeSec  int64
	ctimeNsec int64
	mode      os.FileMode
	ok        bool
}

func driftStampFromInfo(info os.FileInfo) driftFileStamp {
	if info == nil {
		return driftFileStamp{}
	}
	st := driftFileStamp{
		mod:  info.ModTime().UnixNano(),
		size: info.Size(),
		mode: info.Mode(),
		ok:   true,
	}
	fillDriftStat(&st, info)
	return st
}

type wrapperCacheEntry struct {
	stamp   driftFileStamp
	present bool
	rt      model.Runtime
	ok      bool
}

type wrapperRuntimeCache struct {
	mu      sync.Mutex
	entries map[string]wrapperCacheEntry
}

var (
	wrapperRuntimes    wrapperRuntimeCache
	readWrapperRuntime = store.ReadWrapperProcess
)

func (c *wrapperRuntimeCache) read(id, runDir, runtimePath string) (model.Runtime, bool) {
	info, err := os.Stat(runtimePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			var dirStamp driftFileStamp
			if di, derr := os.Stat(runDir); derr == nil {
				dirStamp = driftStampFromInfo(di)
			}
			c.mu.Lock()
			if c.entries == nil {
				c.entries = map[string]wrapperCacheEntry{}
			}
			c.entries[runtimePath] = wrapperCacheEntry{stamp: dirStamp, present: false}
			c.mu.Unlock()
			return model.Runtime{}, false
		}
		c.mu.Lock()
		delete(c.entries, runtimePath)
		c.mu.Unlock()
		return model.Runtime{}, false
	}
	if info.IsDir() {
		c.mu.Lock()
		delete(c.entries, runtimePath)
		c.mu.Unlock()
		return model.Runtime{}, false
	}
	stamp := driftStampFromInfo(info)
	c.mu.Lock()
	if ent, exists := c.entries[runtimePath]; exists && ent.present && ent.stamp == stamp {
		c.mu.Unlock()
		return ent.rt, ent.ok
	}
	c.mu.Unlock()

	rt, rerr := readWrapperRuntime(id)
	after, aerr := os.Stat(runtimePath)
	if aerr == nil && !after.IsDir() && driftStampFromInfo(after) == stamp {
		c.mu.Lock()
		if c.entries == nil {
			c.entries = map[string]wrapperCacheEntry{}
		}
		c.entries[runtimePath] = wrapperCacheEntry{stamp: stamp, present: true, rt: rt, ok: rerr == nil}
		c.mu.Unlock()
	}
	return rt, rerr == nil
}

func (c *wrapperRuntimeCache) prunePrefix(prefix string, keep map[string]struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if strings.HasPrefix(k, prefix) {
			if _, ok := keep[k]; !ok {
				delete(c.entries, k)
			}
		}
	}
}

// liveWrapperPIDs are the `_agent` wrappers of live runs.
func liveWrapperPIDs() []int {
	root, err := store.Root()
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{}, len(entries))
	var out []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id := e.Name()
		runDir := filepath.Join(root, id)
		runtimePath := filepath.Join(runDir, "runtime.json")
		seen[runtimePath] = struct{}{}
		rt, ok := wrapperRuntimes.read(id, runDir, runtimePath)
		if !ok || rt.Exited != nil || rt.PID <= 0 || rt.ProcessStart == "" || procid.Start(rt.PID) != rt.ProcessStart {
			continue
		}
		out = append(out, rt.PID)
	}
	wrapperRuntimes.prunePrefix(root+string(filepath.Separator), seen)
	return out
}

// stripLoomCallerEnv removes outer Argo task/run/terminal caller identity
// variables so a daemon-spawned helper does not forward stale launcher claims
// to `cli.operator`. Kept for compatibility; daemon spawns use
// stripDaemonCallerEnv to strip every caller-scoped variable.
func stripLoomCallerEnv(env []string) []string {
	kept := make([]string, 0, len(env))
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		switch key {
		case "LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID":
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// stripDaemonCallerEnv removes every per-terminal, per-run and per-task
// caller environment variable before a daemon helper is spawned.
func stripDaemonCallerEnv(env []string) []string {
	return supervise.StripCallerEnv(env)
}

// spawnStackRestart starts `loomd _restart-stack` detached. The supervisor
// and `loomd stop` signal serve's pid only, so the helper outlives serve.
func spawnStackRestart(a stackArgs) error {
	if a.supervisor <= 0 {
		return errors.New("这个 Argo 不是由看护进程启动的")
	}
	if a.supervisorPIDs() == nil {
		return errors.New("启动这个 Argo 的看护进程已不在运行")
	}
	exe, err := paths.Executable()
	if err != nil {
		return err
	}
	logPath, err := paths.State("loomd.log")
	if err != nil {
		return err
	}
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(exe, append([]string{"_restart-stack"}, a.serveFlags()...)...)
	cmd.Env = stripDaemonCallerEnv(os.Environ())
	cmd.Stdout, cmd.Stderr = log, log
	daemonLeaveTermScope(cmd, "restart-stack")
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// The steps of `_restart-stack`, vars for failure injection.
var (
	stopStack          = stopCommand
	startStack         = func(a stackArgs) error { return runServeArgs(append([]string{"--daemon"}, a.serveFlags()...)) }
	stackSupervisorUp  = func() bool { return buildSupervisorStatus().Verified }
	restartStackSettle = 500 * time.Millisecond // let serve answer the request that asked for this
)

// restartStackCommand is `loomd _restart-stack <serve flags>`: stop serve
// and its supervisor, then start both again from this binary. Terminals
// and Agents keep running in ptyd. serve --daemon reports a start that does
// not answer; the supervisor it started keeps retrying on its own. A start
// that fails before any supervisor runs leaves nobody to retry: it is
// recorded for the next serve to show (BG60-05).
func restartStackCommand(args []string) error {
	f := flag.NewFlagSet("argo _restart-stack", flag.ContinueOnError)
	var a stackArgs
	a.bindServeFlags(f, 0)
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || a.port <= 0 || a.port > 65535 || a.tokenFile == "" {
		return usageError(errors.New("usage: argo _restart-stack --port N --token-file FILE [--local] [--link PATH]"))
	}
	ignoreInheritedTermScopeIfVerifiedServeParent()
	if err := requireOperatorCLIWithTargets("argo _restart-stack", false, "重启本地 Argo 服务与看护进程属于破坏性运维操作，仅允许服务自身或用户交互终端执行", a.tokenFile); err != nil {
		return err
	}
	time.Sleep(restartStackSettle)
	fmt.Fprintf(os.Stderr, "%s restart-stack: 重启看护进程与 Argo 服务（UD-03）\n", time.Now().Format(time.RFC3339))
	if err := stopStack(); err != nil {
		// The old serve may still run: its health shows the record.
		err = fmt.Errorf("restart-stack: 停止失败，没有重启：%w", err)
		if rerr := recordStackRestart(err, false); rerr != nil {
			fmt.Fprintf(os.Stderr, "restart-stack: 记录结果失败：%v\n", rerr)
		}
		return err
	}
	err := startStack(a)
	failed := err
	if err != nil && stackSupervisorUp() {
		// serve did not answer in time, but the supervisor it started is
		// up and keeps retrying: a slow restart, not a failed one (BG91-01).
		fmt.Fprintf(os.Stderr, "restart-stack: %v；看护进程在运行，由它继续重试\n", err)
		failed = nil
	}
	if err != nil {
		err = fmt.Errorf("restart-stack: 已停止，重新启动失败：%w", err)
	}
	if failed != nil {
		failed = err
	}
	if rerr := recordStackRestart(failed, true); rerr != nil {
		fmt.Fprintf(os.Stderr, "restart-stack: 记录结果失败：%v\n", rerr)
	}
	return err
}

func stackRestartFile() (string, error) { return paths.State("restart-stack-failed.json") }

// recordStackRestart keeps a failed restart for the next serve (stopped:
// the stack was down when it failed); a successful one clears an older
// record.
func recordStackRestart(failed error, stopped bool) error {
	path, err := stackRestartFile()
	if err != nil {
		return err
	}
	if failed == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(map[string]any{"at": time.Now().UTC(), "error": failed.Error(), "stopped": stopped})
	if err != nil {
		return err
	}
	return statefile.WriteAtomic(path, b)
}

// stackRestartWarning is the warning for a recorded failed restart, read
// on every /api/health of a serve that outlived it (a failed stop). A record
// that cannot be read or parsed is said so, not shown as an empty one.
func stackRestartWarning() *statefile.Warning {
	path, err := stackRestartFile()
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var r struct {
		At      time.Time `json:"at"`
		Error   string    `json:"error"`
		Stopped bool      `json:"stopped"`
	}
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err == nil && (r.At.IsZero() || r.Error == "") {
		err = errors.New("缺少时间或原因")
	}
	if err != nil {
		return &statefile.Warning{Component: "restart-stack", Reason: err.Error(),
			Message: fmt.Sprintf("「空闲时重启」留下了失败记录，但读不出 %s（%v）；详情见 loomd.log", path, err)}
	}
	what := "没有完成"
	if r.Stopped {
		what = "停掉 Argo 后没能重新启动它"
	}
	return &statefile.Warning{Component: "restart-stack", Reason: r.Error,
		Message: fmt.Sprintf("%s 的「空闲时重启」%s（%s）；详情见 loomd.log", r.At.Local().Format("2006-01-02 15:04:05"), what, r.Error)}
}

// takeStackRestartFailure is stackRestartWarning for a starting serve, shown
// for its lifetime: the record is removed.
func takeStackRestartFailure() *statefile.Warning {
	w := stackRestartWarning()
	if path, err := stackRestartFile(); err == nil && w != nil {
		os.Remove(path)
	}
	return w
}
