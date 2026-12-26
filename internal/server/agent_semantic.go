// Adapted from agentdesk internal/web/semantic.go.

package server

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
)

// The board's wording follows the terminal cockpit of agentdesk:
// what an agent does now, what it left behind and which files several members
// touched all come from the native snapshot, never from a screen.

// stalledAfter is how long an active agent may go without a native record
// before the board says it has gone quiet.
const stalledAfter = 10 * time.Minute

// excerpt is the start of a text, more than any card shows.
func excerpt(text string) string {
	const most = 1024
	if len(text) <= most {
		return text
	}
	cut := most
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

func brief(text string) string { return model.OneLine(excerpt(text)) }

var markup = strings.NewReplacer("**", "", "__", "", "`", "", "### ", "", "## ", "", "# ", "")

func prose(text string) string { return model.OneLine(markup.Replace(text)) }

// gist is what a reply says first: a "summary:" field of a structured reply,
// else the reply without leading fences and front matter.
func gist(text string) string {
	lines := strings.Split(text, "\n")
	for _, line := range lines {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "summary:"); ok && strings.TrimSpace(value) != "" {
			return strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	inBlock := false
	for i, line := range lines {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "```"):
			inBlock = !inBlock
		case inBlock, t == "", t == "---":
		default:
			return strings.Join(lines[i:], "\n")
		}
	}
	return text
}

// actionText is an action as a list shows it; unknown shell commands have no
// semantic target and keep their text in the details.
func actionText(text string) string {
	text = brief(text)
	if strings.HasPrefix(text, "$ ") {
		return "执行命令"
	}
	return text
}

func lastReply(a model.Agent) string {
	for i := len(a.Entries) - 1; i >= 0; i-- {
		if a.Entries[i].Role == "assistant" {
			return prose(gist(excerpt(a.Entries[i].Text)))
		}
	}
	return ""
}

// replyRunes bounds a card's reply: the page speaks its first 60 characters.
const replyRunes = 200

// finishedReply is the gist of the latest turn's final answer, or "" when the
// turn ended without one (only tool steps, or text followed by more steps):
// an older turn's answer is never reported as this one's.
func finishedReply(a model.Agent) string {
	if a.AutoContinueHeld {
		return ""
	}
	_, _, answer, final := latestTurn(a)
	if !final || len(answer) == 0 {
		return ""
	}
	text := []rune(prose(gist(excerpt(answer[len(answer)-1].Text))))
	if len(text) > replyRunes {
		return string(text[:replyRunes]) + "…"
	}
	return string(text)
}

func lastError(a model.Agent) string {
	for i := len(a.Entries) - 1; i >= 0; i-- {
		if a.Entries[i].Role == "error" {
			return brief(a.Entries[i].Text)
		}
	}
	return ""
}

type taskAssignIndex struct {
	byOwner    map[string]*model.Task
	nameCounts map[string]int
}

func newTaskAssignIndex(s model.Snapshot) taskAssignIndex {
	if len(s.Tasks) == 0 {
		return taskAssignIndex{}
	}
	byOwner := make(map[string]*model.Task, len(s.Tasks))
	for i := range s.Tasks {
		byOwner[s.Tasks[i].Owner] = &s.Tasks[i]
	}
	nameCounts := make(map[string]int, len(s.Agents))
	for i := range s.Agents {
		if n := s.Agents[i].Name; n != "" {
			nameCounts[n]++
		}
	}
	return taskAssignIndex{byOwner: byOwner, nameCounts: nameCounts}
}

func (idx taskAssignIndex) lookup(a model.Agent) *model.Task {
	if idx.byOwner == nil {
		return nil
	}
	if t := idx.byOwner[a.ID]; t != nil {
		return t
	}
	if a.Name != "" && idx.nameCounts[a.Name] == 1 {
		return idx.byOwner[a.Name]
	}
	return nil
}

// assignedTask is the task an agent owns, by ID or by a name no other member
// shares.
func assignedTask(s model.Snapshot, a model.Agent) *model.Task {
	for i := len(s.Tasks) - 1; i >= 0; i-- {
		if s.Tasks[i].Owner == a.ID {
			return &s.Tasks[i]
		}
	}
	if a.Name == "" {
		return nil
	}
	count := 0
	for _, candidate := range s.Agents {
		if candidate.Name == a.Name {
			count++
		}
	}
	if count != 1 {
		return nil
	}
	for i := len(s.Tasks) - 1; i >= 0; i-- {
		if s.Tasks[i].Owner == a.Name {
			return &s.Tasks[i]
		}
	}
	return nil
}

// agentSummary is an excerpt of the actual assignment.
func agentSummary(s model.Snapshot, a model.Agent, engine string) string {
	return agentSummaryWithTask(assignedTask(s, a), a, engine)
}

func agentSummaryWithTask(task *model.Task, a model.Agent, engine string) string {
	if task != nil && task.ContentNote != "" {
		return model.OneLine(task.Title) + " · " + task.ContentNote
	}
	if engine == "claude" && strings.TrimSpace(a.Task) != "" {
		return brief(a.Task)
	}
	if task != nil && strings.TrimSpace(task.Description) != "" {
		return brief(task.Description)
	}
	if strings.TrimSpace(a.Task) != "" {
		return brief(a.Task)
	}
	return "等待原生任务内容"
}

func changeNames(changes []model.Change, n int) string {
	var names []string
	for i, c := range changes {
		if i >= n {
			names = append(names, "…")
			break
		}
		names = append(names, filepath.Base(c.Path))
	}
	return strings.Join(names, "、")
}

// Tones the page colours a line with.
const (
	toneAsk    = "ask"
	toneError  = "error"
	toneStall  = "stall"
	toneActive = "active"
	toneResult = "result"
	toneQuiet  = "quiet"
)

// memberNow is what an agent waits on, does now, or left behind.
func memberNow(s model.Snapshot, a model.Agent, engine string, now time.Time) (string, string) {
	return memberNowWith(s, a, engine, now, nil)
}

func memberNowWith(s model.Snapshot, a model.Agent, engine string, now time.Time, idx *taskAssignIndex) (string, string) {
	switch {
	case a.Ask != nil:
		return brief(a.Ask.Text), toneAsk
	case a.Status == model.Failed:
		if text := lastError(a); text != "" {
			return text, toneError
		}
		return "异常结束", toneError
	case a.Compacting:
		return "压缩中", toneActive
	case a.Status == model.Active && !a.Seen.IsZero() && now.Sub(a.Seen) >= stalledAfter:
		return fmt.Sprintf("%s 无新动作 · %s", duration(now.Sub(a.Seen)), actionText(a.Activity)), toneStall
	case a.Status == model.Active && a.Activity != "":
		return actionText(a.Activity), toneActive
	case a.Status == model.Complete && !a.Interrupted:
		if reply := lastReply(a); reply != "" {
			return reply, toneResult
		}
		if len(a.Changes) > 0 {
			return fmt.Sprintf("改了 %d 个文件 · %s", len(a.Changes), changeNames(a.Changes, 2)), toneQuiet
		}
	}
	if idx != nil {
		return agentSummaryWithTask(idx.lookup(a), a, engine), toneQuiet
	}
	return agentSummary(s, a, engine), toneQuiet
}

func duration(d time.Duration) string {
	d = max(0, d)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

type stepGroup struct {
	At    time.Time `json:"at"`
	Text  string    `json:"text"`
	Count int       `json:"count"`
	Mark  string    `json:"mark"`
	raw   string
}

// recentSteps groups adjacent equal actions, newest first. The native text is
// compared before clipping so different actions with the same opening stay
// apart.
func recentSteps(steps []model.Entry, limit int) []stepGroup {
	out := []stepGroup{}
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if n := len(out); n > 0 && out[n-1].raw == step.Text {
			out[n-1].Count++
			continue
		}
		if len(out) == limit {
			break
		}
		mark := stepMark(step.Text)
		if step.Failed {
			mark = "fail"
		}
		out = append(out, stepGroup{At: step.Time, Text: actionText(step.Text), Count: 1, Mark: mark, raw: step.Text})
	}
	return out
}

// stepMark classifies an action for its icon: edit, pass, fail, test,
// delegate, read or other.
func stepMark(text string) string {
	text = actionText(text)
	lower := strings.ToLower(text)
	switch {
	case strings.HasPrefix(text, "改"), strings.HasPrefix(text, "写"), strings.HasPrefix(text, "删"):
		return "edit"
	case strings.HasPrefix(text, "测试"), strings.HasPrefix(text, "跑测试"), strings.HasPrefix(lower, "test"):
		result := lower
		for _, prefix := range []string{"跑测试", "测试", "tests", "test"} {
			if rest, ok := strings.CutPrefix(lower, prefix); ok {
				result = strings.TrimLeft(rest, " :：")
				break
			}
		}
		if end := strings.IndexAny(result, " :：\t"); end >= 0 {
			result = result[:end]
		}
		switch strings.TrimRight(result, ".!。！") {
		case "失败", "未通过", "fail", "failed", "error":
			return "fail"
		case "通过", "pass", "passed":
			return "pass"
		}
		return "test"
	case strings.HasPrefix(text, "派出"):
		return "delegate"
	case strings.HasPrefix(text, "读"), strings.HasPrefix(text, "查"), strings.HasPrefix(text, "搜"):
		return "read"
	}
	return "other"
}

// memberOrder lists agent indexes as the team tree shows them: each agent
// after its parent, orphans last, with their depth.
func memberOrder(s model.Snapshot) (order, depth []int) {
	children := map[string][]int{}
	for i, a := range s.Agents {
		children[a.ParentID] = append(children[a.ParentID], i)
	}
	seen := map[int]bool{}
	var visit func(index, d int)
	visit = func(index, d int) {
		if seen[index] {
			return
		}
		seen[index] = true
		order, depth = append(order, index), append(depth, d)
		for _, child := range children[s.Agents[index].ID] {
			visit(child, d+1)
		}
	}
	for _, index := range children[""] {
		visit(index, 0)
	}
	for index := range s.Agents {
		visit(index, 1)
	}
	return order, depth
}

// externalCLI names the CLI a member was dispatched to when it runs outside
// the main's own engine: a "task:<cli>" background task or a member a
// `<cli>-task` runner keeps ("external:<cli>").
func externalCLI(kind string) string {
	if cli, ok := strings.CutPrefix(kind, "task:"); ok {
		if cli == "" {
			return "task"
		}
		return cli
	}
	cli, _ := strings.CutPrefix(kind, model.ExternalKind)
	return cli
}

type teamFile struct {
	Path    string
	Label   string
	Owners  []string // member names
	Members []fileOwner
	Kind    string
	Added   int
	Removed int
	At      time.Time
}

// teamFiles groups the team's changes by file; files several members changed
// sort first.
func teamFiles(s model.Snapshot) []teamFile {
	byPath := map[string]*teamFile{}
	var order []string
	for _, a := range s.Agents {
		for _, c := range a.Changes {
			f := byPath[c.Path]
			if f == nil {
				f = &teamFile{Path: c.Path}
				byPath[c.Path] = f
				order = append(order, c.Path)
			}
			f.Owners = append(f.Owners, memberName(a))
			f.Members = append(f.Members, fileOwner{ID: a.ID, Name: memberName(a), CLI: externalCLI(a.Kind)})
			f.Added += c.Added
			f.Removed += c.Removed
			if c.At.After(f.At) {
				f.At = c.At
				f.Kind = c.Kind
			}
		}
	}
	labels := fileLabels(order)
	files := make([]teamFile, 0, len(order))
	for _, p := range order {
		f := *byPath[p]
		f.Label = labels[p]
		files = append(files, f)
	}
	sort.SliceStable(files, func(i, j int) bool {
		if (len(files[i].Owners) > 1) != (len(files[j].Owners) > 1) {
			return len(files[i].Owners) > 1
		}
		return files[i].At.After(files[j].At)
	})
	return files
}

// fileLabels names each path by its file name, or by as many trailing folders
// as it takes to tell apart files of the same name.
func fileLabels(paths []string) map[string]string {
	byName := map[string][]string{}
	for _, p := range paths {
		byName[filepath.Base(p)] = append(byName[filepath.Base(p)], p)
	}
	labels := make(map[string]string, len(paths))
	for name, group := range byName {
		if len(group) == 1 {
			labels[group[0]] = name
			continue
		}
		tails := map[string]int{}
		for _, p := range group {
			for tail := filepath.ToSlash(p); ; {
				tails[tail]++
				cut := strings.IndexByte(tail, '/')
				if cut < 0 {
					break
				}
				tail = tail[cut+1:]
			}
		}
		for _, p := range group {
			parts := strings.Split(filepath.ToSlash(p), "/")
			n := 1
			for n < len(parts) && tails[strings.Join(parts[len(parts)-n:], "/")] > 1 {
				n++
			}
			labels[p] = strings.Join(parts[len(parts)-n:], "/")
		}
	}
	return labels
}

func memberName(a model.Agent) string {
	if a.ParentID == "" {
		return "主 Agent"
	}
	if name := brief(a.Name); name != "" {
		// The CLI has its own chip; "名字 · <cli>" drops it.
		if cli := externalCLI(a.Kind); cli != "" {
			if trimmed, ok := strings.CutSuffix(name, " · "+cli); ok && trimmed != "" {
				return trimmed
			}
		}
		return name
	}
	return a.ID
}

func projectRoots(project string) []string {
	if project == "" {
		return nil
	}
	roots := []string{filepath.Clean(project)}
	if real, err := filepath.EvalSymlinks(project); err == nil && real != roots[0] {
		roots = append(roots, real)
	}
	return roots
}

func projectPath(path string, roots []string) string {
	for _, root := range roots {
		if rel, ok := strings.CutPrefix(path, root+"/"); ok {
			return rel
		}
	}
	return path
}

func roleLabel(role string) string {
	switch {
	case role == "user":
		return "输入"
	case role == "assistant":
		return "回复"
	case role == "error":
		return "错误"
	case strings.HasPrefix(role, "delegated · "):
		return "分派 · " + strings.TrimPrefix(role, "delegated · ")
	case strings.HasPrefix(role, "message → "):
		return "发消息 → " + strings.TrimPrefix(role, "message → ")
	}
	return role
}
