package ports

import (
	"net"
	"strconv"
	"strings"
)

// parseLsofName turns "*:8080", "127.0.0.1:8080" or "[::1]:8080" into an
// address and loopback flag. lsof truncates a wildcard host to "*" and does
// not distinguish IPv4 from IPv6 there; both are represented as 0.0.0.0.
func parseLsofName(name string) (int, string, bool, bool) {
	if i := strings.Index(name, "->"); i >= 0 {
		name = name[:i]
	}
	host, portText, err := net.SplitHostPort(name)
	if err != nil {
		i := strings.LastIndex(name, ":")
		if i < 0 {
			return 0, "", false, false
		}
		host, portText = name[:i], name[i+1:]
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port <= 0 || port > 65535 {
		return 0, "", false, false
	}
	if host == "*" || host == "" {
		return port, "0.0.0.0", false, true
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return 0, "", false, false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return port, ip.String(), ip.IsLoopback(), true
}
