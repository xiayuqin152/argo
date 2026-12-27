package procid

import (
	"errors"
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
	var unreadable []error
	for i := range snap.Processes {
		p := &snap.Processes[i]
		if startOf(p.PID) != p.Start {
			continue
		}
		cwd, ok := cwds[p.PID]
		if !ok {
			unreadable = append(unreadable, &UnreadableProcess{PID: p.PID, Comm: p.Name, Err: errors.New("无法读取工作目录")})
			continue
		}
		snap.Cwds[p.PID] = cwd
	}
	missing := errors.Join(unreadable...)
	if cwdErr != nil {
		return errors.Join(cwdErr, missing)
	}
	return missing
}
