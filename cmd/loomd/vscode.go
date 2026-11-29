package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"time"

	"loom/internal/vscode"
)

func vscodeReleaseName() string { return "openvscode-server " + vscode.Version }

func vscodeHelpText() string {
	install := "argo vscode install [--progress]   download/verify the pinned Linux release and install\n  argo vscode install --tarball PATH   install a local Linux release archive (offline only)"
	return `argo vscode — Argo's own ` + vscodeReleaseName() + `

Usage:
  ` + install + `
  argo vscode status [--json]          installed? running?
  argo vscode stop                     stop VS Code (argo starts it again on demand)
`
}

// VscodeMain runs `loomd vscode <args>`.
func VscodeMain(args []string) error {
	if runtime.GOOS == "darwin" {
		return usageError(errors.New("本地模式不提供 VS Code 编辑器（D39）；远程模式会自动安装"))
	}
	if len(args) == 0 {
		fmt.Print(vscodeHelpText())
		return usageError(errors.New("缺少子命令；运行 argo vscode --help"))
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Print(vscodeHelpText())
		return nil
	case "install":
		return vscodeInstallCommand(args[1:], os.Stdout)
	case "status":
		f := flag.NewFlagSet("argo vscode status", flag.ContinueOnError)
		asJSON := f.Bool("json", false, "machine-readable output")
		if err := parseCommand(f, args[1:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return usageError(errors.New("usage: argo vscode status [--json]"))
		}
		l, err := vscode.DefaultLayout()
		if err != nil {
			return err
		}
		st := vscode.GetStatus(l)
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(st)
		}
		if st.Installed {
			fmt.Println("已安装：", st.Install)
		} else {
			fmt.Println("未安装：", st.Install)
		}
		switch {
		case st.Running && st.ServerUp:
			fmt.Printf("运行中：pid %d，socket %s\n", st.PID, st.Socket)
		case st.Running:
			fmt.Printf("启动中：pid %d\n", st.PID)
		default:
			fmt.Println("未运行（Argo 在第一次打开 /vscode/ 时启动）")
		}
		return nil
	case "stop":
		if len(args) != 1 {
			return usageError(errors.New("usage: argo vscode stop"))
		}
		l, err := vscode.DefaultLayout()
		if err != nil {
			return err
		}
		return vscode.StopServer(l, 15*time.Second)
	case "_supervise":
		l, err := vscode.DefaultLayout()
		if err != nil {
			return err
		}
		if err := vscode.Supervise(l); err != nil && !errors.Is(err, vscode.ErrSupervisorRunning) {
			return err
		}
		return nil
	}
	return usageError(fmt.Errorf("unknown command argo vscode %s; run argo vscode --help", args[0]))
}
