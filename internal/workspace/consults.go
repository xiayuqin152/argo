package workspace

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// A Consultation is one read-only question delivered to the Agents the user
// picked. It lives in the workspace record: no worker, transcript watcher or
// worktree belongs to it. The web page fills the native answers on demand.
type Consultation struct {
	ID       string          `json:"id"`
	Question string          `json:"question"`
	Evidence string          `json:"evidence,omitempty"`
	Created  time.Time       `json:"created"`
	Targets  []ConsultTarget `json:"targets"`
}

// ConsultTarget keeps one Agent's answers in delivery order. A follow-up is a
// new reply, so collecting it never rewrites the other columns or earlier text.
type ConsultTarget struct {
	Run      string         `json:"run"`
	Name     string         `json:"name"`
	Engine   string         `json:"engine"`
	Autonomy string         `json:"autonomy,omitempty"`
	Replies  []ConsultReply `json:"replies"`
}

// ConsultReply is the initial question or one follow-up. Prompt is the native
// user-turn id once loomd reports it; FromTurn bounds the initial marker search.
type ConsultReply struct {
	ID         string    `json:"id"`
	Question   string    `json:"question,omitempty"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
	FromTurn   int       `json:"fromTurn,omitempty"`
	Prompt     string    `json:"prompt,omitempty"`
	Answer     string    `json:"answer,omitempty"`
	Created    time.Time `json:"created"`
	Updated    time.Time `json:"updated"`
	AnsweredAt time.Time `json:"answeredAt,omitzero"`
}

const (
	ConsultSending  = "sending"
	ConsultQueued   = "queued"
	ConsultWaiting  = "waiting"
	ConsultAnswered = "answered"
	ConsultError    = "error"
	ConsultTimeout  = "timeout"
)

const (
	maxConsults        = 20
	maxConsultTargets  = 8
	maxConsultReplies  = 20
	maxConsultQuestion = 32 << 10
	maxConsultEvidence = 200 << 10
	maxConsultAnswer   = 1 << 20
)

// ErrConsultNotFound covers an unknown consultation, target or reply id.
var ErrConsultNotFound = errors.New("会诊记录或目标不存在")

func cleanConsultText(text, what string, max int, required bool) (string, error) {
	if !utf8.ValidString(text) {
		return "", fmt.Errorf("%w：%s不是有效 UTF-8", ErrInvalid, what)
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return "", fmt.Errorf("%w：%s里有控制字符", ErrInvalid, what)
		}
	}
	if required && text == "" {
		return "", fmt.Errorf("%w：需要%s", ErrInvalid, what)
	}
	if len(text) > max {
		return "", fmt.Errorf("%w：%s超过 %d 字节", ErrInvalid, what, max)
	}
	return text, nil
}

func cleanConsultLabel(text, what string, max int, required bool) (string, error) {
	text, err := cleanConsultText(text, what, max, required)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(text, "\n\t") {
		return "", fmt.Errorf("%w：%s必须是一行", ErrInvalid, what)
	}
	return text, nil
}

func cleanConsultTarget(t ConsultTarget) (ConsultTarget, error) {
	var err error
	if t.Run, err = cleanConsultLabel(t.Run, "Agent run", 128, true); err != nil {
		return t, err
	}
	if t.Name, err = cleanConsultLabel(t.Name, "Agent 名称", 200, true); err != nil {
		return t, err
	}
	if t.Engine != "claude" && t.Engine != "codex" {
		return t, fmt.Errorf("%w：会诊需要能读取原生回答的 Claude 或 Codex Agent", ErrInvalid)
	}
	switch t.Autonomy {
	case "", "full", "workspace-shell", "workspace", "readonly":
	default:
		return t, fmt.Errorf("%w：Agent 权限档无效", ErrInvalid)
	}
	t.Replies = nil
	return t, nil
}

// CreateConsult validates and persists a record before any delivery starts.
// The caller needs its generated ids to put an unambiguous marker in each
// native user turn. Only the newest records are kept, oldest first in storage.
func (s *Store) CreateConsult(id, question, evidence string, targets []ConsultTarget) (Consultation, error) {
	question, err := cleanConsultText(question, "会诊问题", maxConsultQuestion, true)
	if err != nil {
		return Consultation{}, err
	}
	evidence, err = cleanConsultText(evidence, "会诊证据", maxConsultEvidence, false)
	if err != nil {
		return Consultation{}, err
	}
	if len(targets) < 2 || len(targets) > maxConsultTargets {
		return Consultation{}, fmt.Errorf("%w：一次会诊选择 2–%d 个 Agent", ErrInvalid, maxConsultTargets)
	}
	seen := map[string]bool{}
	clean := make([]ConsultTarget, len(targets))
	for i, t := range targets {
		if clean[i], err = cleanConsultTarget(t); err != nil {
			return Consultation{}, err
		}
		if seen[clean[i].Run] {
			return Consultation{}, fmt.Errorf("%w：同一个 Agent 不能重复选择", ErrInvalid)
		}
		seen[clean[i].Run] = true
	}
	now := time.Now().UTC()
	c := Consultation{ID: newID(), Question: question, Evidence: evidence, Created: now, Targets: clean}
	for i := range c.Targets {
		c.Targets[i].Replies = []ConsultReply{{ID: newID(), Status: ConsultSending, Created: now, Updated: now}}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return Consultation{}, err
	}
	for i := range f.Workspaces {
		w := &f.Workspaces[i]
		if w.ID != id {
			continue
		}
		w.Consults = append(w.Consults, c)
		if len(w.Consults) > maxConsults {
			w.Consults = append([]Consultation{}, w.Consults[len(w.Consults)-maxConsults:]...)
		}
		if err := s.write(f); err != nil {
			return Consultation{}, err
		}
		return c, nil
	}
	return Consultation{}, ErrNotFound
}

// AddConsultReply appends one follow-up to one target before it is delivered.
func (s *Store) AddConsultReply(id, consultID, run, question string) (Consultation, ConsultReply, error) {
	question, err := cleanConsultText(question, "追问", maxConsultQuestion, true)
	if err != nil {
		return Consultation{}, ConsultReply{}, err
	}
	now := time.Now().UTC()
	r := ConsultReply{ID: newID(), Question: question, Status: ConsultSending, Created: now, Updated: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return Consultation{}, ConsultReply{}, err
	}
	foundWorkspace := false
	for i := range f.Workspaces {
		w := &f.Workspaces[i]
		if w.ID != id {
			continue
		}
		foundWorkspace = true
		for j := range w.Consults {
			c := &w.Consults[j]
			if c.ID != consultID {
				continue
			}
			for k := range c.Targets {
				t := &c.Targets[k]
				if t.Run != run {
					continue
				}
				if len(t.Replies) >= maxConsultReplies {
					return Consultation{}, ConsultReply{}, fmt.Errorf("%w：一列最多 %d 次追问", ErrInvalid, maxConsultReplies-1)
				}
				if pending := t.Replies[len(t.Replies)-1].Status; pending != ConsultAnswered && pending != ConsultError && pending != ConsultTimeout {
					return Consultation{}, ConsultReply{}, fmt.Errorf("%w：等这一列当前回答结束后再追问", ErrInvalid)
				}
				t.Replies = append(t.Replies, r)
				if err := s.write(f); err != nil {
					return Consultation{}, ConsultReply{}, err
				}
				return *c, r, nil
			}
		}
	}
	if foundWorkspace {
		return Consultation{}, ConsultReply{}, ErrConsultNotFound
	}
	return Consultation{}, ConsultReply{}, ErrNotFound
}

// ConsultReplyPatch is the mutable collection state of one reply. Nil fields
// stay unchanged; Status is required so a partial write is always meaningful.
type ConsultReplyPatch struct {
	Status   string
	Error    *string
	FromTurn *int
	Prompt   *string
	Answer   *string
	// Updated is the revision the caller read (ConsultReply.Updated). When
	// set, the write is refused if another window saved the reply in
	// between, so stale collectors cannot overwrite a newer result.
	Updated *time.Time
}

func validConsultStatus(status string) bool {
	switch status {
	case ConsultSending, ConsultQueued, ConsultWaiting, ConsultAnswered, ConsultError, ConsultTimeout:
		return true
	}
	return false
}

// UpdateConsultReply merges one column's collection result under the store
// lock. Other targets and follow-ups cannot be overwritten by a stale reader.
func (s *Store) UpdateConsultReply(id, consultID, run, replyID string, patch ConsultReplyPatch) (Consultation, error) {
	if !validConsultStatus(patch.Status) {
		return Consultation{}, fmt.Errorf("%w：会诊回答状态无效", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return Consultation{}, err
	}
	foundWorkspace := false
	for i := range f.Workspaces {
		w := &f.Workspaces[i]
		if w.ID != id {
			continue
		}
		foundWorkspace = true
		for j := range w.Consults {
			c := &w.Consults[j]
			if c.ID != consultID {
				continue
			}
			for k := range c.Targets {
				t := &c.Targets[k]
				if t.Run != run {
					continue
				}
				for l := range t.Replies {
					r := &t.Replies[l]
					if r.ID != replyID {
						continue
					}
					if patch.Updated != nil && !patch.Updated.Equal(r.Updated) {
						return Consultation{}, fmt.Errorf("%w：这条会诊回答已在其他窗口更新，请刷新后再试", ErrConflict)
					}
					// answered is final: a stale poll from another window must
					// not put the column back to waiting/timeout. The old write
					// kept the text but cleared AnsweredAt and stopped the
					// collector, showing a timeout instead of the answer that
					// already arrived.
					if r.Status == ConsultAnswered && patch.Status != ConsultAnswered {
						return Consultation{}, fmt.Errorf("%w：已回答的会诊回答不能改回「%s」", ErrConflict, patch.Status)
					}
					next := *r
					next.Status = patch.Status
					if patch.Error != nil {
						v, err := cleanConsultText(*patch.Error, "错误说明", 4000, false)
						if err != nil {
							return Consultation{}, err
						}
						next.Error = v
					}
					if patch.FromTurn != nil {
						if *patch.FromTurn < 0 {
							return Consultation{}, fmt.Errorf("%w：回合序号不能为负数", ErrInvalid)
						}
						next.FromTurn = *patch.FromTurn
					}
					if patch.Prompt != nil {
						v, err := cleanConsultLabel(*patch.Prompt, "原生回合 id", 512, false)
						if err != nil {
							return Consultation{}, err
						}
						next.Prompt = v
					}
					if patch.Answer != nil {
						v, err := cleanConsultText(*patch.Answer, "回答", maxConsultAnswer, false)
						if err != nil {
							return Consultation{}, err
						}
						next.Answer = v
					}
					if next.Status == ConsultAnswered && next.Answer == "" {
						return Consultation{}, fmt.Errorf("%w：完成状态需要回答正文", ErrInvalid)
					}
					now := time.Now().UTC()
					if next.Status == ConsultAnswered && r.Status != ConsultAnswered {
						next.AnsweredAt = now
					}
					if next.Status != ConsultAnswered {
						next.AnsweredAt = time.Time{}
					}
					if next == *r {
						return *c, nil
					}
					next.Updated = now
					*r = next
					if err := s.write(f); err != nil {
						return Consultation{}, err
					}
					return *c, nil
				}
			}
		}
	}
	if foundWorkspace {
		return Consultation{}, ErrConsultNotFound
	}
	return Consultation{}, ErrNotFound
}
