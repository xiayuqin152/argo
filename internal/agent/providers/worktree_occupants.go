package providers

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// OccupantInfo is one external process in a worktree, as the shared scanner
// reports it. It carries no raw error text or credentials.
type OccupantInfo struct {
	PID         int    `json:"pid"`
	Command     string `json:"command"`
	Agent       bool   `json:"agent,omitempty"`
	Engine      string `json:"engine,omitempty"`
	Host        string `json:"host,omitempty"`
	IdleSeconds int64  `json:"idleSeconds,omitempty"`
}

// Text names the process for people.
func (o OccupantInfo) Text() string {
	name := o.Command
	if name == "" {
		name = "进程"
	}
	return fmt.Sprintf("%s（pid %d）", name, o.PID)
}

// OccupantsIn reads the processes inside roots. cmd/loomd injects the shared
// worktrees.OccupantScanner here (worktrees imports providers, so the callback
// is the one-way seam). exclude lists managed task/runner/terminal trees.
// Nil means the process table is unavailable and occupancy is unknown.
var OccupantsIn func(context.Context, []string, []int) (map[string][]OccupantInfo, error)

var (
	// ErrWorktreeInitializing / ErrWorktreeSetupUnknown keep a setup command's
	// checkout.
	ErrWorktreeInitializing = errors.New("工作树正在初始化")
	ErrWorktreeSetupUnknown = errors.New("工作树初始化状态未知")
)

// WorktreeOccupantsError is the explicit-confirmation refusal for outside
// processes. An Agent is always refused; a normal process or an unreadable
// table needs IgnoreOccupants. Force (Git changes / ignored files) alone is
// deliberately not enough.
type WorktreeOccupantsError struct {
	Path    string
	Agents  []OccupantInfo
	Others  []OccupantInfo
	Unknown error
}

func (e *WorktreeOccupantsError) Error() string {
	if len(e.Agents) > 0 {
		return "外部 Agent " + infoText(e.Agents) + " 正在这个工作树里运行，先停止它或换一个工作树再删除"
	}
	if len(e.Others) > 0 {
		return "工作树里有其他进程：" + infoText(e.Others) + "；确认要连同它们一起删除，加 --ignore-occupants"
	}
	if e.Unknown != nil {
		msg := "这次没能读取工作树里的进程，无法判断是否有人正在使用；确认要连同未知占用一起删除，加 --ignore-occupants"
		if detail := e.Unknown.Error(); detail != "" {
			msg += "（" + detail + "）"
		}
		return msg
	}
	return "工作树里有外部进程；确认要连同它们一起删除，加 --ignore-occupants"
}

func infoText(list []OccupantInfo) string {
	parts := make([]string, len(list))
	for i, o := range list {
		parts[i] = o.Text()
	}
	return strings.Join(parts, "、")
}

// TaskOccupantExclude names the verified managed process trees of one task so
// external-process scanners do not report Argo's own task processes as outside
// occupants. A pid is excluded only while its start identity still matches.
func TaskOccupantExclude(t TaskMeta) []int {
	return taskOccupantExclude(t)
}

// taskOccupantExclude names the managed process trees of one task. A pid is
// excluded only while its start identity still matches the record: a reused
// pid belongs to somebody else and must be reported, not hidden.
func taskOccupantExclude(t TaskMeta) []int {
	var out []int
	if t.PID > 0 && t.ProcessStart != "" && ProcessStart(t.PID) == t.ProcessStart {
		out = append(out, t.PID)
	}
	if t.RunnerPID > 0 && t.RunnerStart != "" && ProcessStart(t.RunnerPID) == t.RunnerStart {
		out = append(out, t.RunnerPID)
	}
	if taskProcessOwnerAlive(t) {
		out = append(out, t.ProcessOwnerPID)
	}
	return out
}

// checkWorktreeOccupants reads one worktree's outside processes and splits the
// Agent hard-refusal from the normal/unknown confirmation.
func checkWorktreeOccupants(ctx context.Context, path string, exclude []int) (agents, others []OccupantInfo, unknown error) {
	if OccupantsIn == nil {
		return nil, nil, errors.New("进程读取不可用")
	}
	got, err := OccupantsIn(ctx, []string{path}, exclude)
	for _, o := range got[path] {
		if o.Agent {
			agents = append(agents, o)
		} else {
			others = append(others, o)
		}
	}
	return agents, others, err
}
