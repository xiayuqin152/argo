package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/herdrcore"
	"loom/internal/paths"
)

const hcHelp = `Usage:
  argo hc status [--json]
      show resolved herdr-core binary and live server status (read-only)
  argo hc update [--version VERSION | --from PATH] [--force] [--json]
      install a verified herdr-core release and hot-restart active terminals
  argo hc restart [--json]
      zero-drop hot-restart of the running herdr-core server
`

func init() {
	featureHelp = append(featureHelp, func() string {
		return "  argo hc status|update|restart [--json] manage the herdr-core terminal runtime\n"
	})
}

type hcStatusView struct {
	Running       bool                   `json:"running"`
	Busy          bool                   `json:"busy,omitempty"`
	Socket        string                 `json:"socket"`
	Owned         bool                   `json:"owned"`
	ServerVersion string                 `json:"serverVersion,omitempty"`
	PID           uint32                 `json:"pid,omitempty"`
	UptimeMs      uint64                 `json:"uptimeMs,omitempty"`
	Live          uint                   `json:"live,omitempty"`
	Finished      uint                   `json:"finished,omitempty"`
	Holders       []herdrcore.HolderInfo `json:"holders,omitempty"`
	BinaryPath    string                 `json:"binaryPath,omitempty"`
	BinaryVersion string                 `json:"binaryVersion,omitempty"`
	BundledSeed   bool                   `json:"bundledSeed,omitempty"`
	PinnedVersion string                 `json:"pinnedVersion"`
	Error         string                 `json:"error,omitempty"`
}

type hcRestartView struct {
	Restarted     bool   `json:"restarted"`
	Socket        string `json:"socket"`
	BinaryPath    string `json:"binaryPath"`
	BinaryVersion string `json:"binaryVersion"`
	PID           uint32 `json:"pid,omitempty"`
	ServerVersion string `json:"serverVersion,omitempty"`
	Live          uint   `json:"live,omitempty"`
}

func hcCommand(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageError(errors.New("usage: argo hc <status|update|restart> [--help]"))
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, hcHelp)
		return flag.ErrHelp
	case "status":
		return hcStatusCommand(args[1:], stdout)
	case "update":
		return hcUpdateCommand(args[1:], stdout)
	case "restart":
		return hcRestartCommand(args[1:], stdout)
	default:
		return suggestSubcommandError("hc", args[0], []string{"restart", "status", "update"})
	}
}

func hcStatusCommand(args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo hc status", flag.ContinueOnError)
	f.SetOutput(stdout)
	f.Usage = func() { fmt.Fprint(stdout, hcHelp) }
	asJSON := f.Bool("json", false, "print status as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo hc status [--json]"))
	}

	ctx, cancel := interruptible()
	defer cancel()

	view := hcStatusView{PinnedVersion: herdrcore.PinnedVersion}
	if sock, owned, serr := herdrcore.ResolveSocketReadOnly(); serr == nil {
		view.Socket = sock
		view.Owned = owned
		ownedCopy := owned
		if cl, cerr := herdrcore.NewClient(herdrcore.ClientOptions{
			Socket:       sock,
			Owned:        &ownedCopy,
			AutoStart:    false,
			DialTimeout:  1500 * time.Millisecond,
			HelloTimeout: 2 * time.Second,
		}); cerr == nil {
			if st, err := cl.ServerStatus(ctx); err == nil && st != nil {
				view.Running = true
				view.ServerVersion = st.Version
				view.PID = st.PID
				view.UptimeMs = st.UptimeMs
				view.Live = st.Live
				view.Finished = st.Finished
				view.Holders = st.Holders
			} else if errors.Is(err, herdrcore.ErrBusy) {
				view.Busy = true
				view.Error = err.Error()
			} else if err != nil && !errors.Is(err, herdrcore.ErrNoSocket) {
				view.Error = err.Error()
			}
		}
	} else {
		view.Error = serr.Error()
	}

	if binInfo, bundled, berr := herdrcore.ResolveInfoReadOnly(); berr == nil {
		view.BinaryPath = binInfo.Path
		view.BinaryVersion = binInfo.Version
		view.BundledSeed = bundled
	} else if view.Error == "" {
		view.Error = berr.Error()
	}

	if *asJSON {
		return json.NewEncoder(stdout).Encode(view)
	}

	switch {
	case view.Running:
		fmt.Fprintf(stdout, "herdr-core:  运行中（pid %d，v%s，活跃终端 %d 个，已结束 %d 个）\n",
			view.PID, view.ServerVersion, view.Live, view.Finished)
	case view.Busy:
		fmt.Fprintf(stdout, "herdr-core:  响应繁忙（%s）\n", view.Error)
	default:
		fmt.Fprintln(stdout, "herdr-core:  未运行")
	}
	fmt.Fprintf(stdout, "socket:      %s\n", view.Socket)
	switch {
	case view.BinaryPath != "":
		fmt.Fprintf(stdout, "可用二进制:  %s（v%s）\n", view.BinaryPath, view.BinaryVersion)
	case view.BundledSeed:
		fmt.Fprintf(stdout, "可用二进制:  内置种子包（v%s，首次启动时自动解压）\n", view.BinaryVersion)
	default:
		fmt.Fprintln(stdout, "可用二进制:  未安装")
	}
	return nil
}

func requireFullTaskAutonomy(action string) error {
	level, from, fromAgent, err := providers.CallerAutonomyCapReadOnly()
	if err != nil {
		return fmt.Errorf("无法校验任务权限（%s）：%w", action, err)
	}
	if level != "" && level != providers.AutonomyFull {
		if fromAgent {
			return fmt.Errorf("Agent %s（自主级别 %s）无权执行 %s", from, level, action)
		}
		return fmt.Errorf("后台任务 %s（自主级别 %s）无权执行 %s", from, level, action)
	}
	return nil
}

// requireOperatorCLI enforces that the calling process is an unaffiliated human
// operator rather than a background task or Agent (managed, unmanaged-terminal,
// reparented cgroup, or external hosted session).
//
// When requireDaemon is true (for daemon-backed commands such as `argo digest`),
// a live control socket is mandatory so `--port` / `--token-file` or a forged
// XDG_STATE_HOME cannot skip daemon-side ControlGate verification.
//
// When requireDaemon is false (for offline-capable commands such as
// `argo worktree` mutators or `argo token`), local read-only identity checks
// still run offline without creating state files, and ControlGate is queried on
// every unique live control.sock discovered across paths.StateDir(), symlinked
// state files inside paths.StateDir(), any explicit target paths (such as
// `--token-file`), and `$HOME/.local/state/loom`.
var peerTaskScope = providers.PeerTaskScope

func requireOperatorCLI(action string, requireDaemon bool, hint string) error {
	return requireOperatorCLIWithTargets(action, requireDaemon, hint)
}

func requireOperatorCLIWithTargets(action string, requireDaemon bool, hint string, targetPaths ...string) error {
	id, err := providers.CallerIdentityReadOnly()
	if err != nil {
		return fmt.Errorf("无法校验任务权限（%s）：%w", action, err)
	}
	if id.Limit != "" && id.Limit != providers.AutonomyFull {
		if id.FromAgent {
			return fmt.Errorf("Agent %s（自主级别 %s）无权执行 %s", id.From, id.Limit, action)
		}
		return fmt.Errorf("后台任务 %s（自主级别 %s）无权执行 %s", id.From, id.Limit, action)
	}
	if id.TaskID != "" {
		return operatorRefusal(fmt.Sprintf("后台任务 %s 不能直接执行 %s", id.TaskID, action), hint)
	}
	if id.RunID != "" {
		return operatorRefusal(fmt.Sprintf("Agent %s 不能直接执行 %s", id.RunID, action), hint)
	}
	if scope := peerTaskScope(os.Getpid()); strings.HasPrefix(scope, "argo-runner-") || strings.HasPrefix(scope, "loom-runner-") {
		return operatorRefusal(fmt.Sprintf("后台任务执行器（%s）不能直接执行 %s", scope, action), hint)
	}
	stateDir, err := paths.StateDir()
	if err != nil {
		return err
	}
	if requireDaemon {
		primaryDirs := make([]string, 0, 2)
		for _, tp := range targetPaths {
			if strings.TrimSpace(tp) != "" {
				if resolved := resolvePathParentDir(tp); resolved != "" {
					primaryDirs = append(primaryDirs, resolved)
				}
				break
			}
		}
		primaryDirs = append(primaryDirs, stateDir)
		seen := make(map[string]bool)
		primaryVerified := false
		for _, dir := range primaryDirs {
			dialPath, canonicalSock, ok, err := resolveExistingControlSocket(dir)
			if err != nil {
				return err
			}
			if !ok || seen[canonicalSock] {
				continue
			}
			seen[canonicalSock] = true
			if err := callOperatorSocket(dialPath, action, true, hint); err != nil {
				return err
			}
			primaryVerified = true
		}
		for _, dir := range operatorCandidateStateDirs(stateDir, targetPaths...) {
			dialPath, canonicalSock, ok, err := resolveExistingControlSocket(dir)
			if err != nil {
				return err
			}
			if !ok || seen[canonicalSock] {
				continue
			}
			seen[canonicalSock] = true
			if err := callOperatorSocket(dialPath, action, false, hint); err != nil {
				return err
			}
		}
		if !primaryVerified {
			return fmt.Errorf("当前 Argo 控制服务未运行，无法校验 %s 权限（请先启动 Argo）", action)
		}
		return nil
	}
	seen := make(map[string]bool)
	for _, dir := range operatorCandidateStateDirs(stateDir, targetPaths...) {
		dialPath, canonicalSock, ok, err := resolveExistingControlSocket(dir)
		if err != nil {
			return err
		}
		if !ok || seen[canonicalSock] {
			continue
		}
		seen[canonicalSock] = true
		if err := callOperatorSocket(dialPath, action, false, hint); err != nil {
			return err
		}
	}
	return nil
}

func canonicalStatePath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func resolvePathParentDir(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil && resolved != "" {
		return filepath.Dir(filepath.Clean(resolved))
	}
	if link, err := os.Readlink(abs); err == nil && link != "" {
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(abs), link)
		}
		return filepath.Dir(canonicalStatePath(link))
	}
	return filepath.Dir(canonicalStatePath(abs))
}

func operatorCandidateStateDirs(stateDir string, targetPaths ...string) []string {
	dirs := make([]string, 0, 2+len(targetPaths))
	seen := make(map[string]bool)
	add := func(dir string) {
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		key := canonicalStatePath(clean)
		if seen[key] {
			return
		}
		seen[key] = true
		dirs = append(dirs, clean)
	}
	add(stateDir)
	for _, name := range []string{"token", "loomd.pid", "ptyd-v1.sock", "workspaces.json", "supervise"} {
		p := filepath.Join(stateDir, name)
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
			add(resolvePathParentDir(p))
		}
	}
	for _, tp := range targetPaths {
		if strings.TrimSpace(tp) == "" {
			continue
		}
		if abs, err := filepath.Abs(tp); err == nil {
			add(filepath.Dir(abs))
		}
		add(resolvePathParentDir(tp))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.IsAbs(home) {
		add(filepath.Join(home, ".local", "state", "loom"))
	}
	return dirs
}

func resolveExistingControlSocket(dir string) (dialPath, canonicalSock string, ok bool, err error) {
	if dir == "" {
		return "", "", false, nil
	}
	rawSock := filepath.Join(filepath.Clean(dir), "control.sock")
	if _, statErr := os.Stat(rawSock); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, syscall.ENOTDIR) {
			return "", "", false, nil
		}
		return "", "", false, statErr
	}
	canonicalSock = canonicalStatePath(rawSock)
	if len(rawSock) <= paths.SocketPathLimit() {
		dialPath, err = paths.ResolveSocketPath(rawSock)
		if err != nil {
			return "", "", false, err
		}
		return dialPath, canonicalSock, true, nil
	}
	if len(canonicalSock) <= paths.SocketPathLimit() {
		if alt, altErr := paths.ResolveSocketPath(canonicalSock); altErr == nil && alt == canonicalSock {
			if _, altStat := os.Stat(alt); altStat == nil {
				return alt, canonicalSock, true, nil
			}
		}
	}
	// os.Stat(rawSock) == nil already proved canonicalSock and its parent dir
	// exist on disk, so EnsureSocketPath only ensures the short temp alias
	// symlink to that existing canonical directory without creating any absent
	// candidate state directory.
	dialPath, err = paths.EnsureSocketPath(canonicalSock)
	if err != nil {
		return "", "", false, err
	}
	return dialPath, canonicalSock, true, nil
}

func callOperatorSocket(sockPath, action string, requireDaemon bool, hint string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var res struct {
		Operator bool `json:"operator"`
	}
	err := control.CallAt(ctx, sockPath, "cli.operator", map[string]string{"action": action}, &res)
	if err != nil {
		if !requireDaemon && (errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)) {
			return nil
		}
		if !requireDaemon && isUnknownControlMethod(err, "cli.operator") {
			return requireLegacyOperatorCLI(ctx, sockPath, action, hint)
		}
		var ce *control.Error
		if errors.As(err, &ce) && hint != "" && !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) && ce.Code == control.CodeFailed {
			return &control.Error{Msg: ce.Msg + "；" + hint, Code: ce.Code}
		}
		return err
	}
	if !res.Operator {
		return operatorRefusal(fmt.Sprintf("当前调用方无权直接执行 %s", action), hint)
	}
	return nil
}

func isUnknownControlMethod(err error, method string) bool {
	var ce *control.Error
	return errors.As(err, &ce) && ce.Code == control.CodeUsage && strings.HasPrefix(ce.Msg, fmt.Sprintf("未知方法 %q", method))
}

// requireLegacyOperatorCLI falls back to cli.context when an offline-capable
// operator CLI runs against a pre-v1.0.136 daemon that does not register
// cli.operator (e.g., during live upgrades via `argo install`, `argo setup`,
// `argo stop`, or `argo uninstall`). Local CallerIdentityReadOnly has already
// enforced task/Agent boundaries; cli.context still blocks reparented
// tasks/runs and external hosted Agents on v1.0.x daemons while allowing
// upgrades from pre-cli.context daemons (such as 1.0.9 loomd).
func requireLegacyOperatorCLI(ctx context.Context, sockPath, action, hint string) error {
	var legacy struct {
		Run      string          `json:"run"`
		Task     string          `json:"task"`
		External json.RawMessage `json:"external"`
	}
	err := control.CallAt(ctx, sockPath, "cli.context", nil, &legacy)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) || isUnknownControlMethod(err, "cli.context") {
			return nil
		}
		return err
	}
	if legacy.Task != "" {
		return operatorRefusal(fmt.Sprintf("后台任务 %s 不能直接执行 %s", legacy.Task, action), hint)
	}
	if legacy.Run != "" {
		return operatorRefusal(fmt.Sprintf("Agent %s 不能直接执行 %s", legacy.Run, action), hint)
	}
	if trimmed := strings.TrimSpace(string(legacy.External)); trimmed != "" && trimmed != "null" {
		return operatorRefusal(fmt.Sprintf("外部托管 Agent 会话不能直接执行 %s", action), hint)
	}
	return nil
}

func operatorRefusal(msg, hint string) error {
	if hint != "" {
		return errors.New(msg + "；" + hint)
	}
	return errors.New(msg)
}

func hcUpdateCommand(args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo hc update", flag.ContinueOnError)
	f.SetOutput(stdout)
	f.Usage = func() { fmt.Fprint(stdout, hcHelp) }
	version := f.String("version", "", "target herdr-core release version (default: latest)")
	from := f.String("from", "", "install from a local binary, .tar.gz archive, or .app bundle")
	force := f.Bool("force", false, "allow downgrade or protocol generation override")
	asJSON := f.Bool("json", false, "print update result as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo hc update [--version VERSION | --from PATH] [--force] [--json]"))
	}
	if strings.TrimSpace(*version) != "" && strings.TrimSpace(*from) != "" {
		return usageError(errors.New("cannot specify both --version and --from"))
	}
	if err := requireFullTaskAutonomy("argo hc update"); err != nil {
		return err
	}

	ctx, cancel := interruptible()
	defer cancel()

	res, err := herdrcore.Update(ctx, herdrcore.UpdateOptions{
		Version:  strings.TrimSpace(*version),
		FromFile: strings.TrimSpace(*from),
		Force:    *force,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(res)
	}
	if res.Restarted {
		fmt.Fprintf(stdout, "已安装 herdr-core v%s 至 %s，并完成无损热重启\n", res.Version, res.Path)
	} else {
		fmt.Fprintf(stdout, "已安装 herdr-core v%s 至 %s\n", res.Version, res.Path)
	}
	return nil
}

func hcRestartCommand(args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo hc restart", flag.ContinueOnError)
	f.SetOutput(stdout)
	f.Usage = func() { fmt.Fprint(stdout, hcHelp) }
	asJSON := f.Bool("json", false, "print restart result as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo hc restart [--json]"))
	}
	if err := requireFullTaskAutonomy("argo hc restart"); err != nil {
		return err
	}

	ctx, cancel := interruptible()
	defer cancel()

	binInfo, err := herdrcore.ResolveInfo()
	if err != nil {
		return err
	}
	cl, err := herdrcore.NewClient(herdrcore.ClientOptions{
		AutoStart: false,
		Bin:       binInfo.Path,
	})
	if err != nil {
		return err
	}
	restarted, err := cl.HotRestart(ctx, binInfo.Path)
	if err != nil {
		return err
	}

	view := hcRestartView{
		Restarted:     restarted,
		Socket:        cl.Socket,
		BinaryPath:    binInfo.Path,
		BinaryVersion: binInfo.Version,
	}
	if restarted {
		if st, serr := cl.ServerStatus(ctx); serr == nil && st != nil {
			view.PID = st.PID
			view.ServerVersion = st.Version
			view.Live = st.Live
		}
	}

	if *asJSON {
		return json.NewEncoder(stdout).Encode(view)
	}
	if !restarted {
		fmt.Fprintln(stdout, "herdr-core 未在运行，无需重启")
		return nil
	}
	fmt.Fprintf(stdout, "已热重启 herdr-core（pid %d，v%s，保留活跃终端 %d 个）\n", view.PID, view.ServerVersion, view.Live)
	return nil
}
