package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/auth"
	"loom/internal/binname"
	"loom/internal/logrotate"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/procsig"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/supervise"
)

// superviseDir is the supervisor's state: supervisor.pid, upgrade.json,
// events.jsonl.
func superviseDir() (string, error) {
	return identityPath("supervise")
}

type supervisorInfo struct {
	pid          int
	stageUpdates bool
}

func peekSupervisedBy() supervisorInfo {
	v := os.Getenv(supervise.EnvSupervised)
	stage := os.Getenv(supervise.EnvStageUpdate)
	pid, _ := strconv.Atoi(v)
	return supervisorInfo{pid: pid, stageUpdates: pid > 0 && stage == v}
}

// Consume the parent's handover protocol before starting ptyd or terminals.
// Older supervisors, including those already using the argo link, expect
// serve to publish the new installation itself.
func supervisedBy() supervisorInfo {
	info := peekSupervisedBy()
	os.Unsetenv(supervise.EnvSupervised)
	os.Unsetenv(supervise.EnvStageUpdate)
	return info
}

// loomdLog is loomd.log's rotation (10 MiB × 3); serve and its supervisor
// share it.
var loomdLog = logrotate.Options{}

// superviseCommand is `loomd _supervise --port N --token-file F`, started
// detached by `serve --daemon` with its output on loomd.log. It runs serve
// as its child (docs/api.md v1.22 #9).
func superviseCommand(args []string) error {
	v, err := parseSuperviseFlags("argo _supervise", args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError(fmt.Errorf("usage: argo _supervise --port N --token-file FILE [--local] [--link PATH] [--upgrade-grace 30s]: %w", err))
	}
	if v.tokenFile == "" {
		return usageError(errors.New("usage: argo _supervise --port N --token-file FILE [--local] [--link PATH] [--upgrade-grace 30s]"))
	}
	if err := requireOperatorCLIWithTargets("argo _supervise", false, "启动本地 Argo 看护进程属于高权限运维操作，仅允许服务自身或用户交互终端执行", v.tokenFile); err != nil {
		return err
	}
	// The supervisor outlives its launcher: drop every caller-scoped terminal,
	// run, task and workspace variable before it starts serve or ptyd.
	for _, key := range supervise.CallerEnv {
		_ = os.Unsetenv(key)
	}
	if err := pinStateHome(); err != nil {
		return err
	}
	token, err := auth.LoadToken(v.tokenFile)
	if err != nil {
		return err
	}
	dir, err := superviseDir()
	if err != nil {
		return err
	}
	lock, err := supervise.Lock(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	logPath, err := paths.State("loomd.log")
	if err != nil {
		return err
	}
	log, err := logrotate.TakeOverIfStderr(logPath, loomdLog)
	if err != nil {
		return err
	}
	if log == nil { // run by hand: still log to loomd.log
		if log, err = logrotate.Open(logPath, loomdLog); err != nil {
			return err
		}
	}
	defer log.Close()
	exe := procid.ImagePath(os.Getpid())
	if exe == "" {
		exe, err = paths.Executable()
		if err != nil {
			return err
		}
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil && resolved != "" {
			exe = resolved
		}
	}
	socket, err := ptyd.SocketPath()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	v.link = canonicalLink(v.link)
	if v.link == "" && home != "" {
		v.link = filepath.Join(home, ".local", "bin", binname.Name)
	}
	procsig.Absorb(syscall.SIGHUP, syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	pty := &ptyd.Client{Socket: socket}
	stateRoot, err := paths.StateDir()
	if err != nil {
		return err
	}
	configRoot, err := paths.ConfigDir()
	if err != nil {
		return err
	}
	return supervise.Run(ctx, supervise.Options{
		Backup:      map[string]string{"state": stateRoot, "config": configRoot},
		Skip:        rollbackSkipDirs(),
		ShallowDirs: rollbackShallowDirs(stateRoot),
		SkipFile:    rollbackSkipFile,
		Exe:         exe,
		Args:            append([]string{"serve"}, v.serveFlags()...),
		Dir:             home,
		StateDir:        dir,
		Link:            v.link,
		Log:             log,
		LogOptions:      loomdLog,
		Health:          supervisorHealth(v.serveOptions, token),
		PTYDPingContext:    pty.PingContext,
		PTYDConsumeHandoff: func(oldPID int) bool { return ptyd.ConsumeLosslessHandoff(socket, oldPID, time.Minute) },
		Preflight:          handoverPreflight,
		BeforeRollback:  rollbackPutBack,
		Report:          supervise.Report,
		Notify:          supervise.Notify,
		UpgradeGrace:    v.upgradeGrace,
	})
}

func supervisorHealth(v serveOptions, token string) func(context.Context, int) error {
	return func(ctx context.Context, pid int) error {
		if v.local {
			// The child publishes only after binding the port. Until then
			// an unrelated listener could receive the token.
			s, err := readLocalStatus()
			if err != nil {
				return err
			}
			if s.PID != pid {
				return fmt.Errorf("%w: expected child %d, recorded %d", errLocalIdentity, pid, s.PID)
			}
			if err := verifyLocalForStart(s, v.port); err != nil {
				return err
			}
		}
		if !probeContext(ctx, v.port, token) {
			return errors.New("health check failed")
		}
		return nil
	}
}

const logComponents = "argo|ptyd|supervise"

const logsHelp = `usage: argo logs [-f] [-n 200] [--component ` + logComponents + `]

  argo       argo serve and its supervisor (loomd.log)
  ptyd       the terminal daemon (ptyd.log)
  supervise  crash, upgrade and rollback records (events.jsonl)
`

// logFile maps a component to its log and rotation.
func logFile(component string) (string, logrotate.Options, error) {
	switch component {
	case binname.Name:
		p, err := paths.State("loomd.log")
		return p, loomdLog, err
	case "ptyd":
		p, err := paths.State("ptyd.log")
		return p, logrotate.Options{}, err
	case "supervise":
		dir, err := superviseDir()
		return supervise.EventsFile(dir), supervise.EventsLog, err
	}
	return "", logrotate.Options{}, fmt.Errorf("未知组件 %q\n%s", component, logsHelp)
}

func logsCommand(args []string) error {
	f := flag.NewFlagSet("argo logs", flag.ContinueOnError)
	follow := f.Bool("f", false, "keep printing new lines")
	n := f.Int("n", 200, "lines to print first")
	component := f.String("component", binname.Name, logComponents)
	f.Usage = func() { fmt.Fprint(os.Stderr, logsHelp) }
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 || *n < 0 {
		fmt.Fprint(os.Stderr, logsHelp)
		return usageError(errors.New("usage: argo logs [-f] [-n N] [--component " + logComponents + "]"))
	}
	path, o, err := logFile(*component)
	if err != nil {
		return err
	}
	lines, err := logrotate.Tail(path, *n, o)
	if err != nil && !(errors.Is(err, os.ErrNotExist) && *follow) {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("还没有 %s 的日志（%s）", *component, path)
		}
		return err
	}
	for _, l := range lines {
		fmt.Println(l)
	}
	if !*follow {
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return logrotate.Follow(ctx, path, 0, func(l string) { fmt.Println(l) })
}

// rollbackSkipDirs are the directories under the state root a rollback
// backup must not copy: the user's own files (BG213-01) and the D68 snapshots,
// which statefile keeps and rotates itself (BG226-02).
func rollbackSkipDirs() []string {
	var out []string
	for _, dir := range []func() (string, error){paths.UploadsDir, paths.BrowserDownloadsRoot} {
		if d, err := dir(); err == nil {
			out = append(out, d)
		}
	}
	if d, err := statefile.DefaultDirs(); err == nil {
		out = append(out,
			d.BackupRoot(),
			filepath.Join(d.State, "app-updates"),
			filepath.Join(d.State, "hostmetrics"),
			filepath.Join(d.State, "deleted-workspaces"),
			filepath.Join(d.Config, "gateway", "tailcat"),
		)
	}
	return out
}

func rollbackShallowDirs(stateRoot string) map[string][]string {
	if stateRoot == "" {
		return nil
	}
	return map[string][]string{
		filepath.Join(stateRoot, "tasks"): {"meta.json", "review.json"},
	}
}

func rollbackSkipFile(rel, base string) bool {
	if base == "lock" || strings.HasSuffix(base, ".lock") {
		return true
	}
	if strings.HasPrefix(rel, "state/sessions/") {
		if strings.HasSuffix(base, ".jsonl") || strings.HasSuffix(base, ".log") || strings.Contains(base, ".jsonl.") {
			return true
		}
	}
	return false
}
