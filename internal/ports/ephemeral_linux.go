//go:build linux

package ports

import "os"

// ephemeralPlatform reads this network namespace's range; IPv6 uses the same.
func ephemeralPlatform() (int, int, bool) {
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		return 0, 0, false
	}
	return parseRange(string(b))
}
