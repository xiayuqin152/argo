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
)

func init() {
	featureHelp = append(featureHelp, func() string {
		return "  argo setup [--proxy URL] [--transport direct|tailcat] [--host ADDR]\n" +
			"             [--rg-tarball PATH] [--confirm-terminals CODE]\n" +
			"                       install Argo, autostart and print a pairing QR (background rg install on Linux)\n"
	})
}

func setupCommand(args []string, stdin io.Reader, stdout io.Writer) error {
	f := flag.NewFlagSet("argo setup", flag.ContinueOnError)
	f.SetOutput(stdout)
	proxy := f.String("proxy", "", "save this proxy for downloads and the browser (http://, https://, socks5:// or socks5h://)")
	rgTarball := f.String("rg-tarball", "", rgTarballHelp)
	transport := pairTransportFlag(f)
	host := f.String("host", "", "gateway address printed in the pairing code")
	confirm := f.String("confirm-terminals", "", "confirmation code from a refused setup: strand exactly the terminals it listed")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo setup [--proxy URL] [--transport direct|tailcat] [--host ADDR] [--rg-tarball PATH] [--confirm-terminals CODE]"))
	}
	if err := requireOperatorCLI("argo setup", false, "初始化安装与全局代理配置属于 write-global，仅允许用户交互终端直接执行（修改网络代理请改用 argo-cli settings set network 提交用户审批）"); err != nil {
		return err
	}
	if *rgTarball != "" {
		if _, err := rgdist.For(runtime.GOARCH); err != nil {
			return fmt.Errorf("安装 rg：%w", err)
		}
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
	if err := setupDependencies(ctx, stdout, *rgTarball); err != nil {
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

// Only explicit tarballs are installed synchronously. Missing rg never delays pairing.
func setupDependencies(ctx context.Context, stdout io.Writer, rgTarball string) error {
	if rgTarball == "" {
		if rg := server.FindRG(); rg != "" {
			fmt.Fprintln(stdout, "rg 已安装：", rg)
			return nil
		}
		if _, err := rgdist.For(runtime.GOARCH); err != nil {
			fmt.Fprintln(stdout, "未找到 rg，不影响配对。"+err.Error())
		} else {
			fmt.Fprintln(stdout, "rg 由 Argo 在后台下载安装，不影响配对。没有外网时可用 --rg-tarball 离线安装。")
		}
		return nil
	}
	installed, err := rgdist.Install(ctx, rgdist.Options{Tarball: rgTarball})
	if err != nil {
		return fmt.Errorf("安装 rg：%w", err)
	}
	fmt.Fprintln(stdout, "rg 已安装：", installed)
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
