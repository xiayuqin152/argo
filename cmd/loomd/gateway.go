package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/auth"
	"loom/internal/binname"
	"loom/internal/control"
	"loom/internal/gateway"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/server"
)

// startGateway starts the TLS gateway of `loomd serve` (docs/api.md v1.14)
// in front of the API on 127.0.0.1:port and registers its control methods.
func startGateway(ctl *control.Server, port int, token string) (*gateway.Gateway, error) {
	listen, err := gateway.ListenAddress()
	if err != nil {
		return nil, err
	}
	dir, err := gateway.Dir()
	if err != nil {
		return nil, err
	}
	g, err := gateway.New(gateway.Options{
		Listen:  listen,
		Dir:     dir,
		API:     fmt.Sprintf("127.0.0.1:%d", port),
		Token:   token,
		Version: server.Version,
		Commit:  server.Commit,
		Build:   server.Build,
		PTYD:    ptyd.Version,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		return nil, err
	}
	if err := g.Start(); err != nil {
		return nil, err
	}
	g.Register(ctl)
	return g, nil
}

// ensureServe starts `loomd serve --daemon` with the defaults when no serve
// holds the PID lock. An existing serve may still be starting.
func ensureServe() error {
	// Pin the state home before the PID check, including on the reuse path.
	o, err := parseServe(nil)
	if err != nil {
		return err
	}
	if running, err := serveRunning(); err != nil || running {
		return err
	}
	token, err := auth.LoadToken(o.tokenFile)
	if err != nil {
		return err
	}
	return startDaemon(o, token)
}

type controlCall func(context.Context, string, any, any) error

func waitForPairControl(ctx context.Context, call controlCall, method string, params, out any) error {
	started := time.Now()
	for {
		err := call(ctx, method, params, out)
		// The PID lock is held before the control socket is bound. A failed
		// Unix dial can be retried without replaying a pairing request.
		var op *net.OpError
		if !errors.As(err, &op) || op.Op != "dial" || op.Net != "unix" ||
			(!errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED)) {
			return err
		}
		running, lockErr := serveRunning()
		if lockErr != nil {
			return lockErr
		}
		if !running {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("等待 argo serve 配对就绪：%w", ctx.Err())
		case <-time.After(startupPollInterval(time.Since(started))):
		}
	}
}

func pairCommand(args []string) error {
	return pairWithControl(args, control.Call)
}

// Validate before setup installs anything or pair starts a daemon.
func pairTransportFlag(f *flag.FlagSet) *string {
	transport := "direct"
	f.Func("transport", "gateway transport: direct or tailcat", func(value string) error {
		if value != "direct" && value != "tailcat" {
			return errors.New("transport must be direct or tailcat")
		}
		transport = value
		return nil
	})
	return &transport
}

func pairWithControl(args []string, call controlCall) error {
	f := flag.NewFlagSet("argo pair", flag.ContinueOnError)
	host := f.String("host", "", "address the Mac should dial (default: this machine's address on its default route)")
	transport := pairTransportFlag(f)
	noQR := f.Bool("no-qr", false, "do not print the QR code")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return usageError(errors.New("usage: argo pair [--transport direct|tailcat] [--host ADDR] [--no-qr]"))
	}
	if err := requireOperatorCLI("argo pair", false, "生成远程配对码或 Tailcat 凭据属于高权限安全操作，仅允许用户交互终端直接执行"); err != nil {
		return err
	}
	if err := ensureServe(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	wait := func(ctx context.Context, method string, params, out any) error {
		return waitForPairControl(ctx, call, method, params, out)
	}
	if *transport == "tailcat" {
		if err := tailcatCall(ctx, wait, "enable", nil); err != nil {
			return err
		}
	}
	var info gateway.PairInfo
	if err := wait(ctx, "gateway.pair", map[string]string{"host": *host}, &info); err != nil {
		return err
	}
	if *transport == "tailcat" {
		code, err := tailcatCode(ctx, call, info)
		if err != nil {
			return err
		}
		info.Code = code
		fmt.Println("Tailcat 配对码含连接凭据，请仅交给自己的 Argo，不要转发。")
	}
	if !*noQR {
		if q, err := gateway.EncodeQR(info.Code, -1); err == nil {
			fmt.Print(q.Terminal())
		}
	}
	fmt.Printf("配对码（在 Argo「添加远程」里粘贴或扫上面的二维码；%s 前有效，只能用一次）：\n%s\n",
		info.Expires.Local().Format("15:04:05"), info.Code)
	fmt.Printf("远程 %s:%d，证书指纹 %s\n", info.Host, info.Port, info.Fingerprint)
	return nil
}

const devicesUsage = "argo devices list | argo devices revoke <id>"

func devicesCommand(args []string) error {
	if serviceHelpRequested(args, "list", "revoke") {
		return printServiceHelp(os.Stdout, devicesUsage, "List paired Macs or revoke a device's access by ID.")
	}
	listing := len(args) == 1 && args[0] == "list"
	if !listing && (len(args) != 2 || args[0] != "revoke") {
		return usageError(errors.New("usage: " + devicesUsage))
	}
	if !listing {
		if err := requireOperatorCLI("argo devices revoke", false, "撤销已配对设备属于破坏性安全操作，仅允许用户交互终端直接执行"); err != nil {
			return err
		}
	}
	running, err := serveRunning()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if listing {
		var list []gateway.DeviceView
		if running {
			if err := control.Call(ctx, "gateway.devices", nil, &list); err != nil {
				return err
			}
		} else {
			dir, err := gateway.Dir()
			if err != nil {
				return err
			}
			devs, err := gateway.OpenDevices(dir).List()
			if err != nil {
				return err
			}
			for _, d := range devs {
				list = append(list, gateway.DeviceView{Device: d})
			}
		}
		if len(list) == 0 {
			fmt.Println("还没有配对的设备；在远程上执行 argo pair")
			return nil
		}
		for _, d := range list {
			seen := "从未连接"
			if !d.LastSeen.IsZero() {
				seen = "上次连接 " + d.LastSeen.Local().Format("2006-01-02 15:04")
			}
			if d.Connected {
				seen = "已连接"
			}
			fmt.Printf("%s  %s  配对于 %s  %s\n", d.ID, d.Name, d.Created.Local().Format("2006-01-02 15:04"), seen)
		}
	} else {
		id := args[1]
		if running {
			// serve also ends the device's open streams.
			if err := control.Call(ctx, "gateway.revoke", map[string]string{"id": id}, nil); err != nil {
				return err
			}
		} else {
			dir, err := gateway.Dir()
			if err != nil {
				return err
			}
			if err := gateway.OpenDevices(dir).Revoke(id); err != nil {
				return err
			}
		}
		fmt.Printf("已撤销设备 %s\n", id)
	}
	return nil
}

// New installs use a systemd user unit when the user manager runs at boot
// (lingering enabled), otherwise a crontab @reboot line. A user unit without
// lingering would only start at login, which is not "after a reboot".
//
// Argo 1.0.9 named its unit loomd.service and marked its crontab line
// "# loom-autostart". Both are visible in systemctl and crontab -l, so they
// are named after argo now. Only replace entries we recognise as generated.
const (
	unitName         = binname.Name + ".service"
	legacyUnitName   = binname.Legacy + ".service"
	cronMarker       = "# argo-autostart"
	legacyCronMarker = "# loom-autostart"
	legacyUnit       = `[Unit]
Description=Loom daemon (loomd serve)
After=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
KillMode=process
ExecStart=%s serve --daemon

[Install]
WantedBy=default.target
`
)

// Limit ASCII to characters literal in both ExecStart and cron. Even a
// quoted '%' has special meaning. Allow non-ASCII beyond the C1 controls.
var autostartPath = regexp.MustCompile(`^/([-\w/.+ ]|[^\x00-\x9f])+$`)

func quotedAutostartPath(exe string) string {
	// Preserve the path bytes. The shell would take Go's Unicode escapes literally.
	if strings.ContainsFunc(exe, unicode.IsSpace) {
		return `"` + exe + `"`
	}
	return exe
}

func unitFile(name string) (string, error) {
	base, err := paths.ConfigHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "systemd", "user", name), nil
}

func systemdUsable() bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	if exec.Command("systemctl", "--user", "show-environment").Run() != nil {
		return false
	}
	out, err := exec.Command("loginctl", "show-user", strconv.Itoa(os.Getuid()), "-p", "Linger", "--value").Output()
	return err == nil && strings.TrimSpace(string(out)) == "yes"
}

func runQuiet(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s：%v %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// readCrontab returns the user's crontab; "no crontab" is empty.
func readCrontab() (string, error) {
	cmd := exec.Command("crontab", "-l")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if strings.Contains(strings.ToLower(stderr.String()), "no crontab") {
			return "", nil
		}
		return "", fmt.Errorf("crontab -l：%v %s", err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func writeCrontab(content string) error {
	cmd := exec.Command("crontab", "-")
	cmd.Stdin = strings.NewReader(content)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("crontab -：%v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// hasMarker reports a crontab line of ours, under either marker.
func hasMarker(tab string) bool {
	return strings.Contains(tab, cronMarker) || strings.Contains(tab, legacyCronMarker)
}

const autostartUsage = "argo autostart enable|disable"

func autostartCommand(args []string) error {
	if serviceHelpRequested(args, "enable", "disable") {
		return printServiceHelp(os.Stdout, autostartUsage, "Manage startup at reboot using a systemd user unit with lingering or a crontab @reboot entry.")
	}
	if len(args) != 1 || (args[0] != "enable" && args[0] != "disable") {
		return usageError(errors.New("usage: " + autostartUsage))
	}
	if err := requireOperatorCLI("argo autostart "+args[0], false, "管理开机自启属于全局主机操作，仅允许用户交互终端直接执行"); err != nil {
		return err
	}
	if args[0] == "disable" {
		return autostartDisable(os.Stdout)
	}
	return autostartEnable(os.Stdout)
}

func autostartEnable(out io.Writer) error {
	l, err := install.DefaultLayout()
	if err != nil {
		return err
	}
	return configureAutostart(l, out, false)
}

// oneshot + RemainAfterExit: serve --daemon detaches and returns.
// KillMode=process: stopping the unit never kills serve, ptyd or the
// terminals (the main process has already exited).
func autostartUnit(exe string) string {
	return fmt.Sprintf(`[Unit]
Description=Argo daemon (argo serve)
After=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
KillMode=process
ExecStart=%s serve --daemon

[Install]
WantedBy=default.target
`, quotedAutostartPath(exe))
}

func cronLine(exe, marker string) string {
	return fmt.Sprintf("@reboot %s serve --daemon >/dev/null 2>&1 %s", quotedAutostartPath(exe), marker)
}

var errManualAutostart = errors.New("已保留原配置，未新增自启动项。请手动将启动参数和环境迁移到 argo，只保留一个自启动项")

// The complete file must match. Even a default ExecStart can have a
// custom environment or other behaviour in a drop-in.
func generatedUnit(path, want string) (bool, error) {
	if _, err := os.Lstat(path + ".d"); err == nil {
		return false, fmt.Errorf("检测到 %s.d：%w", path, errManualAutostart)
	} else if !os.IsNotExist(err) {
		return false, err
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode().IsRegular() {
		b, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		if string(b) == want {
			return true, nil
		}
	}
	return false, fmt.Errorf("%s 不是标准自启动文件：%w", path, errManualAutostart)
}

// Keep the position of a generated cron job: environment settings in the
// surrounding crontab apply to the lines that follow them.
func migrateCrontab(tab, legacy, exe string, haveUnit bool) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	home = strings.TrimRight(home, "/") + "/"
	expand := strings.NewReplacer("$HOME/", home, "${HOME}/", home, "~/", home)
	old, current := cronLine(legacy, legacyCronMarker), cronLine(exe, cronMarker)
	var next strings.Builder
	written := false
	for line := range strings.Lines(tab) {
		entry := strings.TrimSuffix(line, "\n")
		// Recognise hand-written paths without evaluating the job. Only
		// the original, literal line can match a generated entry.
		command := expand.Replace(entry)
		_, suffix, _ := strings.Cut(command, exe)
		args := strings.Fields(strings.TrimLeft(suffix, `"'`))
		switch {
		case entry == old || entry == current:
			if !haveUnit && !written {
				next.WriteString(current + "\n")
				written = true
			}
		case hasMarker(entry) || strings.Contains(command, legacy) || len(args) > 0 && args[0] == "serve":
			return "", fmt.Errorf("crontab 中有非标准自启动行：%w", errManualAutostart)
		default:
			next.WriteString(line)
		}
	}
	return next.String(), nil
}

// install and the background sweep migrate only. Explicit enable (also
// called by setup) must make the same checks before changing either backend.
func configureAutostart(l install.Layout, out io.Writer, migrateOnly bool) error {
	exe := l.Link
	_, linkErr := install.CheckedExecutable(exe)
	// Explicit enable supports a standalone executable on a fresh machine.
	// Migration needs the installed link, even when run from another binary.
	if linkErr != nil && !migrateOnly {
		if !errors.Is(linkErr, os.ErrNotExist) {
			return linkErr
		}
		var err error
		if exe, err = paths.Executable(); err != nil {
			return err
		}
	}
	if !utf8.ValidString(exe) || !autostartPath.MatchString(exe) {
		linkErr = fmt.Errorf("argo 路径 %q 不是绝对路径或含有不支持的字符，无法写入自启动配置", exe)
		if !migrateOnly {
			return linkErr
		}
	}
	path, err := unitFile(unitName)
	if err != nil {
		return err
	}
	legacy := l.LegacyLink()
	oldPath := filepath.Join(filepath.Dir(path), legacyUnitName)
	old, err := generatedUnit(oldPath, fmt.Sprintf(legacyUnit, quotedAutostartPath(legacy)))
	if err != nil {
		return err
	}
	tab, err := readCrontabIfAny()
	if err != nil {
		return err
	}
	migrating := old || strings.Contains(tab, legacyCronMarker)
	// A renamed unit or an unmarked cron job may still need the old link.
	if migrateOnly && !migrating {
		if _, err := os.Lstat(legacy); os.IsNotExist(err) {
			return nil
		}
	}
	unit := autostartUnit(exe)
	current, err := generatedUnit(path, unit)
	if err != nil {
		return err
	}
	haveUnit := old || current
	next, err := migrateCrontab(tab, legacy, exe, haveUnit)
	if err != nil || (migrateOnly && !migrating) {
		return err
	}
	if migrating && linkErr != nil {
		return fmt.Errorf("无法使用新的安装链接：%w", linkErr)
	}

	// Keep a cron-only installation in place. Never add a fallback job
	// alongside a unit that we cannot safely retire.
	haveCron := hasMarker(tab)
	useUnit := (haveUnit || !haveCron) && systemdUsable()
	switch {
	case useUnit:
		if err := switchUnit(path, unit, current, old); err != nil {
			return err
		}
		fmt.Fprintf(out, "已启用自启动：systemd 用户服务 %s（%s）\n", unitName, path)
		if old {
			if err := os.Remove(oldPath); err != nil {
				return err
			}
			if err := runQuiet("systemctl", "--user", "daemon-reload"); err != nil {
				return err
			}
			fmt.Fprintf(out, "已移除旧的自启动配置 %s\n", legacyUnitName)
		}
	case haveUnit:
		return fmt.Errorf("已有 systemd 用户服务，systemd 不可用或未开启 lingering：%w", errManualAutostart)
	case !haveCron:
		if _, err := exec.LookPath("crontab"); err != nil {
			return errors.New("没有可用的 systemctl --user（需开启 lingering）也没有 crontab，无法设置自启动")
		}
		if tab != "" && !strings.HasSuffix(tab, "\n") {
			next += "\n"
		}
		next += cronLine(exe, cronMarker) + "\n"
	}
	if next != tab {
		if err := writeCrontab(next); err != nil {
			return err
		}
	}
	if !useUnit {
		fmt.Fprintln(out, "已启用自启动：crontab @reboot")
	} else if next != tab {
		fmt.Fprintln(out, "已移除 crontab 里重复的自启动行")
	}
	return nil
}

// Enable the replacement before disabling the old unit, without stopping
// a running serve. Only undo a unit we created in this attempt.
func switchUnit(path, unit string, current, old bool) (err error) {
	enableAttempted := false
	if !current {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		f, createErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if createErr != nil {
			return createErr
		}
		defer func() {
			if err == nil {
				return
			}
			if !enableAttempted {
				if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
					err = errors.Join(err, removeErr)
				}
				return
			}
			_, cleanupErr := removeUnit(unitName, false)
			err = errors.Join(err, cleanupErr)
		}()
		_, writeErr := f.WriteString(unit)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return err
		}
	}
	if err := runQuiet("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	enableAttempted = true
	if err := runQuiet("systemctl", "--user", "enable", unitName); err != nil {
		return err
	}
	if old {
		return runQuiet("systemctl", "--user", "disable", legacyUnitName)
	}
	return nil
}

// removeUnit disables and deletes one user unit. Only an explicit disable
// stops it. Migrating a legacy unit must leave a foreground serve running.
func removeUnit(name string, stop bool) (bool, error) {
	path, err := unitFile(name)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	_, lookupErr := exec.LookPath("systemctl")
	if lookupErr == nil {
		if stop {
			if err := runQuiet("systemctl", "--user", "stop", name); err != nil {
				return false, err
			}
		}
		if err := runQuiet("systemctl", "--user", "disable", name); err != nil {
			return false, err
		}
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	if lookupErr == nil {
		return true, runQuiet("systemctl", "--user", "daemon-reload")
	}
	return true, nil
}

func autostartDisable(out io.Writer) error {
	removed := false
	for _, name := range []string{unitName, legacyUnitName} {
		gone, err := removeUnit(name, true)
		if err != nil {
			return err
		}
		removed = removed || gone
	}
	tab, err := readCrontabIfAny()
	if err != nil {
		return err
	}
	var keep strings.Builder
	for line := range strings.Lines(tab) {
		entry := strings.TrimSuffix(line, "\n")
		if !strings.HasSuffix(entry, cronMarker) && !strings.HasSuffix(entry, legacyCronMarker) {
			keep.WriteString(line)
		}
	}
	if keep.Len() != len(tab) {
		if err := writeCrontab(keep.String()); err != nil {
			return err
		}
		removed = true
	}
	if removed {
		fmt.Fprintln(out, "已关闭自启动")
	} else {
		fmt.Fprintln(out, "没有启用自启动")
	}
	return nil
}
