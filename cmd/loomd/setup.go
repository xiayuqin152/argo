package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"loom/internal/binname"
	"loom/internal/fetch"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/rgdist"
	"loom/internal/server"
	"loom/internal/vscode"
)

func init() {
	featureHelp = append(featureHelp, func() string {
		return "  argo setup [--proxy URL] [--transport direct|tailcat] [--host ADDR]\n" +
			"             [--rg-tarball PATH] [--vscode-tarball PATH] [--confirm-terminals CODE]\n" +
			"                       install Argo, autostart and print a pairing QR; serve installs rg and VS Code in the background\n"
	})
}

func setupCommand(args []string, stdin io.Reader, stdout io.Writer) error {
	f := flag.NewFlagSet("argo setup", flag.ContinueOnError)
	f.SetOutput(stdout)
	proxy := f.String("proxy", "", "save this proxy for downloads and the browser (http://, https://, socks5:// or socks5h://)")
	rgTarball := f.String("rg-tarball", "", "offline pinned ripgrep tarball")
	vsTarball := f.String("vscode-tarball", "", "offline pinned openvscode-server tarball")
	transport := pairTransportFlag(f)
	host := f.String("host", "", "gateway address printed in the pairing code")
	confirm := f.String("confirm-terminals", "", "confirmation code from a refused setup: strand exactly the terminals it listed")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo setup [--proxy URL] [--transport direct|tailcat] [--host ADDR] [--rg-tarball PATH] [--vscode-tarball PATH] [--confirm-terminals CODE]"))
	}
	if err := admitUpgrade(localTarget(), *confirm); err != nil {
		return err
	}
	ctx, cancel := interruptible()
	defer cancel()
	exe, err := paths.Executable()
	if err != nil {
		return err
	}
	l, err := install.DefaultLayout()
	if err != nil {
		return err
	}
	dir, err := l.Install(exe, server.Version)
	if err != nil {
		return fmt.Errorf("安装 Argo：%w", err)
	}
	fmt.Fprintf(stdout, "argo 已安装：%s → %s\n", l.Link, filepath.Join(dir, binname.Name))
	finishInstall(l, stdout)
	if err := setupProxy(stdout, *proxy); err != nil {
		return err
	}
	if err := setupDependencies(ctx, stdout, *rgTarball, *vsTarball); err != nil {
		return err
	}
	// Run the installed binary, even when ~/.local/bin is not on PATH yet.
	// Reuse the existing autostart and pair commands, including their errors.
	for _, argv := range [][]string{{"autostart", "enable"}, {"pair", "--transport", *transport, "--host", *host}} {
		cmd := exec.CommandContext(ctx, l.Link, argv...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stdout
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("argo %s：%w", strings.Join(argv, " "), err)
		}
	}
	fmt.Fprintln(stdout, "安装完成。可用 argo doctor 生成体检报告。")
	return nil
}

// setupDependencies installs only what the user handed over as a tarball
// (offline machines). Everything else is serve's background installation
// (D37, IN-02): a slow or failing download must not keep setup from printing
// the pairing code, and the editor page shows its progress and a retry.
func setupDependencies(ctx context.Context, stdout io.Writer, rgTarball, vsTarball string) error {
	var later []string
	switch rg := server.FindRG(); {
	case rgTarball != "":
		installed, err := rgdist.Install(ctx, rgdist.Options{Tarball: rgTarball})
		if err != nil {
			return fmt.Errorf("安装 rg：%w", err)
		}
		fmt.Fprintln(stdout, "rg 已安装：", installed)
	case rg != "":
		fmt.Fprintln(stdout, "rg 已安装：", rg)
	case runtime.GOOS == "darwin":
		// Local mode has no background installer for rg (the App imports
		// its bundled tools), so it stays a setup step here.
		installed, err := rgdist.Install(ctx, rgdist.Options{})
		if err != nil {
			return fmt.Errorf("安装 rg：%w", err)
		}
		fmt.Fprintln(stdout, "rg 已安装：", installed)
	default:
		later = append(later, "rg")
	}
	if runtime.GOOS == "darwin" {
		fmt.Fprintln(stdout, "本地模式不安装内置 VS Code 编辑器（D39）")
	} else {
		vs, err := vscode.DefaultLayout()
		if err != nil {
			return err
		}
		switch {
		case vsTarball != "":
			if _, err := vscode.InstallRelease(ctx, vs, vsTarball, nil); err != nil {
				return fmt.Errorf("安装 VS Code：%w", err)
			}
			fmt.Fprintln(stdout, "VS Code 已安装：", vs.Install)
		case vs.Ready():
			fmt.Fprintln(stdout, "VS Code 已安装：", vs.Install)
		default:
			later = append(later, "VS Code")
		}
	}
	if len(later) > 0 {
		fmt.Fprintf(stdout, "%s 由 Argo 在后台下载安装，不影响配对；进度和重试在 Argo 的编辑器页。没有外网时可用 --rg-tarball / --vscode-tarball 离线安装。\n", strings.Join(later, "、"))
	}
	return nil
}

// setupProxy persists an explicitly given proxy and then reports the one that
// downloads and the browser will actually use. Proxies from the environment
// are only reported, never written: they may carry credentials, and autostart
// runs serve without the installing shell's environment.
func setupProxy(stdout io.Writer, proxy string) error {
	if proxy != "" {
		saved, err := saveSetupProxy(proxy)
		if err != nil {
			return fmt.Errorf("保存远程代理：%w", err)
		}
		fmt.Fprintln(stdout, "已保存远程代理：", saved.RedactedProxy())
	}
	_, via, err := fetch.ProxyFunc()
	if err != nil {
		return err
	}
	if via == "直连" {
		fmt.Fprintln(stdout, "远程代理：直连")
	} else {
		fmt.Fprintln(stdout, "远程代理（下载与浏览器出网）：", via)
	}
	return nil
}

func saveSetupProxy(proxy string) (fetch.NetworkSettings, error) {
	return fetch.UpdateNetworkSettings(context.Background(), func(cur fetch.NetworkSettings) (fetch.NetworkSettings, error) {
		cur.Mode, cur.Proxy = fetch.NetworkModeCustom, proxy
		return fetch.NormalizeNetworkSettings(cur)
	})
}
