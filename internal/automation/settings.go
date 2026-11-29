package automation

import (
	"errors"
	"fmt"
	"strings"

	"loom/internal/agent/providers"
)

type Settings struct {
	CrossReview     bool `json:"crossReview"`
	FailureFeedback bool `json:"failureFeedback"`
	// ReviewHandoff queues each round's findings for the coder without a
	// click (FT126-03); off by default.
	ReviewHandoff bool `json:"reviewHandoff"`
	// ToolMemoryLimit caps each Bash tool command of the Claude Agents Argo
	// starts (FT150-03, providers.ToolMemoryEnv); "" leaves the CLI's default.
	ToolMemoryLimit string `json:"toolMemoryLimit"`
}

type SettingsPatch struct {
	CrossReview     *bool   `json:"crossReview,omitempty"`
	FailureFeedback *bool   `json:"failureFeedback,omitempty"`
	ReviewHandoff   *bool   `json:"reviewHandoff,omitempty"`
	ToolMemoryLimit *string `json:"toolMemoryLimit,omitempty"`
}

type Availability struct {
	CrossReview     string `json:"crossReview"` // empty means available; otherwise why unavailable
	FailureFeedback string `json:"failureFeedback"`
	ReviewHandoff   string `json:"reviewHandoff"`
}

type Status struct {
	Settings
	Unavailable Availability `json:"unavailable"`
	Notices     []Notice     `json:"notices"`
}

var ErrUnavailable = errors.New("自动化依赖尚未接入")

// ErrInvalid is a setting value the request got wrong.
var ErrInvalid = errors.New("设置值无效")

func (s *Service) crossMissing() string {
	var missing []string
	if s.opts.Agents == nil {
		missing = append(missing, "Agent 状态订阅")
	}
	if s.opts.Roles == nil {
		missing = append(missing, "团队角色表")
	}
	if s.opts.Changes == nil {
		missing = append(missing, "Agent 改动读取")
	}
	if s.opts.Reviewer == nil {
		missing = append(missing, "只读 reviewer 外派")
	}
	if s.opts.Notes == nil {
		missing = append(missing, "本地评论串")
	}
	return strings.Join(missing, "、")
}

func (s *Service) feedbackMissing() string {
	var missing []string
	if s.opts.Owners == nil {
		missing = append(missing, "分支负责人查询")
	}
	if s.opts.Delivery == nil {
		missing = append(missing, "Agent 消息队列")
	}
	seen := map[FailureKind]bool{}
	for _, src := range s.opts.Failures {
		seen[src.Kind()] = true
	}
	for _, kind := range []FailureKind{MRCheck, Command, SCM} {
		if !seen[kind] {
			missing = append(missing, string(kind)+" 失败事件")
		}
	}
	return strings.Join(missing, "、")
}

func (s *Service) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *Service) statusLocked() Status {
	handoff := ""
	if s.opts.Delivery == nil {
		handoff = "Agent 消息队列"
	}
	return Status{Settings: s.cfg, Unavailable: Availability{s.crossMissing(), s.feedbackMissing(), handoff}, Notices: publicNotices(s.doc.Notices)}
}

// UpdateSettings updates only supplied fields. A separate config file avoids
// racing unrelated config.json writers and never overwrites gateway/profiles.
func (s *Service) UpdateSettings(p SettingsPatch) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Status{}, errors.New("自动化已关闭")
	}
	next := s.cfg
	if p.CrossReview != nil {
		if *p.CrossReview && s.crossMissing() != "" {
			return Status{}, errors.Join(ErrUnavailable, errors.New(s.crossMissing()))
		}
		next.CrossReview = *p.CrossReview
	}
	if p.FailureFeedback != nil {
		if *p.FailureFeedback && s.feedbackMissing() != "" {
			return Status{}, errors.Join(ErrUnavailable, errors.New(s.feedbackMissing()))
		}
		next.FailureFeedback = *p.FailureFeedback
	}
	if p.ReviewHandoff != nil {
		if *p.ReviewHandoff && s.opts.Delivery == nil {
			return Status{}, errors.Join(ErrUnavailable, errors.New("Agent 消息队列"))
		}
		next.ReviewHandoff = *p.ReviewHandoff
	}
	if p.ToolMemoryLimit != nil {
		limit := strings.TrimSpace(*p.ToolMemoryLimit)
		if limit != "" {
			if _, err := providers.ParseToolMemoryLimit(limit); err != nil {
				return Status{}, fmt.Errorf("%w：%v", ErrInvalid, err)
			}
		}
		next.ToolMemoryLimit = limit
	}
	if err := configKind.Write(s.opts.ConfigFile, settingsFile{Version: configKind.Current, Settings: next}); err != nil {
		return Status{}, err
	}
	s.cfg = next
	if s.started {
		s.configureLocked()
	}
	return s.statusLocked(), nil
}
