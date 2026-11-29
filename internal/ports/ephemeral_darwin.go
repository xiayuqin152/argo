//go:build darwin

package ports

import "golang.org/x/sys/unix"

func ephemeralPlatform() (int, int, bool) {
	first, err1 := unix.SysctlUint32("net.inet.ip.portrange.first")
	last, err2 := unix.SysctlUint32("net.inet.ip.portrange.last")
	return int(first), int(last), err1 == nil && err2 == nil
}
