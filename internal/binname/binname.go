// Package binname is the one place that knows what the daemon binary is
// called. It was loomd until Argo 1.0.9 and is argo since: the executable,
// its install link, the process name and the systemd/cron autostart entries
// all use Name. Machines upgraded from 1.0.9 still have Legacy-named files,
// links and processes for a while (an older ptyd keeps its process name until
// its last terminal ends, a running Agent keeps the link path its hooks were
// written with), so code that recognises "our binary" by name accepts both
// through Is, never by comparing with a literal.
package binname

import "path/filepath"

const (
	// Name is the binary, its install link and its autostart unit stem.
	Name = "argo"
	// Legacy is what 1.0.9 and older called the same program. Only migration
	// and recognition code may mention it.
	Legacy = "loomd"
)

// Is reports whether base (a file or process name, no directory) is the
// daemon binary under either name.
func Is(base string) bool { return base == Name || base == Legacy }

// IsPath is Is on the last element of path.
func IsPath(path string) bool { return Is(filepath.Base(path)) }
