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

	"loom/internal/auth"
	"loom/internal/binname"
	"loom/internal/control"
	"loom/internal/gateway"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/server"
	"loom/internal/supervise"
)

// startGateway starts the TLS gateway of `loomd serve` (docs/api.md v1.14)
// in front of the API on 127.0.0.1:port and registers its control methods.
// An upgrade installs through layout (see serveLayout) and restart is called
// (it must not block) with the new binary.
func startGateway(ctl *control.Server, port int, token string, layout install.Layout, restart func(exe, confirm string)) (*gateway.Gateway, error) {
	listen, err := gateway.ListenAddress()
	if err != nil {
		return nil, err
	}
	dir, err := gateway.Dir()
	if err != nil {
		return nil, err
	}
	g, err := gateway.New(gateway.Options{
		Listen:      listen,
		Dir:         dir,
		API:         fmt.Sprintf("127.0.0.1:%d", port),
		Token:       token,
		Version:     server.Version,
		Commit:      server.Commit,
		Build:       server.Build,
		PTYD:        ptyd.Version,
		InstallRoot: layout.Base,
		Link:        layout.Link,
		Restart:     restart,
		Preflight:   admitUpgrade,
		RolledBack: func() []gateway.RolledBack {
			dir, err := superviseDir()
			if err != nil {
				return nil
			}
			var out []gateway.RolledBack
			for _, rb := range supervise.ReadRolledBack(dir) {
				out = append(out, gateway.RolledBack{SHA256: rb.SHA256, Reason: rb.Reason})
			}
			return out
		},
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

// restartServe is returned by serve after an upgrade: serveCommand execs
// the new binary with the same arguments in the same process.
type restartServe struct {
	exe, confirm string
	prepared     bool // local update already wrote upgrade.json before switching Link
}

func (r *restartServe) Error() string { return "restart with " + r.exe }

func execServe(exe string, args []string) error {
	return syscall.Exec(exe, append([]string{exe, "serve"}, args...), os.Environ())
}

// ensureServe starts `loomd serve --daemon` with the defaults when no serve
// holds the PID lock. An existing serve may still be starting.
func ensureServe() error {
	if serveRunning() {
		return nil
	}
	o, err := parseServe(nil)
	if err != nil {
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
			(!errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED)) || !serveRunning() {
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

func devicesCommand(args []string) error {
	usage := usageError(errors.New("usage: argo devices list | argo devices revoke <id>"))
	if len(args) == 0 {
		return usage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return usage
		}
		var list []gateway.DeviceView
		if serveRunning() {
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
		return nil
	case "revoke":
		if len(args) != 2 {
			return usage
		}
		id := args[1]
		if serveRunning() {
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
		return nil
	}
	return usage
}

// Autostart: a systemd user unit when the user manager runs at boot
// (lingering enabled), otherwise a crontab @reboot line. A user unit without
// lingering would only start at login, which is not "after a reboot".
//
// Argo 1.0.9 named its unit loomd.service and marked its crontab line
// "# loom-autostart". Both are visible in systemctl and crontab -l, so they
// are named after argo now; enabling (and so every upgrade that finds the
// old entries, see finishInstall) replaces the old ones.
const (
	unitName         = binname.Name + ".service"
	legacyUnitName   = binname.Legacy + ".service"
	cronMarker       = "# argo-autostart"
	legacyCronMarker = "# loom-autostart"
	safePathPat      = `^[A-Za-z0-9/._+ -]+$`
)

var safePath = regexp.MustCompile(safePathPat)

func autostartExe() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	exe := filepath.Join(home, ".local", "bin", binname.Name) // follows upgrades
	if _, err := os.Stat(exe); err != nil {
		if exe, err = paths.Executable(); err != nil {
			return "", err
		}
	}
	if !safePath.MatchString(exe) {
		return "", fmt.Errorf("argo 路径 %q 含有不支持的字符，无法写入自启动配置", exe)
	}
	return exe, nil
}

func unitPath() (string, error) { return unitFile(unitName) }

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

// withoutMarker drops our crontab lines, under either marker.
func withoutMarker(tab string) string {
	var keep []string
	for _, line := range strings.Split(strings.TrimRight(tab, "\n"), "\n") {
		if line != "" && !strings.HasSuffix(line, cronMarker) && !strings.HasSuffix(line, legacyCronMarker) {
			keep = append(keep, line)
		}
	}
	if len(keep) == 0 {
		return ""
	}
	return strings.Join(keep, "\n") + "\n"
}

func autostartCommand(args []string) error {
	if len(args) != 1 || (args[0] != "enable" && args[0] != "disable") {
		return usageError(errors.New("usage: argo autostart enable|disable"))
	}
	if args[0] == "disable" {
		return autostartDisable(os.Stdout)
	}
	return autostartEnable(os.Stdout)
}

func autostartEnable(out io.Writer) error {
	exe, err := autostartExe()
	if err != nil {
		return err
	}
	// The path allowlist excludes characters that need escaping in either
	// systemd's ExecStart syntax or the shell that cron uses.
	if strings.Contains(exe, " ") {
		exe = strconv.Quote(exe)
	}
	if systemdUsable() {
		path, err := unitPath()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		// oneshot + RemainAfterExit: serve --daemon detaches and returns.
		// KillMode=process: stopping the unit never kills serve, ptyd or
		// the terminals (the main process has already exited).
		unit := fmt.Sprintf(`[Unit]
Description=Argo daemon (argo serve)
After=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
KillMode=process
ExecStart=%s serve --daemon

[Install]
WantedBy=default.target
`, exe)
		if err := os.WriteFile(path, []byte(unit), 0644); err != nil {
			return err
		}
		if err := runQuiet("systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		if err := runQuiet("systemctl", "--user", "enable", unitName); err != nil {
			return err
		}
		fmt.Fprintf(out, "已启用自启动：systemd 用户服务 %s（%s）\n", unitName, path)
		return retireLegacyAutostart(out)
	}
	if _, err := exec.LookPath("crontab"); err != nil {
		return errors.New("没有可用的 systemctl --user（需开启 lingering）也没有 crontab，无法设置自启动")
	}
	tab, err := readCrontab()
	if err != nil {
		return err
	}
	tab = withoutMarker(tab) + fmt.Sprintf("@reboot %s serve --daemon >/dev/null 2>&1 %s\n", exe, cronMarker)
	if err := writeCrontab(tab); err != nil {
		return err
	}
	fmt.Fprintln(out, "已启用自启动：crontab @reboot（systemd 用户服务不可用或未开启 lingering）")
	return retireLegacyAutostart(out)
}

// removeUnit stops, disables and deletes one user unit; false when there was
// no such file. Stopping is safe for this unit (KillMode=process, see above);
// without it systemctl would keep listing the deleted unit as active until
// the next login.
func removeUnit(name string) (bool, error) {
	path, err := unitFile(name)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(path); err != nil {
		return false, nil
	}
	_, haveSystemctl := exec.LookPath("systemctl")
	if haveSystemctl == nil {
		runQuiet("systemctl", "--user", "stop", name)
		runQuiet("systemctl", "--user", "disable", name)
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	if haveSystemctl == nil {
		runQuiet("systemctl", "--user", "daemon-reload")
	}
	return true, nil
}

// dropCrontabLines removes our crontab lines that end with one of markers;
// false when there were none or there is no crontab to look at.
func dropCrontabLines(markers ...string) (bool, error) {
	if _, err := exec.LookPath("crontab"); err != nil {
		return false, nil
	}
	tab, err := readCrontab()
	if err != nil {
		return false, err
	}
	var keep []string
	dropped := false
	for _, line := range strings.Split(strings.TrimRight(tab, "\n"), "\n") {
		drop := false
		for _, m := range markers {
			drop = drop || strings.HasSuffix(line, m)
		}
		if drop {
			dropped = true
		} else if line != "" {
			keep = append(keep, line)
		}
	}
	if !dropped {
		return false, nil
	}
	kept := ""
	if len(keep) > 0 {
		kept = strings.Join(keep, "\n") + "\n"
	}
	return true, writeCrontab(kept)
}

// retireLegacyAutostart removes what Argo 1.0.9 set up under the old name:
// loomd.service and the "# loom-autostart" crontab line. It runs after the
// argo entry is in place, so a failure here never leaves the machine without
// autostart.
func retireLegacyAutostart(out io.Writer) error {
	if removed, err := removeUnit(legacyUnitName); err != nil {
		return err
	} else if removed {
		fmt.Fprintf(out, "已移除旧的自启动服务 %s\n", legacyUnitName)
	}
	if dropped, err := dropCrontabLines(legacyCronMarker); err != nil {
		return err
	} else if dropped {
		fmt.Fprintln(out, "已移除 crontab 里旧的自启动行（"+legacyCronMarker+"）")
	}
	return nil
}

func autostartDisable(out io.Writer) error {
	removed := false
	for _, name := range []string{unitName, legacyUnitName} {
		gone, err := removeUnit(name)
		if err != nil {
			return err
		}
		removed = removed || gone
	}
	dropped, err := dropCrontabLines(cronMarker, legacyCronMarker)
	if err != nil {
		return err
	}
	if removed || dropped {
		fmt.Fprintln(out, "已关闭自启动")
	} else {
		fmt.Fprintln(out, "没有启用自启动")
	}
	return nil
}
