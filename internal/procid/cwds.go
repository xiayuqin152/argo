package procid

import (
	"fmt"
	"strconv"
	"strings"
)

// parseLsofCwds reads lsof -Fpn records: a p<pid> line starts a process and
// the n<path> line after it is that process's cwd. It never invents a value
// for a record it cannot parse; a caller that stopped reading early must trim
// the trailing partial line before calling this.
func parseLsofCwds(data []byte) map[int]string {
	out := map[int]string{}
	pid := 0
	for _, line := range strings.Split(string(data), "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			if v, err := strconv.Atoi(line[1:]); err == nil && v > 0 {
				pid = v
			} else {
				pid = 0
			}
		case 'n':
			if pid > 0 {
				out[pid] = line[1:]
			}
		}
	}
	return out
}

// mergeCwds applies one lsof listing to a sysctl snapshot. A cwd is accepted
// only when the process's start identity still matches the one read before
// the listing, so a reused pid cannot inherit another process's directory. A
// partial listing (cwdErr non-nil, or a process the listing did not name)
// keeps every cwd it did return and reports the rest as unknown; callers must
// treat the error as unknown, never as "no occupants".
func mergeCwds(snap *Snapshot, cwds map[int]string, startOf func(int) string, cwdErr error) error {
	if snap.Cwds == nil {
		snap.Cwds = map[int]string{}
	}
	var missing error
	for i := range snap.Processes {
		p := &snap.Processes[i]
		if startOf(p.PID) != p.Start {
			continue
		}
		cwd, ok := cwds[p.PID]
		if !ok {
			if missing == nil {
				missing = fmt.Errorf("无法读取进程 %d 的工作目录", p.PID)
			}
			continue
		}
		snap.Cwds[p.PID] = cwd
	}
	if cwdErr != nil {
		return cwdErr
	}
	return missing
}
