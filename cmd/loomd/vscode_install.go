package main

import (
	"errors"
	"flag"
	"fmt"
	"io"

	"loom/internal/vscode"
)

func vscodeInstallCommand(args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo vscode install", flag.ContinueOnError)
	tarball := f.String("tarball", "", "Linux: local openvscode-server-"+vscode.Version+"-linux-<arch>.tar.gz (offline)")
	progress := f.Bool("progress", false, "print progress lines")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return usageError(errors.New("usage: argo vscode install [--tarball PATH] [--progress]"))
	}
	l, err := vscode.DefaultLayout()
	if err != nil {
		return err
	}
	ctx, cancel := interruptible()
	defer cancel()
	var dir string
	if *tarball != "" {
		dir, err = vscode.Install(l, *tarball)
	} else {
		dir, err = vscode.InstallRelease(ctx, l, "", progressPrinter(*progress, stdout))
	}
	if err != nil {
		return err
	}
	if _, err := vscode.EnsureLocale(ctx, l, progressPrinter(*progress, stdout)); err != nil {
		return fmt.Errorf("安装简体中文语言包：%w", err)
	}
	_, err = fmt.Fprintln(stdout, "ok", dir)
	return err
}
