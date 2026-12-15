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
	"loom/internal/vscode"
)

// superviseDir is the supervisor's state: supervisor.pid, upgrade.json,
// events.jsonl.
func superviseDir() (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "supervise"), nil
}

// supervisedBy is the pid of the supervisor that started this serve, read
// from (and removed from) the environment at serve's start, so ptyd and the
// terminals do not inherit it.
func supervisedBy() int {
	v := os.Getenv(supervise.EnvSupervised)
	os.Unsetenv(supervise.EnvSupervised)
	pid, _ := strconv.Atoi(v)
	return pid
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
	link := canonicalLink(v.link)
	if link == "" && home != "" {
		link = filepath.Join(home, ".local", "bin", binname.Name)
	}
	procsig.Absorb(syscall.SIGHUP, syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	pty := &ptyd.Client{Socket: socket}
	serveArgs := []string{"serve", "--port", strconv.Itoa(v.port), "--token-file", v.tokenFile}
	if v.local {
		serveArgs = append(serveArgs, "--local")
	}
	if link != "" {
		serveArgs = append(serveArgs, "--link", link)
	}
	stateRoot, err := paths.StateDir()
	if err != nil {
		return err
	}
	configRoot, err := paths.ConfigDir()
	if err != nil {
		return err
	}
	return supervise.Run(ctx, supervise.Options{
		Backup:         map[string]string{"state": stateRoot, "config": configRoot},
		Skip:           rollbackSkipDirs(),
		Exe:            exe,
		Args:           serveArgs,
		Dir:            home,
		StateDir:       dir,
		Link:           link,
		Log:            log,
		LogOptions:     loomdLog,
		Health:         supervisorHealth(v, token),
		PTYDPing:       pty.Ping,
		Preflight:      handoverPreflight,
		BeforeRollback: rollbackPutBack,
		Report:         supervise.Report,
		Notify:         supervise.Notify,
		UpgradeGrace:   v.upgradeGrace,
	})
}

func supervisorHealth(v superviseFlagValues, token string) func(context.Context, int) error {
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

// upgradeExit hands an upgrade to the supervisor: serve records the new
// binary and exits with ExitUpgrade instead of exec'ing it itself, so a
// binary that does not come up is rolled back.
func upgradeExit(r *restartServe) error {
	if !r.prepared {
		prev := procid.ImagePath(os.Getpid())
		if prev == "" {
			prev, _ = paths.Executable()
		}
		if err := prepareUpgrade(r.exe, prev, r.confirm); err != nil {
			return err
		}
	}
	os.Exit(supervise.ExitUpgrade)
	return nil
}

func prepareUpgrade(exe, prev, confirm string) error {
	dir, err := superviseDir()
	if err != nil {
		return err
	}
	if prev != "" && filepath.Clean(prev) == filepath.Clean(exe) {
		prev = ""
	}
	if err := supervise.WriteUpgrade(dir, supervise.Upgrade{Exe: exe, Previous: prev, At: time.Now().UTC(), Confirm: confirm}); err != nil {
		return fmt.Errorf("记录升级失败：%w", err)
	}
	return nil
}

const logsHelp = `usage: argo logs [-f] [-n 200] [--component argo|ptyd|vscode|supervise]

  argo       argo serve and its supervisor (loomd.log)
  ptyd       the terminal daemon (ptyd.log)
  vscode     the embedded openvscode-server (vscode.log)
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
	case "vscode":
		l, err := vscode.DefaultLayout()
		return l.LogFile, logrotate.Options{}, err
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
	component := f.String("component", binname.Name, "argo, ptyd, vscode or supervise")
	f.Usage = func() { fmt.Fprint(os.Stderr, logsHelp) }
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 || *n < 0 {
		fmt.Fprint(os.Stderr, logsHelp)
		return usageError(errors.New("usage: argo logs [-f] [-n N] [--component argo|ptyd|vscode|supervise]"))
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
		out = append(out, d.BackupRoot())
	}
	return out
}
