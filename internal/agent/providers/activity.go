package providers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/model"
)

// Activity lines are what the team view shows an agent doing right now. They
// come from the agent's own native tool calls, never from its terminal screen.

// codexExecActivity summarizes a Codex code-mode exec call, whose input is a
// script calling tools such as exec_command and apply_patch.
func codexExecActivity(input string) string {
	if first, n := patchFiles(input); n > 0 {
		return "改 " + countMore(filepath.Base(strings.TrimSpace(first)), n)
	}
	if quoted, n := execCommands(input); n > 0 {
		var command string
		if json.Unmarshal([]byte(quoted), &command) != nil {
			command = strings.Trim(quoted, `"`)
		}
		text := describeCommand(command)
		if n > 1 {
			return fmt.Sprintf("%s 等 %d 条命令", text, n)
		}
		return text
	}
	switch {
	case strings.Contains(input, "tools.write_stdin("):
		return "向运行中的命令输入"
	case strings.Contains(input, "tools.view_image("):
		return "查看图片"
	}
	return "运行脚本"
}

// patchFiles finds the filenames in apply_patch headers (`*** Add File: ...`,
// `*** Update File: ...`, `*** Delete File: ...`) and returns the first raw
// capture and total match count. It matches
// `\*\*\* (?:Add|Update|Delete) File: ([^\n\\]+)` without regexp overhead or
// slice allocations.
func patchFiles(input string) (first string, n int) {
	for rest := input; ; {
		i := strings.Index(rest, "*** ")
		if i < 0 {
			return first, n
		}
		rest = rest[i+len("*** "):]
		var after string
		switch {
		case strings.HasPrefix(rest, "Update File: "):
			after = rest[len("Update File: "):]
		case strings.HasPrefix(rest, "Add File: "):
			after = rest[len("Add File: "):]
		case strings.HasPrefix(rest, "Delete File: "):
			after = rest[len("Delete File: "):]
		default:
			continue
		}
		end := 0
		for end < len(after) && after[end] != '\n' && after[end] != '\\' {
			end++
		}
		if end == 0 {
			rest = after
			continue
		}
		if n == 0 {
			first = after[:end]
		}
		n++
		rest = after[end:]
	}
}

// execCommands finds the `cmd: "…"` arguments of an exec script and returns
// the first one, still quoted, and how many there are. It finds what
// cmd\s*:\s*("(?:[^"\\]|\\.)*") matches, about ten times faster than the regexp
// engine on real code-mode histories.
func execCommands(input string) (first string, n int) {
	eachExecCommand(input, func(quoted string) {
		if n == 0 {
			first = quoted
		}
		n++
	})
	return first, n
}

// execCommandList is every command of an exec script, unquoted.
func execCommandList(input string) []string {
	var out []string
	eachExecCommand(input, func(quoted string) {
		var command string
		if json.Unmarshal([]byte(quoted), &command) != nil {
			command = strings.Trim(quoted, `"`)
		}
		out = append(out, command)
	})
	return out
}

// eachExecCommand calls fn with each `cmd: "…"` argument, still quoted.
func eachExecCommand(input string, fn func(quoted string)) {
	const space = " \t\n\f\r"
	for rest := input; ; {
		i := strings.Index(rest, "cmd")
		if i < 0 {
			return
		}
		rest = rest[i+len("cmd"):]
		value, ok := strings.CutPrefix(strings.TrimLeft(rest, space), ":")
		if !ok {
			continue
		}
		value = strings.TrimLeft(value, space)
		quoted := quotedPrefix(value)
		if quoted == "" {
			continue
		}
		fn(quoted)
		rest = value[len(quoted):]
	}
}

// quotedPrefix returns the double-quoted string s starts with, escapes kept,
// or "" if it has none. A backslash escapes anything but a line break.
func quotedPrefix(s string) string {
	if !strings.HasPrefix(s, `"`) {
		return ""
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '"':
			return s[:i+1]
		case '\\':
			if i+1 < len(s) && s[i+1] == '\n' {
				return ""
			}
			i++
		}
	}
	return ""
}

func codexCallActivity(name string, in object) string {
	switch name {
	case "spawn_agent":
		return "派出 " + firstNonEmpty(str(in["task_name"]), str(in["agent_type"]), "子 Agent")
	case "followup_task":
		return "追加任务给 " + firstNonEmpty(str(in["target"]), "子 Agent")
	case "send_message":
		return "发消息给 " + firstNonEmpty(str(in["target"]), "子 Agent")
	case "wait", "wait_agent":
		return "等待子 Agent"
	case "list_agents":
		return "查看团队"
	case "interrupt_agent":
		return "打断 " + firstNonEmpty(str(in["target"]), "子 Agent")
	case "sleep":
		return "等待"
	case "request_user_input", "request_user_input_async":
		return "向你提问"
	case "update_plan":
		return "更新计划"
	case "exec_command", "shell":
		return describeCommand(firstNonEmpty(str(in["cmd"]), commandText(in["command"])))
	}
	return name
}

func claudeToolActivity(name string, in object) string {
	path := func(key string) string { return filepath.Base(str(in[key])) }
	switch name {
	case "Bash":
		return describeCommand(str(in["command"]))
	case "Read":
		return "读 " + path("file_path")
	case "Edit", "MultiEdit", "Write":
		return "改 " + path("file_path")
	case "NotebookEdit":
		return "改 " + path("notebook_path")
	case "Grep":
		return "搜 " + str(in["pattern"])
	case "Glob":
		return "找 " + str(in["pattern"])
	case "Agent", "Task":
		return "派出 " + firstNonEmpty(str(in["description"]), str(in["subagent_type"]), "子 Agent")
	case "WebFetch":
		if u, err := url.Parse(str(in["url"])); err == nil && u.Host != "" {
			return "读网页 " + u.Host
		}
		return "读网页"
	case "WebSearch":
		return "搜索 " + str(in["query"])
	case "TodoWrite", "TaskCreate", "TaskUpdate":
		return "更新任务"
	case "AskUserQuestion":
		return "向你提问"
	case "ExitPlanMode":
		return "提交计划"
	case "Skill":
		return "使用技能 " + str(in["skill"])
	case "Workflow":
		return workflowActivity(in)
	}
	if server, tool, ok := strings.Cut(strings.TrimPrefix(name, "mcp__"), "__"); ok && strings.HasPrefix(name, "mcp__") {
		return server + " · " + tool
	}
	return name
}

// webSearchRan reads a WebSearch tool result record: Claude Code puts the
// tool's own result in toolUseResult (tool_use_result in stream-json), whose
// searchCount says how many searches the tool really ran. Routed models
// answer some calls with searchCount 0 and text the model
// wrote itself (FT101-01). known is false when the field is missing.
func webSearchRan(record object) (ran, known bool) {
	result := obj(record["toolUseResult"])
	if result == nil {
		result = obj(record["tool_use_result"])
	}
	n, known := result["searchCount"].(float64)
	return n > 0, known
}

// EmptySearchNote is the line that follows a task's result when n of its
// WebSearch calls ran no search.
func EmptySearchNote(n int) string {
	return fmt.Sprintf("（Argo 提示：这次任务有 %d 次 WebSearch 没有真正搜索，返回的是模型自己写的文字，相关结论需要另外核实）", n)
}

// claudeBashWait is how long a Bash call may legitimately run and the sleep
// it starts with (EX1-02). Claude ends the call at its timeout parameter
// (milliseconds); the command may declare longer itself (sleep 900, a wait's
// --timeout), so the longer of the two counts.
func claudeBashWait(in object) (expect, sleep time.Duration) {
	var limit time.Duration
	switch v := in["timeout"].(type) {
	case float64:
		limit = time.Duration(v) * time.Millisecond
	case string:
		if ms, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			limit = time.Duration(ms) * time.Millisecond
		}
	}
	if bg, _ := in["run_in_background"].(bool); bg {
		return 0, 0 // returns at once; the shell runs on in the background
	}
	w := waitOf(str(in["command"]))
	return max(limit, w.Declared, 0), w.Sleep
}

// claudePermission is the text of a permission prompt and its risk
// (model.Ask.Risk). It says what the call would do in the user's words, with
// the command or path itself: the user may approve it from a notification or
// the menu bar without seeing the terminal (v1.25 #2, #7; FT4-01). cwd is the
// session's directory; a write outside its project is destructive.
func claudePermission(name string, in object, cwd string) (string, string) {
	text, risk := "", effect{}
	switch name {
	case "Bash":
		if c := strings.TrimSpace(str(in["command"])); c != "" {
			text, risk = "要执行："+commandSummary(c), commandEffects(c)
		}
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		if p := firstNonEmpty(str(in["file_path"]), str(in["notebook_path"])); p != "" {
			shown, inside := projectRelative(p, cwd)
			text = "要写入：" + shown
			if !inside && !underTemp(absPath(p, cwd)) {
				risk = effect{effectDestructive, "写项目外的文件"}
			}
		}
	case "Read":
		if p := str(in["file_path"]); p != "" {
			shown, _ := projectRelative(p, cwd)
			text = "要读取：" + shown
		}
	case "WebFetch":
		if u, err := url.Parse(str(in["url"])); err == nil && u.Host != "" {
			text = "要访问：" + u.Host + u.EscapedPath() // the query may hold a token
		}
	case "ExitPlanMode":
		// FT76-01: Claude asks to approve the plan it wrote; its first line
		// is the plan's title. Without a plan the dialog only asks to leave
		// plan mode.
		for _, line := range strings.Split(str(in["plan"]), "\n") {
			if title := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#")); title != "" {
				return "批准计划：" + title, ""
			}
		}
		return "批准退出计划模式", ""
	}
	if text == "" {
		return claudeToolActivity(name, in), ""
	}
	switch risk.Kind {
	case effectDestructive:
		text = "⚠ 危险：" + risk.What + " · " + text
	case effectExternal:
		text = "对外：" + risk.What + " · " + text
	}
	return text, risk.Kind
}

func absPath(p, cwd string) string {
	if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	return filepath.Clean(p)
}

// projectRelative shows path relative to the project that holds cwd (the
// nearest directory with .git, or cwd itself) and reports that it is
// inside. Symbolic links are compared resolved, so /tmp and /private/tmp on
// macOS are the same place.
func projectRelative(path, cwd string) (string, bool) {
	path = absPath(path, cwd)
	if cwd == "" || !filepath.IsAbs(cwd) {
		return path, false
	}
	root := projectRoot(filepath.Clean(cwd))
	if rel, err := filepath.Rel(root, path); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
		return rel, true
	}
	if rel, err := filepath.Rel(resolved(root), resolved(path)); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
		return rel, true
	}
	return path, false
}

func projectRoot(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if isGitDir(filepath.Join(d, ".git")) {
			return d
		}
		if filepath.Dir(d) == d {
			return dir
		}
	}
}

// isGitDir reports a repository's .git: a directory with HEAD, or a linked
// worktree's "gitdir:" file. A stray empty .git (seen in /tmp) is not one.
func isGitDir(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	if info.IsDir() {
		_, err := os.Stat(filepath.Join(path, "HEAD"))
		return err == nil
	}
	if !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var buf [len("gitdir:")]byte
	_, err = io.ReadFull(f, buf[:])
	return err == nil && string(buf[:]) == "gitdir:"
}

// resolved is path with symbolic links resolved; a part that does not exist
// yet (a file about to be written) is kept as written below its nearest
// existing parent.
func resolved(path string) string {
	rest := ""
	for d := path; ; d = filepath.Dir(d) {
		if r, err := filepath.EvalSymlinks(d); err == nil {
			return filepath.Join(r, rest)
		}
		if filepath.Dir(d) == d {
			return path
		}
		rest = filepath.Join(filepath.Base(d), rest)
	}
}

// codexAsk reads request_user_input arguments: questions with a title (or
// question) and optional options that are strings or {label} objects.
func codexAsk(in object, at time.Time, async bool) *model.Ask {
	ask := askOf(arr(in["questions"]), at, func(q object) model.AskItem {
		item := model.AskItem{Text: model.Clip(model.Clean(firstNonEmpty(str(q["title"]), str(q["question"]), str(q["header"]))), maxAskText)}
		opts := arr(q["options"])
		if len(opts) > maxAskOptions {
			opts = opts[:maxAskOptions]
		}
		for _, o := range opts {
			if label := firstNonEmpty(str(o), str(obj(o)["label"])); label != "" {
				if async {
					// The live panel compares the full numbered rows, including
					// indentation. Divide the existing question budget across
					// the actual choices so a wrapped label need not be clipped.
					label = model.Clip(model.Clean(label), maxAskOptions*maxOptionLabel/len(opts))
				} else {
					label = model.Clip(model.OneLine(label), maxOptionLabel)
				}
				item.Options = append(item.Options, label)
				item.OptionNotes = append(item.OptionNotes, optionNote(o))
			}
		}
		item.OptionNotes = notesOrNil(item.OptionNotes)
		return item
	})
	if ask != nil {
		ask.Async = async
	}
	return ask
}

const (
	// maxOptionPreview bounds one AskUserQuestion option preview in runes.
	maxOptionPreview         = 4096
	maxOptionPreviewRawBytes = maxOptionPreview * 16
	maxAskPreviewRunes       = 32768
	maxAskQuestions          = 16
	maxAskOptions            = 32
	maxAskText               = 65536
	maxOptionLabel           = 200
)

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && cut > maxBytes-4 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut]
}

// optionNote is the description a dialog shows under one option (FT76-02).
func optionNote(o any) string {
	return model.Clip(model.OneLine(truncateUTF8Bytes(str(obj(o)["description"]), 4096)), 200)
}

// optionPreview is the multi-line preview a dialog shows for one option,
// preserving \n and \t while stripping other control characters.
func optionPreview(o any, budget *int) string {
	if budget != nil && *budget <= 0 {
		return ""
	}
	raw := truncateUTF8Bytes(str(obj(o)["preview"]), maxOptionPreviewRawBytes)
	if raw == "" {
		return ""
	}
	clean := model.Clean(strings.ReplaceAll(raw, "\r\n", "\n"))
	if strings.TrimSpace(clean) == "" {
		return ""
	}
	limit := maxOptionPreview
	if budget != nil && *budget < limit {
		limit = *budget
	}
	clipped := model.Clip(clean, limit)
	if budget != nil {
		*budget -= len([]rune(clipped))
	}
	return clipped
}

// notesOrNil keeps option notes only when at least one option has one.
func notesOrNil(notes []string) []string {
	for _, n := range notes {
		if n != "" {
			return notes
		}
	}
	return nil
}

func claudeAsk(in object, at time.Time) *model.Ask {
	previewBudget := maxAskPreviewRunes
	return askOf(arr(in["questions"]), at, func(q object) model.AskItem {
		multi, _ := q["multiSelect"].(bool)
		item := model.AskItem{Text: model.Clip(model.Clean(firstNonEmpty(str(q["question"]), str(q["header"]))), maxAskText), Multi: multi}
		opts := arr(q["options"])
		if len(opts) > maxAskOptions {
			opts = opts[:maxAskOptions]
		}
		for _, o := range opts {
			if label := firstNonEmpty(str(obj(o)["label"]), str(o)); label != "" {
				item.Options = append(item.Options, model.Clip(model.OneLine(label), maxOptionLabel))
				item.OptionNotes = append(item.OptionNotes, optionNote(o))
				item.OptionPreviews = append(item.OptionPreviews, optionPreview(o, &previewBudget))
			}
			// Claude's own test: !multiSelect && options.some(o => o.preview !== undefined).
			if _, ok := obj(o)["preview"]; ok && !multi {
				item.Preview = true
			}
		}
		item.OptionNotes = notesOrNil(item.OptionNotes)
		item.OptionPreviews = notesOrNil(item.OptionPreviews)
		return item
	})
}

// askOf is the Ask of a question request: the first question's fields (its
// text notes how many follow) and, when there are several, every question in
// order (FT76-04).
func askOf(questions []any, at time.Time, item func(object) model.AskItem) *model.Ask {
	if len(questions) == 0 {
		return nil
	}
	totalQuestions := len(questions)
	if len(questions) > maxAskQuestions {
		questions = questions[:maxAskQuestions]
	}
	items := make([]model.AskItem, len(questions))
	for i, q := range questions {
		items[i] = item(obj(q))
	}
	first := items[0]
	ask := &model.Ask{Kind: "question", Text: first.Text, Options: first.Options, OptionNotes: first.OptionNotes,
		OptionPreviews: first.OptionPreviews, Multi: first.Multi, Preview: first.Preview, Questions: totalQuestions, At: at}
	if totalQuestions > 1 {
		ask.Text += fmt.Sprintf("（另有 %d 个问题）", totalQuestions-1)
		ask.Items = items
	}
	if strings.TrimSpace(ask.Text) == "" {
		return nil
	}
	return ask
}

// claudeChanges returns the files a successful Edit, MultiEdit, Write or
// NotebookEdit call changes, with line counts from its own input.
func claudeChanges(name string, in object, at time.Time) []model.Change {
	switch name {
	case "Edit":
		return []model.Change{{Path: str(in["file_path"]), Kind: "update", Added: lineCount(str(in["new_string"])), Removed: lineCount(str(in["old_string"])), At: at}}
	case "MultiEdit":
		c := model.Change{Path: str(in["file_path"]), Kind: "update", At: at}
		for _, e := range arr(in["edits"]) {
			c.Added += lineCount(str(obj(e)["new_string"]))
			c.Removed += lineCount(str(obj(e)["old_string"]))
		}
		return []model.Change{c}
	case "Write":
		return []model.Change{{Path: str(in["file_path"]), Kind: "write", Added: lineCount(str(in["content"])), At: at}}
	case "NotebookEdit":
		return []model.Change{{Path: str(in["notebook_path"]), Kind: "update", At: at}}
	}
	return nil
}

// diffCounts counts added and removed lines of a unified diff body.
func diffCounts(diff string) (added, removed int) {
	for len(diff) > 0 {
		line := diff
		if i := strings.IndexByte(diff, '\n'); i >= 0 {
			line = diff[:i]
			diff = diff[i+1:]
		} else {
			diff = ""
		}
		if len(line) == 0 {
			continue
		}
		switch line[0] {
		case '+':
			if !strings.HasPrefix(line, "+++") {
				added++
			}
		case '-':
			if !strings.HasPrefix(line, "---") {
				removed++
			}
		}
	}
	return added, removed
}

func lineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(strings.TrimSuffix(s, "\n"), "\n") + 1
}

func countMore(first string, n int) string {
	if n > 1 {
		return fmt.Sprintf("%s 等 %d 项", first, n)
	}
	return first
}

func commandText(v any) string {
	if s := str(v); s != "" {
		return s
	}
	var parts []string
	for _, p := range arr(v) {
		parts = append(parts, str(p))
	}
	// ["bash", "-lc", "script"] shows the script itself.
	if len(parts) == 3 && (parts[1] == "-lc" || parts[1] == "-c") {
		return parts[2]
	}
	return strings.Join(parts, " ")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// noteCommandEffect records command's outside or irreversible effect, if it
// has one, as the effect of call id.
func noteCommandEffect(a *model.Agent, id, command string, at time.Time) {
	if e := commandEffects(command); e.Kind != "" {
		a.AddEffect(model.Effect{ID: id, At: at, Kind: e.Kind, What: e.What, Text: commandSummary(command)})
	}
}

// commandSummary is a command as shown to the user: one line, secrets
// masked, at most 120 characters.
func commandSummary(command string) string {
	return model.Clip(model.OneLine(redactCommand(strings.TrimSpace(command))), 120)
}
