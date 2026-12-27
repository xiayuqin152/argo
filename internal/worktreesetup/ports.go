package worktreesetup

import (
	"fmt"
	"net"
	"strings"
)

// segmentFree reports whether every port of [start, start+SegmentSize) can be
// bound on loopback right now. A listener that another program already holds
// makes the whole segment unusable, so a worktree never shares a port with a
// running service.
func segmentFree(start int) bool {
	if start < 1 || start+SegmentSize-1 > 65535 {
		return false
	}
	for p := start; p < start+SegmentSize; p++ {
		if !portFree(p) {
			return false
		}
	}
	return true
}

func portFree(port int) bool {
	return portFreeWith(port, bindFree)
}

func portFreeWith(port int, free func(network, addr string) bool) bool {
	// Binding wildcard addresses catches listeners on every interface, while
	// explicit loopback probes are required alongside them: on macOS/BSD, Go's
	// net.Listen sets SO_REUSEADDR, allowing wildcard binds to succeed
	// alongside active 127.0.0.1 or [::1] listeners. IPv6 may be disabled; a
	// failure there is not evidence that the port is taken.
	if !free("tcp4", fmt.Sprintf("0.0.0.0:%d", port)) {
		return false
	}
	if !free("tcp4", fmt.Sprintf("127.0.0.1:%d", port)) {
		return false
	}
	if !free("tcp6", fmt.Sprintf("[::]:%d", port)) {
		if !free("tcp6", "[::]:0") {
			return true
		}
		return false
	}
	if !free("tcp6", fmt.Sprintf("[::1]:%d", port)) {
		if !free("tcp6", "[::1]:0") {
			return true
		}
		return false
	}
	return true
}

func bindFree(network, addr string) bool {
	l, err := net.Listen(network, addr)
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

func portInSegment(port, start int) bool {
	return start > 0 && port >= start && port < start+SegmentSize
}

// SegmentOf reports the allocation owning port, if any.
func SegmentOf(port int) (Status, bool) {
	allocs, err := ListAllocations()
	if err != nil {
		return Status{}, false
	}
	for _, a := range allocs {
		if portInSegment(port, a.Port) {
			return a, true
		}
	}
	return Status{}, false
}

// allocateLocked picks the first free segment not already assigned. f is
// locked by the caller.
func allocateLocked(f *file) (int, error) {
	base := portBaseOf(*f)
	alignedStarts := make(map[int]bool, len(f.Allocations))
	var unaligned []int
	for _, a := range f.Allocations {
		if a.Port <= 0 {
			continue
		}
		if a.Port >= base && (a.Port-base)%SegmentSize == 0 {
			alignedStarts[a.Port] = true
		} else {
			unaligned = append(unaligned, a.Port)
		}
	}
	for start := base; start+SegmentSize-1 <= 65535; start += SegmentSize {
		if alignedStarts[start] {
			continue
		}
		taken := false
		for _, u := range unaligned {
			if u < start+SegmentSize && start < u+SegmentSize {
				taken = true
				break
			}
		}
		if taken {
			continue
		}
		if segmentFree(start) {
			return start, nil
		}
	}
	return 0, fmt.Errorf("从 %d 起找不到可用的 %d 个连续端口", base, SegmentSize)
}

// EnvForDir returns the ARGO_* environment entries for the Argo worktree
// containing dir. Nothing is returned outside an Argo worktree.
func EnvForDir(dir string) []string {
	c, err := Resolve(dir)
	if err != nil || !c.Worktree {
		return nil
	}
	return c.Env()
}

// Env returns the ARGO_* environment entries for an already resolved checkout.
func (c Checkout) Env() []string {
	if !c.Worktree {
		return nil
	}
	status := c.summary()
	if status.State == StateNone || status.Port == 0 {
		return nil
	}
	return envFor(status, c.Path)
}

func envFor(s Status, worktree string) []string {
	return []string{
		fmt.Sprintf("ARGO_PORT=%d", s.Port),
		"ARGO_PORT_RANGE=" + s.PortRange,
		"ARGO_ROOT_PATH=" + s.Repo,
		"ARGO_WORKTREE_PATH=" + worktree,
	}
}

// ParseEnvEntries is a small helper for tests and the CLI: it turns the
// KEY=VALUE list into a map.
func ParseEnvEntries(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok {
			out[k] = v
		}
	}
	return out
}

// withoutArgoEnv drops inherited ARGO_* entries so the caller's own worktree
// segment is the only one the command sees.
func withoutArgoEnv(env []string) []string {
	out := env[:0]
	for _, e := range env {
		if strings.HasPrefix(e, "ARGO_") {
			continue
		}
		out = append(out, e)
	}
	return out
}
