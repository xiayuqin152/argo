// Command loomd is Loom's daemon on the dev machine: workspaces, the code
// index, terminals and agent teams behind a token-guarded loopback API.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/agent/usage"
	"loom/internal/auth"
	"loom/internal/binname"
	"loom/internal/control"
	"loom/internal/diag"
	"loom/internal/extmgr"
	"loom/internal/hostenv"
	"loom/internal/hostres"
	"loom/internal/install"
	"loom/internal/loginenv"
	"loom/internal/logrotate"
	"loom/internal/paths"
	"loom/internal/procsig"
	"loom/internal/ptyd"
)

const help = `argo — Argo's daemon on the dev machine

Usage:
  argo serve [--port 3430] [--daemon] [--local] [--token-file PATH]
              [--link PATH]
                       serve the API and web UI on 127.0.0.1; --daemon runs it
                       in the background and returns once it answers (or at
                       once when it already runs); --local skips the TLS
                       gateway/pairing/Tailcat for standalone Mac use;
                       --link sets the stable argo link used for upgrade
                       rollback (default ~/.local/bin/argo)
  argo stop [--if-local PORT PID START [SUPERVISOR_PID SUPERVISOR_START]]
                       stop serve and its supervisor (terminals keep running in ptyd)
                       --if-local requires the same verified local processes as status --json
  argo logs [-f] [-n 200] [--component argo|ptyd|vscode|supervise]
                       print (and follow) a log across its rotated files
  argo status [--json]
                       show whether argo serve and ptyd run; --json is
                       machine-readable and never prints the token
  argo token [--revoke-sessions]
                       print the access token; --revoke-sessions ends every
                       browser session (pages open with ?t= again)
  argo pair [--transport direct|tailcat] [--host ADDR] [--no-qr]
                       print a one-time code (and QR) for the Mac to pair
                       with the TLS gateway; starts serve when needed
  tailcat enable|disable|status|code   Optional Tailcat gateway transport
  argo devices list | revoke <id>
                       paired Macs
  argo autostart enable|disable
                       start argo after a reboot (systemd user unit or crontab)
  argo task …         background tasks on other CLIs (argo task --help)
  argo upstream status [--days 1|7|30] [--json] | gate [--wait 10m] [--json]
                       passive upstream health and the script admission gate (no model calls)
  argo slot …         machine-wide heavy-work places: run/list (argo slot --help)
  argo sessions external [--json]
                       Claude Code / Codex conversations outside Argo (read-only)
  argo worktree …     list/remove/prune plus init settings and port segments (argo worktree --help)
  argo ledger …       the team run's requirement ledger (argo ledger --help)
  argo digest …       the daily review: print or send (argo digest --help)
  argo browser …      drive the browser in the Argo Mac app (argo browser --help)
  argo ui …           drive the Argo window: open/diff/changed/notify/terminal new/status (argo ui --help)
  argo index def <name> | symbols <query>
                       where a symbol is defined, from Argo's code index (argo index --help)
  argo agent fork [--prompt TEXT] [--cli NAME] [--readonly] [--placement right|down|tab]
                       fork the agent this runs in (LOOM_RUN_ID) into another one with its context
  argo review …       open the review view, answer review comments (argo review --help)
  argo mac …          operate the user's Mac (argo mac --help)
  argo app …          publish a built Mac app zip for in-app update (argo app --help)
  argo device bridge list|enable|disable adb|hdc|usbmux
  argo phone …        the phone on the Mac through adb (argo phone --help)
  argo channel …      port channels to and from the Mac (argo channel --help)
  argo adb install    install the pinned platform-tools
  argo hook           agent hook entry (reads the hook JSON on stdin)
  argo statusline     session statusLine entry: records usage for the run in
                       LOOM_RUN_ID and prints one status line (stdin JSON)
  argo ptyd           the terminal daemon (started by serve on demand)
  argo ptyd restart [--binary PATH] [--confirm-restart CODE]
                       preview a whole terminal-service restart; explicit CODE
                       confirms interruption of all terminals, including new ones
  argo version [--json]
                       print the version; --json prints {"version","commit","ptyd","build"}
                       plus the state versions and ptyd protocols this build reads
  argo update [--check] [--binary PATH] [--json]
                       update Argo on Linux from GitHub or a trusted local executable;
                       --check writes nothing; supervised updates keep terminals running
  argo rg install [--tarball PATH] [--progress] | argo rg status
                       install the pinned ripgrep to ~/.local/bin/rg
  argo uninstall [--dry-run]
                       stop argo and delete Argo's own directories after
                       listing them and asking for "yes" (argo uninstall --help)
  argo install [--link PATH] [--confirm-terminals CODE]
                       install this binary to ~/.local/share/loom/bin/<version>-<sha8>/
                       and switch ~/.local/bin/argo to it (keeps the previous one);
                       refused when it cannot read the state here, and when it would
                       strand live terminals until CODE confirms exactly those

State: ~/.local/state/loom (XDG_STATE_HOME)  Config: ~/.config/loom (XDG_CONFIG_HOME)
`

// featureHelp adds feature modules' lines to the help (cmd/loomd/<feature>.go).
var featureHelp []func() string

func printHelp() {
	fmt.Print(help)
	extLines := extmgr.CLIHelpLines()
	if len(featureHelp) > 0 || len(extLines) > 0 {
		fmt.Println("\nModules:")
		for _, line := range featureHelp {
			fmt.Print(line())
		}
		for _, line := range extLines {
			fmt.Print(line)
		}
	}
}

func main() {
	if providers.TaskGroupAnchorCommand(os.Args[1:]) {
		return
	}
	var err error
	if handled, ownerErr := providers.TaskProcessOwnerCommand(os.Args[1:]); handled {
		if ownerErr != nil {
			fmt.Fprintln(os.Stderr, ownerErr)
			os.Exit(1)
		}
		return
	}
	name := binname.Name
	if filepath.Base(os.Args[0]) == "argo-cli" {
		name = "argo-cli"
		err = argoCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	} else {
		err = run(os.Args[1:])
	}
	if errors.Is(err, flag.ErrHelp) {
		return // the subcommand's FlagSet already printed its help
	}
	if err != nil {
		printCLIError(name, os.Args[1:], err)
		os.Exit(commandExitCode(err)) // 1, or 2/3/124 per the contract in docs/api.md
	}
}

// printCLIError emits one human-readable line by default. With --json a
// machine reader gets an envelope whose data carries the same hint the text
// line shows (e.g. a did-you-mean suggestion), so Agents parse the suggestion
// instead of scraping prose.
func printCLIError(name string, args []string, err error) {
	var ce *control.Error
	if errors.As(err, &ce) && ce.Msg == "" {
		return
	}
	macRun := len(args) >= 2 && args[0] == "mac" && args[1] == "run"
	printLine := func(line string) {
		if macRun {
			printMacRunDiagnostic(line)
			return
		}
		fmt.Fprintln(os.Stderr, line)
	}
	if jsonWanted(args) && errors.As(err, &ce) {
		envelope := map[string]any{"error": ce.Msg, "code": ce.Code}
		if len(ce.Details) > 0 {
			var data any
			if json.Unmarshal(ce.Details, &data) == nil {
				envelope["data"] = data
			}
		}
		if b, mErr := json.Marshal(envelope); mErr == nil {
			if macRun {
				b = macRunErrorJSON(b, ce)
			}
			printLine(string(b))
			return
		}
	}
	printLine(name + ": " + model.OneLine(err.Error()))
}

// jsonWanted reports whether the invocation asked for JSON output. It only
// matches the --json flag itself, never a flag value or a file's contents.
func jsonWanted(args []string) bool {
	for _, a := range args {
		if a == "--json" || a == "--json=true" || a == "--json=1" {
			return true
		}
	}
	return false
}

func run(args []string) error {
	installUpstreamGateClient()
	if len(args) == 0 {
		printHelp()
		return nil
	}
	switch args[0] {
	case "serve", "ptyd", "_agent":
		// The daemons outlive whatever started them (an Orca pane, a Claude
		// or Codex tool call): serve and ptyd drop that launcher's state and
		// any inherited HC_* coordinates before children inherit them. _agent
		// scrubs classic launcher state while preserving HC_TERMINAL_ID,
		// HC_TERMINAL_SOCKET, and HC_SCOPE injected by herdr-core for this pane.
		hostenv.Scrub()
		if args[0] == "serve" || args[0] == "ptyd" {
			hostenv.ScrubDaemonHC()
		}
		// U175: the user's tool directories for this process and all it
		// starts (a systemd or launchd start has PATH=/usr/bin:/bin).
		if args[0] != "ptyd" {
			hostenv.EnsureToolPath()
		}
		if args[0] == "serve" {
			// Links opened by what serve starts go to the Argo window
			// (FT64-02); the stable link outlives this version's directory.
			if err := setBrowser(); err != nil {
				fmt.Fprintln(os.Stderr, "argo: BROWSER 未设置：", err)
			}
		}
	}
	switch args[0] {
	case "cli":
		return argoCLI(args[1:], os.Stdin, os.Stdout, os.Stderr)
	case "-h", "--help", "help":
		printHelp()
		return nil
	case "version", "--version":
		return versionCommand(args[1:], os.Stdout)
	case "update":
		return updateCommand(args[1:], os.Stdout)
	case "rg":
		return rgCommand(args[1:], os.Stdout)
	case "hc":
		return hcCommand(args[1:], os.Stdout)
	case "_fg":
		return fgCommand(args[1:])
	case "install":
		return installCommand(args[1:], os.Stdout)
	case "setup":
		return setupCommand(args[1:], os.Stdin, os.Stdout)
	case "doctor":
		return doctorCommand(args[1:], os.Stdout)
	case "serve":
		return serveCommand(args[1:])
	case "stop":
		if len(args) > 1 {
			return stopIfLocal(args[1:])
		}
		return stopCommand()
	case "status":
		return statusCommand(args[1:])
	case "token":
		return tokenCommand(args[1:])
	case "task":
		return taskCommand(args[1:])
	case "upstream":
		return upstreamCommand(args[1:], os.Stdout, os.Stderr)
	case "sessions":
		return sessionsCommand(args[1:])
	case "worktree":
		return worktreeCommand(args[1:])
	case "slot":
		return slotCommand(args[1:], os.Stdout, os.Stderr)
	case "ledger":
		return ledgerCommand(args[1:])
	case "digest":
		return digestCommand(args[1:])
	case "hook":
		if len(args) != 1 {
			return usageError(errors.New("usage: argo hook"))
		}
		return hookCommand(os.Stdin)
	case "statusline":
		if len(args) != 1 {
			return usageError(errors.New("usage: argo statusline"))
		}
		return usage.Receive(os.Stdin, os.Stdout)
	case "ptyd":
		return ptydCLICommand(args[1:], os.Stdout)
	case "_supervise":
		return superviseCommand(args[1:])
	case "logs":
		return logsCommand(args[1:])
	case "rollbacks":
		return rollbacksCommand(args[1:], os.Stdout)
	case "_agent":
		return agentCommand(args[1:])
	case "_auto":
		return autoManageCommand(args[1:])
	case "_env":
		// The last command of a login-shell snapshot (internal/loginenv).
		return loginenv.Dump(os.Stdout)
	case "agent":
		return agentCLI(args[1:], os.Stdout)
	case "vscode":
		return VscodeMain(args[1:])
	case "ui":
		os.Exit(uiMain(args[1:], os.Stdout, os.Stderr))
	case "terminal":
		return terminalCommand(args[1:])
	case "index":
		return indexCommand(args[1:], os.Stdout, os.Stderr)
	case "browser":
		return browserCommand(args[1:])
	case "review":
		reviewMain(args[1:])
		return nil
	case "pair":
		return pairCommand(args[1:])
	case "tailcat":
		return tailcatCommand(args[1:])
	case "devices":
		return devicesCommand(args[1:])
	case "autostart":
		return autostartCommand(args[1:])
	case "mac":
		return MacMain(args[1:])
	case "device":
		return DeviceMain(args[1:])
	case "phone":
		return PhoneMain(args[1:])
	case "channel":
		return ChannelMain(args[1:])
	case "adb":
		return AdbMain(args[1:])
	case "app":
		return appCommand(args[1:], os.Stdout)
	case "uninstall":
		return uninstallCommand(args[1:], os.Stdin, os.Stdout)
	case "_restart-stack":
		return restartStackCommand(args[1:])
	case "state":
		return stateCommand(args[1:], os.Stdout)
		// Feature packages add their subcommands here (docs/api.md「新包的对接约定」).
	}
	if inst, argv, ok := extmgr.FindCLI(args[0]); ok {
		return extmgr.RunCLI(*inst, argv, args[1:])
	}
	return suggestTopLevelError(args[0])
}

func defaultTokenPath() (string, error) { return paths.State("token") }

func firstNonEmptyStr(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func tokenCommand(args []string) error {
	f := flag.NewFlagSet("argo token", flag.ContinueOnError)
	file := f.String("token-file", "", "token file (default: token in the state directory)")
	revoke := f.Bool("revoke-sessions", false, "end every browser session; pages open with ?t= again")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo token [--token-file FILE] [--revoke-sessions]"))
	}
	path := *file
	if path == "" {
		var err error
		if path, err = defaultTokenPath(); err != nil {
			return err
		}
	}
	token, err := auth.LoadToken(path)
	if err != nil {
		return err
	}
	if *revoke {
		// A running serve sees the rewritten file on its next request.
		s, err := auth.OpenSessions(auth.SessionsFile(path), token)
		if err != nil {
			return err
		}
		n := s.Len()
		if err := s.RevokeAll(); err != nil {
			return err
		}
		fmt.Printf("已结束 %d 个浏览器会话\n", n)
		return nil
	}
	fmt.Println(token)
	return nil
}

func ptydCommand() error {
	socket, err := ptyd.SocketPath()
	if err != nil {
		return err
	}
	s := ptyd.NewServer()
	if err := s.Listen(socket); err != nil {
		if errors.Is(err, ptyd.ErrRunning) {
			return nil
		}
		return err
	}
	// Spawned by serve with ptyd.log as stdout/stderr: rotate it by size.
	if logPath, err := paths.State("ptyd.log"); err == nil {
		if w, err := logrotate.TakeOverIfStderr(logPath, logrotate.Options{}); err != nil {
			return err
		} else if w != nil {
			defer w.Close()
		}
	}
	stopDiag, err := diag.Start(diag.PtydSocket)
	if err != nil {
		return err
	}
	defer stopDiag()
	procsig.Absorb(syscall.SIGHUP, syscall.SIGINT, syscall.SIGPIPE)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	closing := make(chan struct{})
	closed := make(chan struct{})
	go func() {
		<-signals
		close(closing)
		s.Close()
		close(closed)
	}()
	fmt.Fprintf(os.Stderr, "%s ptyd %d listening on %s\n", time.Now().Format(time.RFC3339), os.Getpid(), socket)
	serveErr := s.Serve()
	select {
	case <-closing:
		<-closed
	default:
	}
	return serveErr
}

// hangupGrace is how long an agent gets to leave after the hangup is forwarded
// before it is killed (as ptyd gives a terminal's process group).
const hangupGrace = 3 * time.Second

// wrapperEndReason is what the wrapper itself knows about why its agent
// ended (UD-02). A hangup comes first: the CLI's own exit after it (Codex
// exits 0, a crash handler aborts with 134) is a consequence. ptyd going away
// closes the PTY master, which hangs the terminal up for good, and reparents
// this wrapper; ptyd's own kill (a closed tab, ptyd's shutdown) leaves both,
// and serve, which asked for the kill or saw ptyd go, names the cause. A
// SIGKILL nobody here sent while the host is short of memory (mem, read
// right then) is most likely the OOM killer's (FT47-04).
func wrapperEndReason(hungUp, ptydGone bool, signal int, mem *model.EndMemory) string {
	switch {
	case hungUp && ptydGone:
		return model.EndPTYDRestart
	case hungUp:
		return model.EndHangup
	case signal == int(syscall.SIGKILL) && mem.Pressured():
		return model.EndOOM
	case signal > 0:
		return model.EndSignal(signal)
	}
	return model.EndExit
}

// ttyHungUp reports that fd is a terminal whose master side has closed: the
// kernel then fails its ioctls with EIO.
func ttyHungUp(fd int) bool {
	var pgrp int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp)))
	return errno == syscall.EIO
}

// agentCommand runs an agent CLI inside its terminal and records its
// process and exit in the run's runtime.json, which the team parser reads.
//
//	loomd _agent <run> -- <command> [args…]
func agentCommand(args []string) error {
	run, argv, viewerLaunch, err := parseAgentCommand(args)
	if err != nil {
		return usageError(err)
	}
	m, err := store.Manifest(run)
	if err != nil {
		return err
	}
	rt := model.Runtime{LaunchID: m.LaunchID, PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now().UTC()}
	if err := store.Write(run, "runtime.json", rt); err != nil {
		return err
	}
	terminalID := os.Getenv("LOOM_TERMINAL_ID")
	if m.InPlace && terminalID != "" {
		attachCtx, attachCancel := context.WithTimeout(context.Background(), autoManageCallTimeout)
		_ = control.Call(attachCtx, "terminal.promote.attach", struct {
			Run    string `json:"run"`
			Launch string `json:"launch"`
		}{Run: run, Launch: m.LaunchID}, nil)
		attachCancel()
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Start the direct child in its own process group and promote it onto fd 0
	// as the controlling TTY's foreground process group (stage 1 of two-stage
	// foreground promotion; _fg performs stage 2 for wrapped claude/codex).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// ptyd is long-lived and may have been started with NO_COLOR inherited
	// from loomd's launcher. Preserve HC_TERMINAL_ID, HC_TERMINAL_SOCKET, and
	// HC_SCOPE for this interactive terminal while dropping stray HC_* vars.
	cmd.Env = hostenv.PreserveAgentHC(providers.ColorEnvironment(os.Environ()))
	if m.Profile.Engine == "claude" || m.Profile.Engine == "codex" {
		cmd.Env, err = providers.RunCLIEnvironment(cmd.Env, run)
		if err != nil {
			return err
		}
	}
	// What this launch gave its CLI, as hashes and redacted PATH/proxies, for
	// the session info's environment line (FT64-04). Recorded before prepending
	// the ephemeral fg-bin shim directory so no spurious PATH diff is reported.
	_ = store.WriteCache(run, loginenv.AgentFile, loginenv.AgentRecord{Launch: m.LaunchID, Digest: loginenv.DigestOf(cmd.Env)})
	var runDir string
	cmd.Env, runDir, err = prepareForegroundShim(run, m.Profile.Engine, argv[0], cmd.Env)
	if err != nil {
		return err
	}
	// Pre-write <runDir>/shell-handoff.json before starting CLI so if ptyd is
	// temporarily down when the CLI exits, _agent can still exec the login shell.
	// In-place runs return straight to their already-running parent shell.
	if !m.InPlace {
		writeShellHandoffFallback(run, terminalID)
	}

	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGPIPE)
	defer signal.Stop(signals)
	parent := os.Getppid() // holder/ptyd parent that started this wrapper on the terminal
	nativeStarted := false
	startChild := func() error {
		// Promote atomically before exec when fd 0 is our controlling TTY so
		// a fast child cannot call read(0) as a background pgrp and stop on SIGTTIN.
		if fg, ok := tcgetpgrp(0); ok && fg == syscall.Getpgrp() {
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Foreground: true, Ctty: 0}
		}
		if serr := cmd.Start(); serr != nil {
			return serr
		}
		if !cmd.SysProcAttr.Foreground && isTTY(0) {
			if tcsetpgrp(0, cmd.Process.Pid) == nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGCONT)
			}
		}
		execPath := cmd.Path
		if execPath == "" {
			execPath = argv[0]
		}
		maybePreclaimDirectNativeCLI(runDir, m.Profile.Engine, execPath, cmd.Process.Pid)
		return nil
	}
	signalAgentGroups := func(sig syscall.Signal) {
		if cmd.Process != nil && cmd.Process.Pid > 0 {
			_ = syscall.Kill(-cmd.Process.Pid, sig)
		}
		if fgPGID := readClaimedFGPGID(runDir); fgPGID > 0 && fgPGID != syscall.Getpgrp() && (cmd.Process == nil || fgPGID != cmd.Process.Pid) {
			_ = syscall.Kill(-fgPGID, sig)
		}
	}
	if viewerLaunch {
		ctx, cancel := context.WithTimeout(context.Background(), ptyd.ViewerWaitTimeout)
		ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
		socket, pathErr := ptyd.SocketPath()
		if pathErr != nil {
			err = pathErr
		} else {
			c := &ptyd.Client{Socket: socket}
			fmt.Fprint(os.Stdout, "\r\nArgo：等待终端页面就绪，Codex 尚未启动（可关闭标签取消）。\r\n")
			err = startViewerCLI(ctx, func(ctx context.Context) error {
				return c.WaitViewer(ctx, terminalID, run, m.LaunchID)
			}, startChild, os.Stdout, m.LaunchID)
			if err == nil {
				nativeStarted = true
				if e := c.ViewerStarted(terminalID, run, m.LaunchID, time.Now().UTC()); e != nil {
					fmt.Fprintf(os.Stderr, "\r\nArgo：CLI 已启动，启动确认失败，待发消息仍保留：%v\r\n", e)
				}
			}
		}
		stop()
		cancel()
	} else {
		err = startChild()
		nativeStarted = err == nil
	}
	hungUp, ttyGone := false, false
	if err == nil {
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
	wait:
		for {
			select {
			case err = <-done:
				// A group kill signals the whole terminal at once: the agent can
				// die of it before this loop reads the wrapper's own copy.
				select {
				case sig := <-signals:
					if sig == syscall.SIGHUP && !hungUp {
						hungUp, ttyGone = true, ttyHungUp(0)
					}
				default:
				}
				break wait
			case sig := <-signals:
				switch sig {
				case syscall.SIGTERM:
					signalAgentGroups(syscall.SIGTERM)
				case syscall.SIGHUP:
					if !hungUp {
						hungUp = true
						ttyGone = ttyHungUp(0)
						signalAgentGroups(syscall.SIGHUP)
						signalAgentGroups(syscall.SIGCONT)
						time.AfterFunc(hangupGrace, func() { signalAgentGroups(syscall.SIGKILL) })
					}
				}
			}
		}
	}
	code, killedBy := 0, 0
	if err != nil {
		code = 1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
			if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				killedBy = int(ws.Signal())
				code = 128 + killedBy
				if ws.Signal() == syscall.SIGHUP && !hungUp {
					hungUp, ttyGone = true, ttyHungUp(0)
				}
			}
		} else {
			rt.Error = err.Error()
		}
	}
	now := time.Now().UTC()
	rt.Exited, rt.ExitCode = &now, &code
	if killedBy == int(syscall.SIGKILL) && !hungUp {
		rt.EndMemory = hostres.ReadEndMemory()
	}
	rt.EndReason = wrapperEndReason(hungUp, ttyGone || os.Getppid() != parent, killedBy, rt.EndMemory)
	if err := store.Write(run, "runtime.json", rt); err != nil {
		return err
	}
	if hungUp && syscall.Getpgrp() == os.Getpid() {
		signalAgentGroups(syscall.SIGKILL)
		syscall.Kill(-syscall.Getpgrp(), syscall.SIGKILL)
	}
	if rt.Error != "" {
		fmt.Fprintf(os.Stderr, "\nargo: %s\n", rt.Error)
	}
	// Reclaim foreground process group on fd 0, flush unread TTY input, and
	// clear argo.run/argo.launch on herdr-core before handing off to the shell.
	if !hungUp && isTTY(0) {
		_ = tcsetpgrp(0, syscall.Getpgrp())
		flushTTYInputFD(0)
	}
	if m.InPlace {
		if !hungUp && terminalID != "" {
			clearDone := startClearHCTerminalAgentLabels()
			if socket, sockErr := ptyd.SocketPath(); sockErr == nil {
				_ = (&ptyd.Client{Socket: socket}).DetachAgent(terminalID, run, m.LaunchID)
			}
			if clearDone != nil {
				<-clearDone
			}
		} else {
			clearHCTerminalAgentLabels()
		}
		os.Exit(code)
		return nil
	}
	var handoffErr error
	if !hungUp && terminalID != "" && (!viewerLaunch || nativeStarted) {
		clearDone := startClearHCTerminalAgentLabels()
		var shellArgv, shellEnv []string
		socket, sockErr := ptyd.SocketPath()
		if sockErr == nil {
			shellArgv, shellEnv, handoffErr = (&ptyd.Client{Socket: socket}).ReleaseAgent(terminalID)
		} else {
			handoffErr = sockErr
		}
		if handoffErr != nil && (errors.Is(handoffErr, ptyd.ErrUnavailable) || errors.Is(handoffErr, ptyd.ErrNoAnswer)) {
			if fbArgv, fbEnv, ok := readShellHandoffFallback(run); ok {
				shellArgv, shellEnv, handoffErr = fbArgv, fbEnv, nil
			}
		}
		if clearDone != nil {
			<-clearDone
		}
		if handoffErr == nil && len(shellArgv) > 0 {
			shellEnv = preserveHCIntoEnv(shellEnv)
			fmt.Printf("\r\n\x1b[38;2;130;144;163mAgent 已退出（代码 %d）。已在此终端返回 shell。\x1b[0m\r\n", code)
			signal.Stop(signals)
			signal.Reset(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGPIPE)
			if err := syscall.Exec(shellArgv[0], shellArgv, shellEnv); err != nil {
				fmt.Fprintf(os.Stderr, "\nargo: 续接登录 shell 失败：%v\n", err)
				os.Exit(1)
			}
			return nil // syscall.Exec does not return on success
		}
		fmt.Fprintf(os.Stderr, "\nargo: Agent 退出后续接 shell 失败：%v\n", handoffErr)
	} else {
		clearHCTerminalAgentLabels()
	}
	fmt.Printf("\r\n\x1b[38;2;130;144;163mAgent 已退出（代码 %d）。关闭这个终端标签即可结束。\x1b[0m\r\n", code)
	os.Exit(code)
	return nil
}

// setBrowser points BROWSER at Argo's own opener (hostenv.WriteBrowser),
// which calls back through the stable link.
func setBrowser() error {
	exe, err := paths.Executable()
	if err != nil {
		return err
	}
	dir, err := paths.StateDir()
	if err != nil {
		return err
	}
	path, err := hostenv.WriteBrowser(filepath.Join(dir, "bin"), install.StablePath(exe))
	if err != nil {
		return err
	}
	return os.Setenv("BROWSER", path)
}
