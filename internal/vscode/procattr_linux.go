//go:build linux

package vscode

import "syscall"

// serverProcAttr puts the editor server in its own process group so the
// supervisor can stop the whole tree, and asks Linux to terminate it if the
// supervisor dies unexpectedly.
func serverProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
}
