// Package ledger keeps the user's requirements as one item per real user
// message of a team run (docs/api.md v1.33 「需求台账」). It reuses the native
// user turns providers already parse (model.Agent.UserTurns) instead of
// reading transcripts itself. Items are stored per run under Argo's state
// directory and written atomically; an item is never silently dropped.
package ledger

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/paths"
	"loom/internal/statefile"
)

// Item statuses (docs/api.md v1.33). open/doing are the待办 count.
// dismissed (UD-12) is a message that is not a requirement, e.g. a greeting.
const (
	StatusOpen       = "open"
	StatusDoing      = "doing"
	StatusDone       = "done"
	StatusDeclined   = "declined"
	StatusSuperseded = "superseded"
	StatusDismissed  = "dismissed"
)

var statuses = map[string]bool{
	StatusOpen:       true,
	StatusDoing:      true,
	StatusDone:       true,
	StatusDeclined:   true,
	StatusSuperseded: true,
	StatusDismissed:  true,
}

var validRun = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,80}$`)

// Error classes the HTTP layer maps to 400/404; every other error (I/O,
// corrupt file) is a server failure, not a bad request.
var (
	ErrInvalid      = errors.New("台账参数无效")
	ErrItemNotFound = errors.New("台账项不存在")
)

// Item is one requirement taken from a real user message. Summary is the
// one-line original wording; Evidence/Task/Reason/SupersededBy are the
// auditable completion or dismissal record.
type Item struct {
	ID           string      `json:"id"`
	Parent       string      `json:"parent,omitempty"`    // the split item this came from
	NativeID     string      `json:"native_id,omitempty"` // native user record identity
	Summary      string      `json:"summary"`
	Text         string      `json:"text,omitempty"`
	Status       string      `json:"status"`
	Evidence     string      `json:"evidence,omitempty"`
	Task         string      `json:"task,omitempty"`
	Assignment   *Assignment `json:"assignment,omitempty"` // dispatch context, never completion evidence
	Reason       string      `json:"reason,omitempty"`
	SupersededBy string      `json:"superseded_by,omitempty"`
	Created      time.Time   `json:"created"`
	Updated      time.Time   `json:"updated"`
}

// Assignment points to the real task family and the first assigned execution.
// Subsequent rounds are resolved through the task engine, not copied here.
type Assignment struct {
	Family    string `json:"family"`
	Execution string `json:"execution"`
}

// Ledger is one run's requirement list.
type Ledger struct {
	Run     string    `json:"run"`
	Next    int       `json:"next"`
	Items   []Item    `json:"items"`
	Updated time.Time `json:"updated"`
}

// Open is the待办 count: items still open or being worked on.
func (l Ledger) Open() int {
	n := 0
	for _, it := range l.Items {
		if it.Status == StatusOpen || it.Status == StatusDoing {
			n++
		}
	}
	return n
}

// ValidRun reports whether run can name a ledger file.
func ValidRun(run string) bool { return validRun.MatchString(run) }

func dir() (string, error) {
	state, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(state, "ledger"), nil
}

func file(run string) (string, error) {
	if !ValidRun(run) {
		return "", fmt.Errorf("invalid run id %q", model.OneLine(run))
	}
	d, err := dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, run+".json"), nil
}

// Path is the ledger file of run (for diagnostics and tests).
func Path(run string) (string, error) { return file(run) }

// Load reads a run's ledger; a run without a ledger is an empty one.
func Load(run string) (Ledger, error) {
	l := Ledger{Run: run, Items: []Item{}}
	path, err := file(run)
	if err != nil {
		return l, err
	}
	doc, err := ledgerKind.Load(path)
	if err != nil || doc.Data == nil {
		return l, err
	}
	if err := json.Unmarshal(doc.Data, &l); err != nil {
		if _, err := ledgerKind.Reject(path, doc, err); err != nil {
			return l, err
		}
		return Ledger{Run: run, Items: []Item{}}, nil
	}
	if l.Run == "" {
		l.Run = run
	}
	if l.Run != run {
		return l, fmt.Errorf("ledger run id does not match %s", run)
	}
	if l.Items == nil {
		l.Items = []Item{}
	}
	if l.Next < 1 {
		l.Next = nextSeq(l.Items)
	}
	return l, nil
}

func save(l Ledger) error {
	path, err := file(l.Run)
	if err != nil {
		return err
	}
	if err := paths.PrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	l.Updated = time.Now().UTC()
	return ledgerKind.Write(path, ledgerFile{Version: ledgerKind.Current, Ledger: l})
}

// ledgerKind is ledger/<run>.json (D68); A2 wrote it without a version.
var ledgerKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText,
	Name: "run-ledger", Class: "runs", Label: "Agent 需求台账",
	Root: statefile.StateRoot, Glob: "ledger/*.json", Current: 2, Legacy: 1,
	// v2 keeps assignments safe from older writers that would discard them.
	Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}, {From: 1, Up: statefile.SameShape}},
})

// ledgerFile is the on-disk form; the API shape (Ledger) has no version.
type ledgerFile struct {
	Version int `json:"version"`
	Ledger
}

// The purge of internal data rewrites a ledger under its lock (BG212-02).
var _ = statefile.LockText(ledgerKind.Name, func(path string, fn func() error) error {
	return withLock(strings.TrimSuffix(filepath.Base(ledgerKind.LivePath(path)), ".json"), fn)
})

// withLock serialises changes to one run's ledger across the server and CLI.
func withLock(run string, change func() error) error {
	path, err := file(run)
	if err != nil {
		return err
	}
	if err := paths.PrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	lock, err := os.OpenFile(strings.TrimSuffix(path, ".json")+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return err
	}
	return change()
}

// Sync records every real native user turn that is not in the ledger yet.
// Deduplication is by NativeID, so replaying the same transcript after a
// context compaction adds nothing.
func Sync(run string, turns []model.Entry) (Ledger, error) {
	var out Ledger
	err := withLock(run, func() error {
		l, err := Load(run)
		if err != nil {
			return err
		}
		if len(turns) == 0 {
			out = l
			return nil
		}
		seen := make(map[string]bool, len(l.Items))
		for _, it := range l.Items {
			if it.NativeID != "" {
				seen[it.NativeID] = true
			}
		}
		changed := false
		for _, turn := range turns {
			if turn.NativeID == "" || strings.TrimSpace(turn.Text) == "" || seen[turn.NativeID] {
				continue
			}
			seen[turn.NativeID] = true
			at := turn.Time
			if at.IsZero() {
				at = time.Now()
			}
			l.Next = max(l.Next, 1)
			id := strconv.Itoa(l.Next)
			l.Next++
			l.Items = append(l.Items, Item{
				ID:       id,
				NativeID: turn.NativeID,
				Summary:  model.Clip(model.OneLine(turn.Text), 200),
				Text:     model.Clip(turn.Text, 4000),
				Status:   StatusOpen,
				Created:  at,
				Updated:  at,
			})
			changed = true
		}
		if changed {
			if err := save(l); err != nil {
				return err
			}
		}
		out = l
		return nil
	})
	return out, err
}

// Carry starts run to's ledger as a copy of run from's (WF-21: a session
// resumed in a new run keeps its requirements, statuses and numbering). A
// run without a ledger has nothing to carry; a to that already has items
// keeps them. The earlier run's file stays as it was.
func Carry(from, to string) error {
	if from == to {
		return nil
	}
	prev, err := Load(from)
	if err != nil {
		return err
	}
	if len(prev.Items) == 0 {
		return nil
	}
	return withLock(to, func() error {
		cur, err := Load(to)
		if err != nil {
			return err
		}
		if len(cur.Items) > 0 {
			return nil
		}
		prev.Run = to
		return save(prev)
	})
}

func nextSeq(items []Item) int {
	next := 1
	for _, it := range items {
		if n, err := strconv.Atoi(it.ID); err == nil && n >= next {
			next = n + 1
		}
	}
	return next
}

// NormalizeID accepts "1", "L1" or "#1" for item 1, and the same forms for
// a split child such as "1.2".
func NormalizeID(id string) (string, error) {
	s := strings.TrimSpace(id)
	s = strings.TrimPrefix(s, "#")
	s = strings.TrimPrefix(s, "L")
	parts := strings.Split(s, ".")
	if len(parts) < 1 || len(parts) > 2 {
		return "", fmt.Errorf("%w：台账项 %q 不合法（用编号，如 1 或 1.1）", ErrInvalid, id)
	}
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || strconv.Itoa(n) != p {
			return "", fmt.Errorf("%w：台账项 %q 不合法（用编号，如 1 或 1.1）", ErrInvalid, id)
		}
	}
	return s, nil
}

func find(l *Ledger, id string) *Item {
	for i := range l.Items {
		if l.Items[i].ID == id {
			return &l.Items[i]
		}
	}
	return nil
}

// Change is one status update from the CLI or the team card.
type Change struct {
	Status       string
	Evidence     string
	Task         string
	Reason       string
	SupersededBy string
}

// Update applies a status change with the v1.33 evidence rules: done needs
// evidence text or a task id; declined, superseded and dismissed need a reason;
// superseded must name the item that replaces it. Non-empty fields belonging
// to other statuses are rejected instead of silently discarded.
func Update(run string, id string, c Change) (Ledger, error) {
	var out Ledger
	id, err := NormalizeID(id)
	if err != nil {
		return out, err
	}
	status := strings.TrimSpace(c.Status)
	if !statuses[status] {
		return out, fmt.Errorf("%w：状态 %q 不合法（open、doing、done、declined、superseded、dismissed）", ErrInvalid, c.Status)
	}
	evidence, task := strings.TrimSpace(c.Evidence), strings.TrimSpace(c.Task)
	reason, by := strings.TrimSpace(c.Reason), strings.TrimSpace(c.SupersededBy)
	if status != StatusDone && (evidence != "" || task != "") {
		return out, fmt.Errorf("%w：状态 %s 不接受 --evidence 或 --task（仅用于 done）", ErrInvalid, status)
	}
	if status != StatusDeclined && status != StatusDismissed && status != StatusSuperseded && reason != "" {
		return out, fmt.Errorf("%w：状态 %s 不接受 --reason（仅用于 declined、dismissed、superseded）", ErrInvalid, status)
	}
	if status != StatusSuperseded && by != "" {
		return out, fmt.Errorf("%w：状态 %s 不接受 --by（仅用于 superseded）", ErrInvalid, status)
	}
	err = withLock(run, func() error {
		l, err := Load(run)
		if err != nil {
			return err
		}
		it := find(&l, id)
		if it == nil {
			return fmt.Errorf("%w：没有台账项 %s", ErrItemNotFound, id)
		}
		switch status {
		case StatusDone:
			if evidence == "" && task == "" {
				return fmt.Errorf("%w：台账项 %s 标记 done 需要证据：--evidence 文字或 --task 任务 id", ErrInvalid, id)
			}
		case StatusDeclined, StatusDismissed:
			if reason == "" {
				return fmt.Errorf("%w：台账项 %s 标记 %s 需要 --reason 原因", ErrInvalid, id, status)
			}
		case StatusSuperseded:
			if reason == "" {
				return fmt.Errorf("%w：台账项 %s 标记 superseded 需要 --reason 原因", ErrInvalid, id)
			}
			normalized, err := NormalizeID(by)
			if err != nil {
				return fmt.Errorf("%w：台账项 %s 需要 --by 指向取代它的台账项：%v", ErrInvalid, id, err)
			}
			if normalized == id {
				return fmt.Errorf("%w：台账项 %s 不能取代自己", ErrInvalid, id)
			}
			if find(&l, normalized) == nil {
				return fmt.Errorf("%w：取代台账项 %s 的 %s 不存在", ErrInvalid, id, normalized)
			}
			by = normalized
		}
		it.Status = status
		it.Updated = time.Now().UTC()
		switch status {
		case StatusDone:
			it.Evidence, it.Task = evidence, task
			it.Reason, it.SupersededBy = "", ""
		case StatusDeclined, StatusDismissed:
			it.Evidence, it.Task, it.SupersededBy = "", "", ""
			it.Reason = reason
		case StatusSuperseded:
			it.Evidence, it.Task = "", ""
			it.Reason, it.SupersededBy = reason, by
		default:
			it.Evidence, it.Task, it.Reason, it.SupersededBy = "", "", "", ""
		}
		out = l
		return save(l)
	})
	return out, err
}

// Split replaces one message item with its individual requirements. The
// original stays as an audit record marked superseded; the children are open
// and carry Parent = original id. A done item is not split (FT159-02).
func Split(run string, id string, texts []string) (Ledger, error) {
	var out Ledger
	id, err := NormalizeID(id)
	if err != nil {
		return out, err
	}
	var clean []string
	for _, text := range texts {
		if s := strings.TrimSpace(text); s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) < 2 {
		return out, fmt.Errorf("%w：拆分台账项 %s 至少需要两条要求（-t 可重复）", ErrInvalid, id)
	}
	err = withLock(run, func() error {
		l, err := Load(run)
		if err != nil {
			return err
		}
		it := find(&l, id)
		if it == nil {
			return fmt.Errorf("%w：没有台账项 %s", ErrItemNotFound, id)
		}
		if strings.Contains(id, ".") || it.Parent != "" {
			return fmt.Errorf("%w：子台账项 %s 不能再拆分", ErrInvalid, id)
		}
		if it.Status == StatusDone {
			return fmt.Errorf("%w：台账项 %s 已标完成，不能拆分；先改回待办", ErrInvalid, id)
		}
		idx := -1
		for i := range l.Items {
			if l.Items[i].ID == id {
				idx = i
				break
			}
		}
		n := 0
		for i := range l.Items {
			if l.Items[i].Parent == id {
				n++
			}
		}
		now := time.Now().UTC()
		ids := make([]string, 0, len(clean))
		for _, text := range clean {
			n++
			child := Item{
				ID:      fmt.Sprintf("%s.%d", id, n),
				Parent:  id,
				Summary: model.Clip(model.OneLine(text), 200),
				Text:    model.Clip(text, 4000),
				Status:  StatusOpen,
				Created: now,
				Updated: now,
			}
			ids = append(ids, child.ID)
			l.Items = append(l.Items, child)
		}
		it.Status = StatusSuperseded
		it.Reason = "拆分为 " + strconv.Itoa(len(ids)) + " 项：" + strings.Join(ids, "、")
		it.SupersededBy = ids[0]
		it.Updated = now
		l.Items[idx] = *it
		out = l
		return save(l)
	})
	return out, err
}

// Filter returns the items a `ledger list --open` asks for.
func Filter(l Ledger, openOnly bool) []Item {
	out := []Item{}
	for _, it := range l.Items {
		if openOnly && it.Status != StatusOpen && it.Status != StatusDoing {
			continue
		}
		out = append(out, it)
	}
	return out
}
