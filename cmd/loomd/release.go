package main

// Remote deployment subcommands (api.md v1.4, v1.8, v1.10):
//
//	loomd version [--json]
//	loomd rg install [--tarball PATH] [--progress]
//	loomd rg status
//	loomd install [--link PATH]
//
// --progress prints `progress <done> <total>` lines on stdout (total 0 when
// unknown) for the Mac app's connection page; every installer ends with
// `ok <path>` on success.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"loom/internal/binname"
	"loom/internal/fetch"
	"loom/internal/paths"
	"loom/internal/preflight"
	"loom/internal/rgdist"
	"loom/internal/server"
)

func versionCommand(args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo version", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print {version, commit, ptyd, build} as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo version [--json]"))
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(localTarget())
	}
	_, err := fmt.Fprintln(stdout, binname.Name, server.Version, server.Commit)
	return err
}

// progressPrinter writes machine-readable progress lines when enabled.
func progressPrinter(enabled bool, w io.Writer) fetch.Progress {
	if !enabled {
		return nil
	}
	return func(done, total int64) { fmt.Fprintf(w, "progress %d %d\n", done, total) }
}

func interruptible() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

const rgTarballHelp = "offline ripgrep-" + rgdist.Version + " musl tarball for linux/amd64 or linux/arm64 (on macOS, put rg on PATH)"

func rgCommand(args []string, stdout io.Writer) error {
	usage := usageError(errors.New("usage: argo rg install [--tarball PATH] [--progress] | argo rg status"))
	if len(args) == 0 {
		return usage
	}
	switch args[0] {
	case "status":
		if len(args) != 1 {
			return usage
		}
		if p := server.FindRG(); p != "" {
			_, err := fmt.Fprintln(stdout, "installed", p)
			return err
		}
		_, err := fmt.Fprintln(stdout, "missing")
		return err
	case "install":
		f := flag.NewFlagSet("argo rg install", flag.ContinueOnError)
		tarball := f.String("tarball", "", rgTarballHelp)
		progress := f.Bool("progress", false, "print progress lines")
		if err := parseCommand(f, args[1:]); err != nil {
			return err
		}
		if f.NArg() > 0 {
			return usage
		}
		if err := requireOperatorCLI("argo rg install", false, "安装本地 rg 工具属于 write-global，仅允许用户交互终端直接执行"); err != nil {
			return err
		}
		ctx, cancel := interruptible()
		defer cancel()
		dest, err := rgdist.Install(ctx, rgdist.Options{Tarball: *tarball, Progress: progressPrinter(*progress, stdout)})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, "ok", dest)
		return err
	}
	return usage
}

// installCommand installs this binary into the versioned layout and points
// the link (default ~/.local/bin/argo) at it; `make install` uses it.
func installCommand(args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo install", flag.ContinueOnError)
	link := f.String("link", "", "symlink to switch (default ~/.local/bin/argo)")
	confirm := f.String("confirm-terminals", "", "confirmation code from a refused install: strand exactly the terminals it listed")
	asJSON := f.Bool("json", false, "print install result or preflight refusal as JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return usageError(errors.New("usage: argo install [--link PATH] [--confirm-terminals CODE] [--json]"))
	}
	if err := requireOperatorCLIWithTargets("argo install", false, "安装或切换本地 Argo 二进制属于全局主机操作，仅允许用户交互终端直接执行", *link); err != nil {
		return err
	}
	if err := admitUpgrade(localTarget(), *confirm); err != nil {
		if *asJSON {
			var pe *preflight.Error
			if errors.As(err, &pe) && pe.Code == "ptyd" {
				_ = json.NewEncoder(stdout).Encode(struct {
					OK        bool                 `json:"ok"`
					Code      string               `json:"code"`
					Error     string               `json:"error"`
					Terminals []preflight.Terminal `json:"terminals,omitempty"`
					Confirm   string               `json:"confirm,omitempty"`
				}{
					OK:        false,
					Code:      "ptyd_mismatch",
					Error:     pe.Msg,
					Terminals: pe.Report.Stranded,
					Confirm:   pe.Report.Confirm,
				})
				return err
			}
		}
		return err
	}
	exe, err := paths.Executable()
	if err != nil {
		return err
	}
	l, err := serveLayout(*link)
	if err != nil {
		return err
	}
	dir, err := l.Install(exe, server.Version)
	if err != nil {
		return err
	}
	// stdout stays "ok <dir>" for callers that do not pass --json.
	finishInstall(l, os.Stderr)
	if *asJSON {
		return json.NewEncoder(stdout).Encode(struct {
			OK  bool   `json:"ok"`
			Dir string `json:"dir"`
		}{OK: true, Dir: dir})
	}
	_, err = fmt.Fprintln(stdout, "ok", dir)
	return err
}
