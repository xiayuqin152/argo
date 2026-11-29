package ports

import (
	"strconv"
	"strings"
)

// Range is the kernel's ephemeral (bind :0) port range, inclusive.
type Range struct {
	Low  int `json:"low"`
	High int `json:"high"`
}

// EphemeralRange reports where the kernel hands out :0 ports, so a caller can
// tell a random test listener from a chosen dev-server port. ok is false when
// the platform does not say.
func EphemeralRange() (Range, bool) {
	low, high, ok := ephemeralPlatform()
	if !ok || low < 1 || high > 65535 || low > high {
		return Range{}, false
	}
	return Range{Low: low, High: high}, true
}

// parseRange reads "low<space or tab>high" as in ip_local_port_range.
func parseRange(s string) (int, int, bool) {
	f := strings.Fields(s)
	if len(f) != 2 {
		return 0, 0, false
	}
	low, err1 := strconv.Atoi(f[0])
	high, err2 := strconv.Atoi(f[1])
	return low, high, err1 == nil && err2 == nil
}
