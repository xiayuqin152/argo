// Package vscode embeds Loom's own openvscode-server: installing the pinned
// release, keeping it running behind a private unix socket, proxying
// /vscode/** to it, generating the URL that opens a context, and the
// loom-bridge hub that links VS Code windows with the Loom page.
//
// Nothing here touches Orca or its openvscode-server: every path below is
// Loom's own (~/.local/share/loom/vscode*, ~/.local/state/loom/vscode).
package vscode

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"loom/internal/paths"
	"loom/internal/ptyd"
)

// Version is the pinned openvscode-server release used by Linux remote hosts.
const Version = "v1.109.5"

// releases maps the sha256 of each pinned tarball to its architecture.
var releases = map[string]string{
	"b433bf4f0227321a7014d8460d10a8f958adc0f45aa79bd889e84e65e8f88363": "x64",
	"36d9c14036489b63de84ebace837fcacf7e60e669a0dc715802c5443684ea4dc": "arm64",
}

// Layout names every file and directory Loom's VS Code uses.
type Layout struct {
	Arch    string // Linux openvscode release naming: x64 or arm64
	Root    string // ~/.local/share/loom/vscode (installs live here)
	Install string // platform install directory

	Data       string // ~/.local/share/loom/vscode-data
	ServerData string // Data/server
	UserData   string // Data/user
	Extensions string // Data/extensions

	State         string // ~/.local/state/loom/vscode (0700)
	ServerSocket  string // short private socket (openvscode-server listens)
	BridgeSocket  string // short private socket (loomd listens, loom-bridge connects)
	PTYDSocket    string // short private ptyd socket for loom-bridge
	ControlSocket string // short private control socket for loom-bridge
	PIDFile       string // State/vscode.pid (held by the supervisor)
	LogFile       string // State/vscode.log
	Workspaces    string // State/workspaces (.code-workspace files and index.json)
}

// arch maps GOARCH to the release naming.
func arch() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "x64", nil
	case "arm64":
		return "arm64", nil
	}
	return "", fmt.Errorf("不支持的架构 %s（只支持 x86_64 和 aarch64）", runtime.GOARCH)
}

// dataHome is $XDG_DATA_HOME (default ~/.local/share).
func dataHome() (string, error) {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "share")
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("XDG_DATA_HOME must be an absolute path")
	}
	return base, nil
}

// DefaultLayout resolves the layout from HOME and the XDG variables. It
// creates nothing.
func DefaultLayout() (Layout, error) {
	if runtime.GOOS == "darwin" {
		return Layout{}, errors.New("本地模式不提供 VS Code 编辑器（D39）")
	}
	a, err := arch()
	if err != nil {
		return Layout{}, err
	}
	data, err := dataHome()
	if err != nil {
		return Layout{}, err
	}
	stateRoot, err := paths.StateDir()
	if err != nil {
		return Layout{}, err
	}
	l := Layout{Arch: a}
	l.Root = filepath.Join(data, "loom", "vscode")
	l.Install = filepath.Join(l.Root, "openvscode-server-"+Version+"-linux-"+a)
	l.Data = filepath.Join(data, "loom", "vscode-data")
	l.ServerData = filepath.Join(l.Data, "server")
	l.UserData = filepath.Join(l.Data, "user")
	l.Extensions = filepath.Join(l.Data, "extensions")
	l.State = filepath.Join(stateRoot, "vscode")
	if l.ServerSocket, err = paths.ResolveSocketPath(filepath.Join(l.State, "server.sock")); err != nil {
		return Layout{}, err
	}
	if l.BridgeSocket, err = paths.ResolveSocketPath(filepath.Join(l.State, "bridge.sock")); err != nil {
		return Layout{}, err
	}
	stateRoot = filepath.Dir(l.State)
	if l.PTYDSocket, err = paths.ResolveSocketPath(filepath.Join(stateRoot, ptyd.SocketName)); err != nil {
		return Layout{}, err
	}
	if l.ControlSocket, err = paths.ResolveSocketPath(filepath.Join(stateRoot, "control.sock")); err != nil {
		return Layout{}, err
	}
	l.PIDFile = filepath.Join(l.State, "vscode.pid")
	l.LogFile = filepath.Join(l.State, "vscode.log")
	l.Workspaces = filepath.Join(l.State, "workspaces")
	return l, nil
}

// Binary is the executable used to launch the server.
func (l Layout) Binary() string {
	return filepath.Join(l.Install, "bin", "openvscode-server")
}

// Node is the bundled Node executable.
func (l Layout) Node() string { return filepath.Join(l.Install, "node") }

// Entry is the argv entry passed to Node.
func (l Layout) Entry() string { return filepath.Join(l.Install, "out", "server-main.js") }

// Installed reports whether the complete pinned release is installed.
func (l Layout) Installed() bool {
	for _, f := range []string{l.Binary(), l.Node()} {
		info, err := os.Stat(f)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0100 == 0 {
			return false
		}
	}
	_, err := os.Stat(l.Entry())
	return err == nil
}

// Ready reports whether the payload may be started. Linux has no imported
// marker; the complete pinned payload is the readiness boundary.
func (l Layout) Ready() bool { return l.Installed() }

// ServerName is the user-facing release name.
func (l Layout) ServerName() string { return "openvscode-server " + Version }

// InstallHint is the explicit install command.
func (l Layout) InstallHint() string { return "argo vscode install" }

// prepareState creates the private state directories.
func (l Layout) prepareState() error {
	if err := paths.PrivateDir(filepath.Dir(l.State)); err != nil {
		return err
	}
	if err := paths.PrivateDir(l.State); err != nil {
		return err
	}
	if err := paths.PrivateDir(l.Workspaces); err != nil {
		return err
	}
	for _, original := range []string{
		filepath.Join(l.State, "server.sock"),
		filepath.Join(l.State, "bridge.sock"),
		filepath.Join(filepath.Dir(l.State), ptyd.SocketName),
		filepath.Join(filepath.Dir(l.State), "control.sock"),
	} {
		if _, err := paths.EnsureSocketPath(original); err != nil {
			return err
		}
	}
	return nil
}

// prepareData creates the private VS Code data directories.
func (l Layout) prepareData() error {
	for _, d := range []string{l.Data, l.ServerData, l.UserData, l.Extensions} {
		if err := paths.PrivateDir(d); err != nil {
			return err
		}
	}
	return nil
}
