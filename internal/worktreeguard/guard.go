// Package worktreeguard is the one refusal decision shared by the worktree
// manager's first check and its post-archive recheck (page / argo worktree
// remove). Background-task removal has task-specific rules (ended, merged,
// ignored-file details) but applies the same occupancy confirmations through
// the shared process scanner. This package contains no process, Git or
// statefile access: callers fill a Snapshot from their own sources.
package worktreeguard

import (
	"fmt"
	"strings"
)

// Occupant is one process working in a worktree. Only identity and the Agent
// flag decide a refusal; the callers own how the process was observed.
type Occupant struct {
	PID         int
	Command     string
	Agent       bool
	Engine      string
	Host        string
	IdleSeconds int64
}

// Text names the process for people.
func (o Occupant) Text() string {
	name := o.Command
	if name == "" {
		name = "进程"
	}
	return fmt.Sprintf("%s（pid %d）", name, o.PID)
}

// Snapshot is everything the refusal rules may look at. Fields a caller does
// not have stay zero; the guard never reads the filesystem.
type Snapshot struct {
	Path string

	Main         bool
	Bare         bool
	Adopted      bool
	Locked       bool
	Missing      bool
	Prunable     bool
	Running      bool
	CheckBusy    bool
	Initializing bool
	SetupUnknown string

	Error             string
	ProtectionError   string
	ProtectionReasons []string

	Occupants        []Occupant
	OccupantsUnknown bool

	Head                string
	ExpectedHead        string
	Fingerprint         string
	ExpectedFingerprint string

	Safe    bool
	GitSafe bool
	Stale   bool
	Ignored int
}

// Options are the explicit confirmations the caller has collected.
type Options struct {
	Force            bool
	IgnoreProtection bool
	IgnoreOccupants  bool
	ConfirmIgnored   bool
	RequireStale     bool
}

// Code is a stable refusal reason. Callers map it to their own error type.
type Code string

const (
	CodeMain              Code = "main"
	CodeBare              Code = "bare"
	CodeAdopted           Code = "adopted"
	CodeLocked            Code = "locked"
	CodeInvalid           Code = "invalid"
	CodeRunning           Code = "running"
	CodeCheck             Code = "check"
	CodeProtection        Code = "protection"
	CodeSetup             Code = "setup"
	CodeSetupUnknown      Code = "setup_unknown"
	CodeError             Code = "error"
	CodeChanged           Code = "changed"
	CodeAgents            Code = "agents"
	CodeOccupants         Code = "occupants"
	CodeProtectionReasons Code = "protection_reasons"
	CodeForce             Code = "force"
	CodeIgnored           Code = "ignored"
	CodeNotStale          Code = "not_stale"
)

// Refusal is the single refusal decision.
type Refusal struct {
	Code    Code
	Message string
	Agents  []Occupant
	Others  []Occupant
	Unknown bool
}

func (r *Refusal) Error() string { return r.Message }

func agentList(list []Occupant) []Occupant {
	var out []Occupant
	for _, o := range list {
		if o.Agent {
			out = append(out, o)
		}
	}
	return out
}

func otherList(list []Occupant) []Occupant {
	var out []Occupant
	for _, o := range list {
		if !o.Agent {
			out = append(out, o)
		}
	}
	return out
}

func occupantText(list []Occupant) string {
	parts := make([]string, len(list))
	for i, o := range list {
		parts[i] = o.Text()
	}
	return strings.Join(parts, "、")
}

// Check applies every refusal rule. An external Agent is refused even when
// every confirmation is set. A normal occupant or an unreadable process table
// needs IgnoreOccupants; the existing Force flag alone (Git changes, ignored
// files) is deliberately not enough for that.
func Check(s Snapshot, o Options) *Refusal {
	switch {
	case s.Main:
		return &Refusal{Code: CodeMain, Message: "主检出不能删除"}
	case s.Bare:
		return &Refusal{Code: CodeBare, Message: "裸工作树不能删除"}
	case s.Adopted:
		return &Refusal{Code: CodeAdopted, Message: "接管的已有工作树，Argo 不删除"}
	case s.Locked:
		return &Refusal{Code: CodeLocked, Message: "工作树被锁定，请先 git worktree unlock"}
	case s.Missing || s.Prunable:
		return &Refusal{Code: CodeInvalid, Message: "目录已不存在，请用「清理失效记录」"}
	}
	agents := agentList(s.Occupants)
	if len(agents) > 0 {
		return &Refusal{Code: CodeAgents, Message: "外部 Agent " + occupantText(agents) + " 正在这个工作树里运行，先停止它或换一个工作树再删除", Agents: agents}
	}
	if s.CheckBusy {
		return &Refusal{Code: CodeCheck, Message: "任务复核还在排队或运行，等复核结束后再删除"}
	}
	if s.Running {
		return &Refusal{Code: CodeRunning, Message: "有运行中的 Agent 或终端，先停止它"}
	}
	if s.ProtectionError != "" {
		return &Refusal{Code: CodeProtection, Message: "非 Git 保留状态没有读到，暂不删除：" + s.ProtectionError}
	}
	if s.Initializing {
		if s.SetupUnknown != "" {
			return &Refusal{Code: CodeSetupUnknown, Message: s.SetupUnknown + "，暂不删除"}
		}
		return &Refusal{Code: CodeSetup, Message: "工作树正在初始化，等初始化结束再删除"}
	}
	if s.Error != "" {
		return &Refusal{Code: CodeError, Message: s.Error}
	}
	if s.ExpectedHead != "" && s.Head != s.ExpectedHead {
		return &Refusal{Code: CodeChanged, Message: fmt.Sprintf("HEAD 已变化：确认时 %s，现在 %s；未删除，请重新复核", short(s.ExpectedHead), short(s.Head))}
	}
	if s.ExpectedFingerprint != "" && s.Fingerprint != s.ExpectedFingerprint {
		return &Refusal{Code: CodeChanged, Message: "确认之后工作树的文件、提交、进程占用或保留状态有了变化，未删除，请看清后重新确认"}
	}
	others := otherList(s.Occupants)
	if len(others) > 0 || s.OccupantsUnknown {
		if !o.IgnoreOccupants {
			msg := "工作树里有其他进程：" + occupantText(others) + "；确认要连同它们一起删除，需要明确确认（页面复核，CLI 加 --ignore-occupants）"
			if s.OccupantsUnknown {
				msg = "这次没能读取工作树里的进程，无法判断是否有人正在使用；确认要连同未知占用一起删除，需要明确确认（页面复核，CLI 加 --ignore-occupants）"
			}
			return &Refusal{Code: CodeOccupants, Message: msg, Others: others, Unknown: s.OccupantsUnknown}
		}
	}
	if len(s.ProtectionReasons) > 0 && !o.IgnoreProtection {
		return &Refusal{Code: CodeProtectionReasons, Message: "非 Git 保留内容不由 --force 覆盖；确认要连同它们一起删除需显式接受（CLI 加 --ignore-protection）"}
	}
	if !o.Force && !s.Safe && !(o.IgnoreProtection && s.GitSafe) {
		return &Refusal{Code: CodeForce, Message: "需要确认强制删除"}
	}
	if s.Ignored > 0 && !o.ConfirmIgnored && !o.Force {
		return &Refusal{Code: CodeIgnored, Message: fmt.Sprintf("工作树包含 %d 个被 .gitignore 忽略的文件，删除后无法恢复", s.Ignored)}
	}
	if o.RequireStale && !s.Stale {
		return &Refusal{Code: CodeNotStale, Message: "工作树不再陈旧"}
	}
	return nil
}

func short(head string) string {
	if len(head) > 12 {
		return head[:12]
	}
	if head == "" {
		return "未知"
	}
	return head
}
