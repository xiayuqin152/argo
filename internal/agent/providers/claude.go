package providers

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// claudeProjectPathMax is Claude Code's limit on a project directory name.
const claudeProjectPathMax = 200

// ClaudeProjectPath is the name Claude Code gives a working directory under
// <config>/projects: every UTF-16 code unit that is not an ASCII letter or
// digit becomes "-" (an emoji is two), and a name longer than 200 is cut there
// and gets "-" plus the base-36 absolute value of the directory's Java-style
// 31-multiplier int32 hash over its UTF-16 code units (checked against
// `claude purge --dry-run` of 2.1.289).
func ClaudeProjectPath(cwd string) string {
	units := utf16.Encode([]rune(cwd))
	name := make([]byte, len(units))
	var hash int32
	for i, u := range units {
		hash = hash*31 + int32(u)
		if u < 128 && (u >= '0' && u <= '9' || u >= 'a' && u <= 'z' || u >= 'A' && u <= 'Z') {
			name[i] = byte(u)
		} else {
			name[i] = '-'
		}
	}
	if len(name) <= claudeProjectPathMax {
		return string(name)
	}
	abs := int64(hash)
	if abs < 0 {
		abs = -abs
	}
	return string(name[:claudeProjectPathMax]) + "-" + strconv.FormatInt(abs, 36)
}

// ClaudeTranscriptPath is where session id's transcript is: under whichever
// project directory holds it, else where Claude Code will create it for cwd.
// The directory name is only a guess for a session not written yet.
func ClaudeTranscriptPath(home, cwd, id string) string {
	direct := filepath.Join(home, "projects", ClaudeProjectPath(cwd), id+".jsonl")
	if _, err := os.Stat(direct); err == nil || id == "" {
		return direct
	}
	if found, _ := filepath.Glob(filepath.Join(home, "projects", "*", id+".jsonl")); len(found) > 0 {
		sort.Strings(found)
		return found[0]
	}
	return direct
}

func claudeHome(m model.Manifest) string {
	if m.NativeHome != "" {
		return m.NativeHome
	}
	if h := os.Getenv("CLAUDE_CONFIG_DIR"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".claude")
}

// claudeSession is the accumulated state of one run's native transcripts.
type claudeSession struct {
	readContext context.Context // only for this load, including newly discovered subs
	readSource  func(context.Context, *os.File) io.Reader
	path        string
	since       time.Time // the launch: hook failures before it belong to earlier runs
	// argoHooks are the hook commands this run registered (its observer
	// plugin's hooks.json), read once (FT68-01).
	argoHooks map[string]bool
	root      model.Agent
	base      model.Snapshot // delegations, notifications and task updates from the main transcript
	links     map[string]string
	main      *claudeFile
	subs      map[string]*claudeSub
	runs      map[string]*claudeWorkflowRun // Workflow runs by run id (FT99-01)
	wfRootMod time.Time                     // cached mtime of subagents/workflows
	wfRunIDs  []string                      // cached wf_* directory names under subagents/workflows
}

type claudeSub struct {
	file        *claudeFile
	agent       model.Agent
	metaRead    bool
	metaMissing bool
	metaDirMod  time.Time
	meta        claudeSubMeta
}

type claudeSubMeta struct {
	Description   string `json:"description"`
	AgentType     string `json:"agentType"`
	ParentAgentID string `json:"parentAgentId"`
	SpawnDepth    int    `json:"spawnDepth"`
	Model         string `json:"model"`
}

// claudeFile is one transcript's read position and the tool calls it has
// opened, so a later poll continues after the records already applied.
type claudeFile struct {
	jsonl             jsonlFile
	toolTitles        map[string]string
	taskUpdates       map[string]object
	edits             map[string][]model.Change // file edits waiting for their tool result
	asks              map[string]bool           // AskUserQuestion calls waiting for an answer
	launchCalls       map[string]string         // commands starting an external task, waiting for output: their runner's CLI
	ephemeralCalls    map[string]ephemeralCall  // ephemeral-env CLI commands waiting for output
	launches          []externalLaunch
	dispatchCalls     map[string]bool // calls handing out work (FT173-01)
	backgroundCalls   map[string]model.BackgroundTask
	calls             map[string]string    // open tool call id -> its activity (FT7-03)
	shellCalls        map[string]shellCall // Bash calls waiting for their result: what ran, where
	stopCalls         map[string]string
	backgroundChanges map[string]time.Time
	searches          map[string]model.Entry // WebSearch calls waiting for their result: step text and call time
	// Native title records written by Claude Code itself (v1.22).
	claudeTitles
	// created is the earliest record instant seen for this transcript.
	created time.Time
	plan    claudePlan
	// replied is set by an assistant record of the current turn; a manual
	// /compact runs as a turn of its own with none.
	replied bool
	// rules are the instruction files the CLI put into the context in the
	// order it first read them, each with its last read (FT77-01).
	rules []model.RuleFile
	// hookFailures are the transcript's hook_non_blocking_error records at or
	// after hookSince, by hook command (FT68-01).
	hookSince    time.Time
	hookFailures map[string]*claudeHookFailures
	// replyID is the native message Agent.Reply was taken from (FT70-03).
	replyID string
	// Workflow calls by tool use id, and by the run id their result named.
	workflowCalls, workflowRuns map[string]claudeWorkflowCall
	// workflowTasks maps Workflow taskId -> runId; workflowStates tracks
	// transcript-level settlements (task-notification, TaskStop).
	workflowTasks  map[string]string
	workflowStates map[string]claudeWorkflowState
	// asyncAgents tracks subagent IDs launched asynchronously by this file.
	asyncAgents map[string]bool
	// launchedBackground tracks background task IDs returned by this file's tool results.
	launchedBackground map[string]bool
	// seenCommands deduplicates user prompts across uuid/source_uuid/delivery_id.
	seenCommands map[string]bool
}

type claudeHookFailures struct {
	count int
	last  model.HookFailure
}

func newClaudeFile(path string) *claudeFile {
	return &claudeFile{jsonl: jsonlFile{path: path, maxSize: 32 << 20, acceptLarge: claudeLargeRecord}, toolTitles: map[string]string{}, taskUpdates: map[string]object{}, edits: map[string][]model.Change{}, asks: map[string]bool{}, launchCalls: map[string]string{}, dispatchCalls: map[string]bool{}, ephemeralCalls: map[string]ephemeralCall{}, backgroundCalls: map[string]model.BackgroundTask{}, calls: map[string]string{}, shellCalls: map[string]shellCall{}, stopCalls: map[string]string{}, backgroundChanges: map[string]time.Time{}, searches: map[string]model.Entry{}, workflowTasks: map[string]string{}, workflowStates: map[string]claudeWorkflowState{}, asyncAgents: map[string]bool{}, launchedBackground: map[string]bool{}}
}

func newClaudeSession(path string, root model.Agent, since time.Time) *claudeSession {
	main := newClaudeFile(path)
	main.hookSince = since
	return &claudeSession{path: path, since: since, root: root, base: model.Snapshot{Agents: []model.Agent{root}}, links: map[string]string{}, main: main, subs: map[string]*claudeSub{}}
}

// claudeRecord skips records other than conversation turns without decoding them.
func claudeRecord(prefix []byte) bool {
	t := append(leadingTypes(prefix, claudeAttachmentDescend), "")
	switch t[0] {
	case "", "assistant", "user", "system", "queue-operation":
		return true
	case "custom-title", "ai-title", "summary":
		// Session titles kept by the CLI itself; no conversation content.
		return true
	case "attachment":
		// Newer Claude Code delivers background completions mid-turn as a
		// queued command, the instruction files it reads as instructions /
		// nested_memory (FT77-01) and failed hooks (FT68-01); other
		// attachments (prompt snapshots) are skipped.
		return t[1] == "" || t[1] == "queued_command" || t[1] == "instructions" || t[1] == "nested_memory" || t[1] == "hook_non_blocking_error"
	}
	return false
}

// ClaudeRunTranscript is the lead transcript a Claude run reads now (its
// current session, see BindExplicit); "" before the session has an id.
func ClaudeRunTranscript(m model.Manifest) string { return claudeTranscript(m, BindExplicit(m)) }

func claudeTranscript(m model.Manifest, binding Binding) string {
	if binding.Transcript == "" && binding.SessionID != "" {
		return ClaudeTranscriptPath(claudeHome(m), m.CWD, binding.SessionID)
	}
	return binding.Transcript
}

func loadClaude(m model.Manifest, s *model.Snapshot, state *runState, ctx context.Context) {
	binding := BindExplicit(m)
	path := claudeTranscript(m, binding)
	if path == "" {
		s.Source = "Waiting for the native session to start"
		return
	}
	s.Agents[0].ID = binding.SessionID
	s.Agents[0].Source = path
	s.Source = path
	after := time.Time{}
	if m.ForkSourceID != "" {
		after = m.Created
	}
	c := state.claude
	if c == nil || c.path != path {
		if c != nil && state.keep {
			state.rebuild = true // rebound: the new session is read from its start elsewhere
			return
		}
		c = newClaudeSession(path, s.Agents[0], m.Created)
		c.main.jsonl.mark = state.mark(func() *model.Agent { return &c.root })
	}
	err := c.main.parseContext(ctx, &c.root, &c.base, c.links, after)
	if errors.Is(err, errTruncated) {
		if state.keep {
			state.rebuild = true
			return
		}
		c = newClaudeSession(path, s.Agents[0], m.Created)
		c.main.jsonl.mark = state.mark(func() *model.Agent { return &c.root })
		err = c.main.parseContext(ctx, &c.root, &c.base, c.links, after)
	}
	state.claude = c
	if ctx != nil && ctx.Err() != nil {
		return
	}
	c.readContext = ctx
	defer func() { c.readContext = nil }()
	s.Title = c.main.claudeTitles.title()
	s.TitleManual = c.main.customTitle != ""
	if m.ForkSourceID != "" {
		// A fork is a new session; its manifest creation is authoritative even
		// when inherited records carry older timestamps.
		s.Created = m.Created
	} else if !c.main.created.IsZero() {
		s.Created = c.main.created
	}
	s.Agents = cloneAgents(c.base.Agents)
	s.Agents[0] = cloneAgents([]model.Agent{c.root})[0]
	s.Rules = slices.Clone(c.main.rules)
	s.Tasks = slices.Clone(c.base.Tasks)
	if os.IsNotExist(err) {
		s.Source = "Waiting for Claude's first message"
	} else if err != nil {
		s.Warnings = append(s.Warnings, "主会话记录："+err.Error())
	} else {
		s.Observed = true
	}
	// Native subagent transcripts live below this exact root session directory.
	dir := filepath.Join(filepath.Dir(path), strings.TrimSuffix(filepath.Base(path), ".jsonl"), "subagents")
	var subDirMod time.Time
	if dirInfo, statErr := os.Stat(dir); statErr == nil && dirInfo.IsDir() {
		subDirMod = dirInfo.ModTime()
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		s.Warnings = append(s.Warnings, "子 Agent 记录："+err.Error())
	}
	for _, e := range entries {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		if e.IsDir() || !strings.HasPrefix(e.Name(), "agent-") || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(e.Name(), "agent-"), ".jsonl")
		c.readSub(s, id, filepath.Join(dir, e.Name()), subDirMod)
	}
	// Workflow runs keep their agents one level deeper (FT99-01).
	if ctx != nil && ctx.Err() != nil {
		return
	}
	c.readWorkflows(s, filepath.Dir(dir))
	if ctx != nil && ctx.Err() != nil {
		return
	}
	readHooks(m, s, &state.hooks)
	c.main.reconcileBackground(&s.Agents[0], state.hooks.events)
	c.settleWorkflows(s, state.hooks.events)
	s.HookFailure, s.UserHookFailures = c.hookFailures(m, state.hooks.events)
	loadClaudeTasks(m, s)
	launches := slices.Clone(c.main.launches)
	for _, sub := range c.subs {
		launches = append(launches, sub.file.launches...)
	}
	state.launches = launches
	if state.external == nil {
		state.external = map[string]*externalTask{}
	}
	loadTasks(m, s, &state.tasks)
	if ctx != nil && ctx.Err() != nil {
		return
	}
	loadExternal(s, launches, state.external, externalHome())
}

// readSub parses a subagent transcript into c.subs[id] and merges it into s.
func (c *claudeSession) readSub(s *model.Snapshot, id, source string, dirMod time.Time) {
	sub := c.subs[id]
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if sub == nil {
			sub = &claudeSub{file: newClaudeFile(source), agent: model.Agent{ID: id, ParentID: s.Agents[0].ID, Kind: "subagent", Status: model.Unknown, Source: source}}
			sub.file.hookSince = c.since
		}
		if c.readSource != nil {
			sub.file.jsonl.reader = c.readSource
		}
		err = sub.file.parseContext(c.readContext, &sub.agent, nil, c.links, time.Time{})
		if !errors.Is(err, errTruncated) {
			break
		}
		sub = nil
	}
	c.subs[id] = sub
	if c.readContext != nil && c.readContext.Err() != nil {
		return
	}
	if err != nil {
		s.Warnings = append(s.Warnings, "子 Agent "+model.Clip(id, 12)+"："+err.Error())
	}
	if !sub.metaRead && (!sub.metaMissing || (!dirMod.IsZero() && !dirMod.Equal(sub.metaDirMod))) {
		metaPath := strings.TrimSuffix(source, ".jsonl") + ".meta.json"
		b, readErr := os.ReadFile(metaPath)
		if readErr == nil {
			var meta claudeSubMeta
			if json.Unmarshal(b, &meta) == nil {
				sub.meta = meta
				sub.metaRead = true
				sub.metaMissing = false
			}
		} else if os.IsNotExist(readErr) {
			sub.metaMissing = true
			sub.metaDirMod = dirMod
		}
	}
	c.mergeSub(s, id, sub)
}

func (c *claudeSession) mergeSub(s *model.Snapshot, id string, sub *claudeSub) {
	if sub == nil {
		return
	}
	a := cloneAgents([]model.Agent{sub.agent})[0]
	a.Name = id
	if title := c.links[id]; title != "" {
		a.Name = title
		a.Task = title
	}
	if sub.metaRead {
		if desc := model.Clip(model.OneLine(sub.meta.Description), 100); desc != "" {
			if a.Name == id || a.Name == "" {
				a.Name = desc
			}
			if a.Task == "" {
				a.Task = desc
			}
		}
		if kind := model.Clip(model.OneLine(sub.meta.AgentType), 60); kind != "" {
			a.Kind = kind
		}
		if sub.meta.ParentAgentID != "" {
			a.ParentID = sub.meta.ParentAgentID
		}
		if a.Usage.Model == "" && sub.meta.Model != "" {
			a.Usage.Model = model.Clip(model.OneLine(sub.meta.Model), 120)
		}
	}
	if existing := agentByID(s, id); existing != nil {
		old := *existing
		if old.Task != "" {
			a.Task = old.Task
		}
		if old.Name != "" && old.Name != id {
			a.Name = old.Name
		}
		if !old.StatusAt.Before(a.StatusAt) && old.Status != model.Unknown {
			a.Status = old.Status
			a.StatusAt = old.StatusAt
		}
		*existing = a
	} else {
		s.Agents = append(s.Agents, a)
	}
}

func cloneAgents(agents []model.Agent) []model.Agent {
	agents = slices.Clone(agents)
	for i := range agents {
		agents[i] = agents[i].Clone()
	}
	return agents
}

func parseClaude(path string, agent *model.Agent, s *model.Snapshot, links map[string]string) error {
	return newClaudeFile(path).parse(agent, s, links, time.Time{})
}

// parse applies records appended since the last call. s receives delegations
// and task updates of a main transcript; it is nil for subagent transcripts.
func (f *claudeFile) parse(agent *model.Agent, s *model.Snapshot, links map[string]string, after time.Time) error {
	return f.jsonl.read(claudeRecord, func(o object) { f.applyRecord(o, agent, s, links, after) })
}

func (f *claudeFile) parseContext(ctx context.Context, agent *model.Agent, s *model.Snapshot, links map[string]string, after time.Time) error {
	f.jsonl.ctx = ctx
	defer func() { f.jsonl.ctx = nil }()
	return f.parse(agent, s, links, after)
}

// claudeTitles keeps the native precedence for both managed and hand-started
// sessions. A later AI title or summary cannot erase a CLI custom title.
type claudeTitles struct {
	customTitle, aiTitle, summaryTitle string
}

func (t *claudeTitles) apply(o object) bool {
	var dst *string
	var key string
	switch str(o["type"]) {
	case "custom-title":
		dst, key = &t.customTitle, "customTitle"
	case "ai-title":
		dst, key = &t.aiTitle, "aiTitle"
	case "summary":
		dst, key = &t.summaryTitle, "summary"
	default:
		return false
	}
	if title := model.TitleLine(str(o[key])); title != "" {
		*dst = title
	}
	return true
}

func (t *claudeTitles) title() string {
	return firstNonEmpty(t.customTitle, t.aiTitle, t.summaryTitle)
}

// noteRule keeps where, which kind and when of one instruction file; the
// text itself is not kept.
func (f *claudeFile) noteRule(file object, at time.Time) {
	path := str(file["path"])
	if path == "" {
		return
	}
	r := model.RuleFile{Path: path, Kind: str(file["type"]), Bytes: len(str(file["content"])), Read: at}
	if i := slices.IndexFunc(f.rules, func(x model.RuleFile) bool { return x.Path == path }); i >= 0 {
		f.rules[i] = r
		return
	}
	f.rules = append(f.rules, r)
}

// noteRuleReread counts a Read tool result as a new read of a rule file when
// it returned the whole file (BG140-02): the Agent then works with the text
// on disk at that time. A partial Read (offset/limit) is not a reread.
func (f *claudeFile) noteRuleReread(result object, at time.Time) {
	file := obj(result["file"])
	if file == nil || str(result["type"]) != "text" {
		return
	}
	start, _ := file["startLine"].(float64)
	num, _ := file["numLines"].(float64)
	total, _ := file["totalLines"].(float64)
	if start != 1 || num < total {
		return
	}
	path := str(file["filePath"])
	if i := slices.IndexFunc(f.rules, func(x model.RuleFile) bool { return x.Path == path }); i >= 0 && at.After(f.rules[i].Read) {
		f.rules[i].Read, f.rules[i].Bytes = at, len(str(file["content"]))
	}
}

// applyRecord is shared by native history and the exact per-execution stream.
func (f *claudeFile) applyRecord(o object, agent *model.Agent, s *model.Snapshot, links map[string]string, after time.Time) {
	toolTitles := f.toolTitles
	taskUpdates := f.taskUpdates
	first := claudeRecordTime(o)
	if !first.IsZero() && (after.IsZero() || !first.Before(after)) && (f.created.IsZero() || first.Before(f.created)) {
		f.created = first
	}
	role := str(o["type"])
	if f.claudeTitles.apply(o) {
		return
	}
	if role == "queue-operation" {
		if str(o["operation"]) != "enqueue" {
			return
		}
		stamp := claudeRecordTime(o)
		if !after.IsZero() && (stamp.IsZero() || stamp.Before(after)) {
			return
		}
		text := str(o["content"])
		if text == "" {
			text = contentText(o["content"])
		}
		if n, ok := parseClaudeNotification(text); ok {
			f.applyQueuedNotification(agent, s, n, stamp)
		}
		return
	}
	if role == "attachment" {
		att := obj(o["attachment"])
		switch str(att["type"]) {
		case "instructions":
			// Session start and compaction: CLAUDE.md files and memory indexes.
			for _, file := range arr(att["files"]) {
				f.noteRule(obj(file), when(o["timestamp"]))
			}
			return
		case "nested_memory":
			// A CLAUDE.md below the start directory, read when the session
			// first touches a file there.
			f.noteRule(obj(att["content"]), when(o["timestamp"]))
			return
		case "hook_non_blocking_error":
			f.hookFailed(att, when(o["timestamp"]))
			return
		}
		if str(att["type"]) == "queued_command" && str(att["commandMode"]) == "task-notification" && str(nested(att["origin"], "kind")) == "task-notification" {
			stamp := claudeRecordTime(o)
			if !after.IsZero() && (stamp.IsZero() || stamp.Before(after)) {
				return
			}
			text := str(att["prompt"])
			if n, ok := parseClaudeNotification(text); ok {
				f.settleWorkflowNotification(n, stamp)
			}
			if s != nil {
				applyClaudeNotification(s, agent.ID, text, stamp)
			}
			f.endBackground(agent, text, stamp)
			return
		}
		if p, ok := claudeQueuedPrompt(o); ok {
			stamp := claudeRecordTime(o)
			if !after.IsZero() && (stamp.IsZero() || stamp.Before(after)) {
				return
			}
			if !f.noteCommand(o) {
				return
			}
			agent.Note(stamp)
			nativeID := claudePromptID(o)
			if p.persona {
				agent.Wakeup = nil
				if !p.stop {
					agent.UserTurns = model.AddUserTurn(agent.UserTurns, model.Entry{Time: stamp, Text: p.text, NativeID: nativeID})
					if s != nil && agent.Task == "" && p.text != "" {
						agent.Task = promptTitle(p.text)
					}
				} else {
					if agent.Ask != nil && !agent.Ask.At.After(stamp) {
						agent.Ask = nil
					}
					f.asks = map[string]bool{}
				}
				agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: "user", Text: p.text, NativeID: nativeID})
			} else {
				addClaudeImages(agent, att["prompt"], model.Entry{Time: stamp, Role: "user", NativeID: nativeID})
				addUserTurn(agent, nativeID, p.text, stamp, p.images)
				agent.Wakeup = nil
				if s != nil && agent.Task == "" && p.text != "" {
					agent.Task = promptTitle(p.text)
				}
				if text := str(att["prompt"]); text != "" && !isHarnessInjectedUserText(text) && !strings.HasPrefix(strings.TrimSpace(text), "# AGENTS.md") {
					agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: "user", Text: text, NativeID: nativeID})
				}
				for _, chunk := range arr(att["prompt"]) {
					c := obj(chunk)
					if str(c["type"]) == "text" {
						t := str(c["text"])
						if !isHarnessInjectedUserText(t) && !strings.HasPrefix(strings.TrimSpace(t), "# AGENTS.md") {
							agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: "user", Text: t, NativeID: nativeID})
						}
					}
				}
			}
			model.SetAgentStatus(agent, model.Active, stamp)
			f.replied = false
		}
		return
	}
	if role != "assistant" && role != "user" && role != "system" {
		return
	}
	stamp := when(o["timestamp"])
	if role == "user" {
		f.noteRuleReread(obj(o["toolUseResult"]), stamp) // a fork's inherited reread is in its context too
	}
	if !after.IsZero() && (stamp.IsZero() || stamp.Before(after)) {
		return
	}
	agent.Note(stamp)
	message := obj(o["message"])
	nativeID := str(o["uuid"])
	if role == "assistant" {
		f.replied = true
		// The CLI tries the primary again at each user turn; its answer
		// ends the fallback.
		if agent.Fallback.From != "" && str(message["model"]) == agent.Fallback.From {
			agent.Fallback = model.ModelFallback{}
		}
	}
	if role == "system" {
		switch str(o["subtype"]) {
		case "turn_duration":
			// Written after every interactive turn, also right after an API
			// error: it completes a running turn and never hides a failure.
			if agent.ParentID == "" && agent.Status == model.Active {
				model.SetAgentStatus(agent, model.Done, stamp)
			}
		case "compact_boundary":
			agent.Usage.Compactions++
			// A manual /compact is not followed by any turn-end record; once
			// its boundary is written the CLI is back at the prompt. An
			// automatic compaction continues the turn it interrupted.
			if str(nested(o["compactMetadata"], "trigger")) == "manual" && agent.Status == model.Active && !f.replied {
				model.SetAgentStatus(agent, model.Done, stamp)
			}
		case "model_fallback":
			// --fallback-model (FT150-01): the request went to the next model.
			agent.Fallback = model.ModelFallback{From: str(o["originalModel"]), To: str(o["fallbackModel"]), Trigger: str(o["trigger"]), At: stamp}
		case "scheduled_task_fire":
			agent.Wakeup = nil
			model.SetAgentStatus(agent, model.Active, stamp)
			f.replied = false
		case "api_error":
			// Claude Code writes one of these per retry of a failed request;
			// the last retry is the turn's failure. Earlier ones keep working.
			attempt, _ := o["retryAttempt"].(float64)
			limit, _ := o["maxRetries"].(float64)
			if limit > 0 && attempt >= limit {
				text := firstNonEmpty(str(nested(o["error"], "message")), "请求重试次数用尽")
				claudeFail(agent, stamp, classifyAPIError("", text, stamp, true), text)
			}
		}
		return
	}
	if usage := obj(message["usage"]); role == "assistant" && usage != nil {
		if total := claudeContextTokens(usage); total > 0 {
			agent.Usage.Context = total
			agent.Usage.At = stamp
		}
		if name := claudeModel(message); name != "" {
			agent.Usage.Model = name
		}
	}
	content := message["content"]
	if claudeTaskNotification(o) {
		addClaudeImages(agent, content, model.Entry{Time: stamp, Role: role})
		text := str(content)
		if text == "" {
			text = contentText(content)
		}
		if n, ok := parseClaudeNotification(text); ok {
			f.settleWorkflowNotification(n, stamp)
		}
		if s != nil {
			applyClaudeNotification(s, agent.ID, text, stamp)
		}
		f.endBackground(agent, text, stamp)
		// Claude Code answers the notification in a turn of its own.
		model.SetAgentStatus(agent, model.Active, stamp)
		f.replied = false
		return
	}
	if role == "user" && str(nested(o["origin"], "kind")) == "peer" {
		text, stop, ok := claudePersonaPeerUser(o)
		if !ok || !f.noteCommand(o) {
			return
		}
		agent.Wakeup = nil
		if !stop {
			agent.UserTurns = model.AddUserTurn(agent.UserTurns, model.Entry{Time: stamp, Text: text, NativeID: nativeID})
			if s != nil && agent.Task == "" && text != "" {
				agent.Task = promptTitle(text)
			}
		} else {
			if agent.Ask != nil && !agent.Ask.At.After(stamp) {
				agent.Ask = nil
			}
			f.asks = map[string]bool{}
		}
		agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: "user", Text: text, NativeID: nativeID})
		model.SetAgentStatus(agent, model.Active, stamp)
		f.replied = false
		return
	}
	meta, _ := o["isMeta"].(bool)
	summary, _ := o["isCompactSummary"].(bool)
	var prompted bool
	if role == "user" && !meta && !summary {
		uText, uImages := claudeUserPrompt(content)
		if uText != "" || len(uImages) > 0 {
			if !f.noteCommand(o) {
				return
			}
			addUserTurn(agent, nativeID, uText, stamp, uImages)
			prompted = true
		}
	}
	addClaudeImages(agent, content, model.Entry{Time: stamp, Role: role})
	titled := role == "user" && s != nil && agent.Task == "" && !meta && !summary
	started := prompted || (role == "user" && claudeHarnessTurn(o, content))
	if started {
		agent.Wakeup = nil // a new turn: the agreed wakeup is over (FT99-02)
	}
	if text := str(content); text != "" {
		agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: role, Text: text, NativeID: nativeID})
		if titled {
			agent.Task = promptTitle(text)
		}
	}
	for _, chunk := range arr(content) {
		c := obj(chunk)
		switch str(c["type"]) {
		case "text":
			agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: role, Text: str(c["text"]), NativeID: nativeID})
			if role == "assistant" && agent.ParentID != "" {
				f.reply(agent, str(message["id"]), str(c["text"]), stamp)
			}
			if titled && agent.Task == "" {
				agent.Task = promptTitle(str(c["text"]))
			}
		case "tool_use":
			name := str(c["name"])
			in := obj(c["input"])
			callID := str(c["id"])
			if name == "Bash" {
				noteCommandEffect(agent, callID, str(in["command"]), stamp)
				f.shellCalls[callID] = shellCall{command: str(in["command"]), cwd: firstNonEmpty(str(o["cwd"]), agent.Cwd)}
				if cmd, ok := claudeBashCommand(c, stamp, firstNonEmpty(str(o["cwd"]), agent.Cwd)); ok {
					agent.Commands.Start(cmd)
				}
			}
			if name == "KillShell" || name == "TaskStop" {
				f.stopCalls[callID] = firstNonEmpty(str(in["shell_id"]), str(in["task_id"]), str(in["taskId"]))
			}
			model.SetAgentStatus(agent, model.Active, stamp)
			activity := claudeToolActivity(name, in)
			agent.Act(activity, stamp)
			f.calls[callID] = activity
			f.backgroundCalls[callID] = model.BackgroundTask{Description: firstNonEmpty(str(in["description"]), str(in["command"]), activity), Started: stamp}
			agent.Wakeup = claudeWakeup(name, callID, in, stamp)
			if name == "WebSearch" {
				f.searches[str(c["id"])] = model.Entry{Time: stamp, Text: activity}
			}
			if edits := claudeChanges(name, in, stamp); len(edits) > 0 {
				f.edits[str(c["id"])] = edits
			}
			if name == "Agent" || name == "Task" || name == "Workflow" || name == "Bash" && dispatchCommand(str(in["command"])) {
				f.dispatchCalls[str(c["id"])] = true
			}
			if cli := externalTaskCLI(str(in["command"])); name == "Bash" && cli != "" {
				f.launchCalls[str(c["id"])] = cli
			}
			if ops := ephemeralOps(str(in["command"])); name == "Bash" && len(ops) > 0 {
				f.ephemeralCalls[str(c["id"])] = ephemeralCall{ops: ops, at: stamp}
			}
			if name == "Workflow" {
				f.workflowCall(str(c["id"]), in, stamp)
			}
			if name == "Bash" {
				commandStarted(agent, str(c["id"]), str(in["command"]), stamp)
			}
			if name == "AskUserQuestion" {
				if ask := claudeAsk(in, stamp); ask != nil {
					ask.ID = str(c["id"])
					agent.Ask = ask
					f.asks[str(c["id"])] = true
				}
			}
			if name == "Agent" || name == "Task" {
				title := str(in["description"])
				if title == "" {
					title = str(in["prompt"])
				}
				toolTitles[str(c["id"])] = model.Clip(model.OneLine(title), 100)
				agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: "delegated · " + str(in["subagent_type"]), Text: title})
				if s != nil {
					taskID := "delegate:" + str(c["id"])
					s.Tasks = append(s.Tasks, model.Task{ID: taskID, DisplayID: "D" + fmt.Sprint(len(toolTitles)), Title: toolTitles[str(c["id"])], Description: str(in["prompt"]), Status: model.Active, StatusAt: stamp, Entries: []model.Entry{{Time: stamp, Role: "native call", Text: str(c["id"])}}})
				}
			}
			if s != nil && name == "TaskUpdate" {
				taskUpdates[str(c["id"])] = in
			}
			if claudePlanOwner(agent, o) {
				f.plan.call(agent, name, str(c["id"]), in, stamp)
			}
		case "tool_result":
			result := obj(o["toolUseResult"])
			callID := str(c["tool_use_id"])
			failed, _ := c["is_error"].(bool)
			if failed {
				agent.FailEffect(callID)
			}
			commandReturned(agent, callID, func() (bool, string) { return failed, claudeResultText(c["content"]) })
			if cmd := claudeBashResult(agent.Commands, c, stamp); cmd != nil {
				noteCheck(agent, *cmd)
			}
			if w := agent.Wakeup; w != nil && w.CallID == callID {
				agent.Wakeup = wakeupResult(w, resultText(c["content"]), failed, stamp)
			}
			if activity, ok := f.calls[callID]; ok {
				delete(f.calls, callID)
				r := model.ToolResult{Text: activity, At: stamp, Failed: failed, Wait: waitActivity(activity), Dispatch: f.dispatchCalls[callID] && !failed}
				if failed {
					r.Error = failureLine(resultText(c["content"]))
				}
				if call, ok := f.shellCalls[callID]; ok {
					code, silent := claudeExit(claudeResultText(c["content"]))
					r = commandResult(call.command, stamp, commandEnd{Cwd: call.cwd, Code: code, Failed: failed, Silent: silent, Reason: r.Error})
				}
				agent.Result(r)
			}
			task, hadBgCall := f.backgroundCalls[callID]
			if hadBgCall {
				delete(f.backgroundCalls, callID)
			}
			if id := str(result["backgroundTaskId"]); id != "" && !failed {
				if !hadBgCall {
					task = model.BackgroundTask{Description: firstNonEmpty(str(result["description"]), id), Started: stamp}
				}
				if agent.Background == nil {
					agent.Background = map[string]model.BackgroundTask{}
				}
				task.Output = claudeTaskOutput(f.jsonl.path, resultText(c["content"]), id)
				agent.Background[id] = task
				f.backgroundChanges[id] = stamp
				if f.launchedBackground == nil {
					f.launchedBackground = map[string]bool{}
				}
				f.launchedBackground[id] = true
			}
			if id, ok := f.stopCalls[callID]; ok {
				delete(f.stopCalls, callID)
				id = firstNonEmpty(id, str(result["task_id"]), str(result["taskId"]), str(result["shell_id"]))
				if id != "" && !failed {
					delete(agent.Background, id)
					f.backgroundChanges[id] = stamp
					if runID := f.workflowTasks[id]; runID != "" {
						f.noteWorkflowState(runID, model.WorkflowKilled, stamp)
					} else if _, isRun := f.workflowRuns[id]; isRun {
						f.noteWorkflowState(id, model.WorkflowKilled, stamp)
					}
					if s != nil {
						if child := agentByID(s, id); child != nil && child.ID != agent.ID && !child.Status.Ended() {
							model.SetAgentStatus(child, model.Stopped, stamp)
						}
						for i := range s.Tasks {
							t := &s.Tasks[i]
							if t.Owner == id && !t.Status.Ended() {
								model.SetTaskStatus(t, model.Stopped, stamp)
							}
						}
					}
				}
			}
			if edits, ok := f.edits[callID]; ok {
				delete(f.edits, callID)
				for _, edit := range edits {
					if !failed && edit.Path != "" {
						agent.Changes = model.AddChange(agent.Changes, edit)
					}
				}
			}
			if claudePlanOwner(agent, o) {
				f.plan.result(agent, callID, failed, result, stamp)
			}
			if call, ok := f.searches[callID]; ok {
				delete(f.searches, callID)
				if ran, known := webSearchRan(o); known && !failed {
					agent.NoteSearch(callID, call.Text, call.Time, stamp, ran)
				}
			}
			if f.asks[callID] {
				delete(f.asks, callID)
				agent.Ask = nil
			}
			delete(f.dispatchCalls, callID)
			delete(f.shellCalls, callID)
			f.workflowStarted(callID, result, str(c["content"])+"\n"+contentText(c["content"]), stamp)
			if cli := f.launchCalls[callID]; cli != "" {
				delete(f.launchCalls, callID)
				output := str(c["content"]) + "\n" + contentText(c["content"]) + "\n" + str(result["stdout"])
				f.launches = append(f.launches, externalLaunches(output, cli, agent.ID, stamp)...)
			}
			if call, ok := f.ephemeralCalls[callID]; ok {
				delete(f.ephemeralCalls, callID)
				noteEphemeralEnv(agent, call, str(c["content"])+"\n"+contentText(c["content"])+"\n"+str(result["stdout"]), failed, stamp)
			}
			if s != nil {
				bad, _ := c["is_error"].(bool)
				success, _ := result["success"].(bool)
				if in := taskUpdates[str(c["tool_use_id"])]; in != nil && !bad && success {
					applyClaudeTaskTool(s, "TaskUpdate", in, stamp)
				}
			}
			childID := str(result["agentId"])
			if childID == "" {
				childID = str(result["agent_id"])
			}
			if s != nil {
				for i := range s.Tasks {
					t := &s.Tasks[i]
					if len(t.Entries) == 0 || t.Entries[0].Text != str(c["tool_use_id"]) {
						continue
					}
					if childID != "" {
						t.Owner = childID
					}
					if bad, _ := c["is_error"].(bool); bad {
						model.SetTaskStatus(t, model.Failed, stamp)
					} else if str(result["status"]) == "completed" {
						model.SetTaskStatus(t, model.Complete, stamp)
					}
				}
			}
			if childID != "" {
				title := toolTitles[str(c["tool_use_id"])]
				links[childID] = title
				if str(result["status"]) == "async_launched" {
					if f.asyncAgents == nil {
						f.asyncAgents = map[string]bool{}
					}
					f.asyncAgents[childID] = true
				}
				if s != nil {
					child := agentByID(s, childID)
					if child == nil {
						s.Agents = append(s.Agents, model.Agent{ID: childID, ParentID: agent.ID, Name: title, Kind: "subagent", Status: model.Unknown, Task: title})
						child = &s.Agents[len(s.Agents)-1]
					}
					if str(result["status"]) == "completed" {
						model.SetAgentStatus(child, model.Complete, stamp)
					}
					if str(result["status"]) == "async_launched" {
						model.SetAgentStatus(child, model.Active, stamp)
					}
				}
			}
		}
	}
	switch {
	case role == "user":
		// Only a real new user message starts a turn. Tool results are handled
		// above; local slash commands (/cost, /compact …), their output and
		// other harness text are not a turn, and Esc ends the one running.
		switch {
		case claudeInterrupt(content):
			model.SetAgentStatus(agent, model.Done, stamp)
			if agent.Status == model.Done && agent.StatusAt.Equal(stamp) {
				agent.Interrupted = true
			}
			if agent.Ask != nil && !agent.Ask.At.After(stamp) {
				agent.Ask = nil
			}
			f.asks = map[string]bool{}
		case started:
			// A text prompt, one with images (an array content), or a
			// harness-triggered turn (scheduled wakeup, peer, teammate/agent).
			model.SetAgentStatus(agent, model.Active, stamp)
			f.replied = false
		}
	case o["isApiErrorMessage"] == true:
		// Claude Code records a failed model call (429/503, a cut-off
		// stream) as a synthetic assistant message and ends the turn.
		// The record's "error" is the kind StopFailure reports too.
		text := contentText(content)
		claudeFail(agent, stamp, classifyAPIError(str(o["error"]), text, stamp, true), text)
	case str(message["stop_reason"]) == "refusal":
		claudeFail(agent, stamp, policyRefusal, firstNonEmpty(contentText(content), "模型拒绝了这次请求"))
	case claudeTurnEnd(str(message["stop_reason"])):
		// An assistant turn ended; a subagent can receive another prompt, so
		// only a parent's completion result or native Stop hook completes it.
		model.SetAgentStatus(agent, model.Done, stamp)
	}
}

// claudeTurnEnd reports that an assistant stop reason ends the turn. tool_use
// continues with the tool's result; max_tokens and pause_turn are continued by
// Claude Code itself.
// claudeModel is an assistant message's model. "<synthetic>" marks a message
// Claude Code wrote itself (an API error, an interrupt), not a model call.
// claudeContextTokens is the context Claude Code reports as used: the input
// side of the latest call (input, cache creation and cache read), without the
// call's output. Its statusLine says used_percentage "is calculated from
// input tokens only" (https://code.claude.com/docs/en/statusline, context
// window fields), so the share shown here matches the CLI's own.
func claudeContextTokens(usage object) int {
	total := 0
	for _, key := range []string{"input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
		n, _ := usage[key].(float64)
		total += int(n)
	}
	return total
}

func claudeModel(message object) string {
	name := str(message["model"])
	if name == "<synthetic>" {
		return ""
	}
	return model.Clip(model.OneLine(name), 120)
}

func claudeTurnEnd(reason string) bool {
	switch reason {
	case "", "tool_use", "max_tokens", "pause_turn":
		return false
	}
	return true
}

// claudeHarnessTurn reports a non-human user record that starts a new Claude
// Code turn (scheduled wakeup, peer/cross-session message, or teammate/agent
// message), without admitting compaction summaries, transcript-only entries,
// tool results, or user interrupts.
func claudeHarnessTurn(o object, content any) bool {
	if o["isCompactSummary"] == true || o["queueTranscriptOnly"] == true || claudeInterrupt(content) {
		return false
	}
	for _, chunk := range arr(content) {
		if str(obj(chunk)["type"]) == "tool_result" {
			return false
		}
	}
	switch str(o["turnOrigin"]) {
	case "scheduled", "peer":
		return true
	}
	if o["isMeta"] == true {
		return false
	}
	text := str(content)
	if text == "" {
		text = contentText(content)
	}
	switch leadingTagName(harnessTextHead(text)) {
	case "teammate-message", "agent-message", "cross-session-message":
		return true
	}
	return false
}

// claudeInterrupt reports Claude Code's record of a turn the user stopped
// with Esc or Ctrl+C: a user text starting "[Request interrupted by user".
func claudeInterrupt(content any) bool {
	const mark = "[request interrupted by user"
	if text := str(content); text != "" {
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(text)), mark)
	}
	for _, block := range arr(content) {
		c := obj(block)
		if str(c["type"]) == "text" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(str(c["text"]))), mark) {
			return true
		}
	}
	return false
}

// claudeFail ends the turn on an error, classified by f.
func claudeFail(agent *model.Agent, stamp time.Time, f apiFailure, text string) {
	model.SetAgentStatus(agent, model.Failed, stamp)
	if agent.StatusAt.Equal(stamp) {
		applyFailure(agent, f)
	}
	agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: "error", Text: text})
}

// hookFailed counts one failed hook run (Claude Code's attachment record for
// a hook that exited non-zero: hookEvent, command, exitCode, stderr).
func (f *claudeFile) hookFailed(att object, at time.Time) {
	if at.IsZero() || at.Before(f.hookSince) {
		return
	}
	if f.hookFailures == nil {
		f.hookFailures = map[string]*claudeHookFailures{}
	}
	command := str(att["command"])
	h := f.hookFailures[command]
	if h == nil {
		h = &claudeHookFailures{}
		f.hookFailures[command] = h
	}
	h.count++
	if !at.Before(h.last.At) {
		h.last = model.HookFailure{Event: firstNonEmpty(str(att["hookEvent"]), str(att["hookName"])), At: at, Stderr: model.Clip(strings.TrimSpace(model.Clean(str(att["stderr"]))), 200)}
	}
}

// hookFailures splits the session's failed hook runs into this run's own
// Argo hook — its latest failure, unless a hook event arrived after it, which
// proves the hook works again — and a count of the user's own hooks.
func (c *claudeSession) hookFailures(m model.Manifest, events []HookEvent) (*model.HookFailure, int) {
	if c.argoHooks == nil {
		c.argoHooks = registeredHooks(m)
	}
	var last *model.HookFailure
	user := 0
	files := []*claudeFile{c.main}
	for _, sub := range c.subs {
		files = append(files, sub.file)
	}
	for _, f := range files {
		for command, h := range f.hookFailures {
			if !c.argoHooks[command] {
				user += h.count
				continue
			}
			if last == nil || h.last.At.After(last.At) {
				v := h.last
				last = &v
			}
		}
	}
	if last == nil {
		return nil, user
	}
	for i := len(events) - 1; i >= 0; i-- {
		if strings.HasPrefix(events[i].Event, "loom:") {
			continue // written by loomd itself, not by the hook
		}
		if events[i].Received.After(last.At) {
			return nil, user
		}
		break
	}
	return last, user
}

// registeredHooks are the commands of the run's observer plugin (written by
// LaunchArgs). An unreadable file leaves the set empty and is read again.
func registeredHooks(m model.Manifest) map[string]bool {
	dir, err := store.Dir(m.ID)
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(dir, "observer", "hooks", "hooks.json"))
	if err != nil {
		return nil
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return nil
	}
	set := map[string]bool{}
	for _, groups := range doc.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				if h.Command != "" {
					set[h.Command] = true
				}
			}
		}
	}
	return set
}

// reply keeps a subagent's latest assistant message with text: the blocks of
// one native message (one record each) are joined, a newer message replaces it.
func (f *claudeFile) reply(agent *model.Agent, id, text string, at time.Time) {
	if strings.TrimSpace(text) == "" {
		return
	}
	if id != "" && id == f.replyID {
		agent.Reply += "\n\n" + text
	} else {
		agent.Reply = text
	}
	f.replyID = id
	agent.ReplyAt = at
}

type claudeNotification struct {
	TaskID    string
	ToolUseID string
	Status    string
}

func parseClaudeNotification(text string) (claudeNotification, bool) {
	d := xml.NewDecoder(strings.NewReader(text))
	var out claudeNotification
	inside := false
	depth := 0
	for {
		token, err := d.Token()
		if err != nil {
			break
		}
		switch t := token.(type) {
		case xml.StartElement:
			if !inside {
				if t.Name.Local == "task-notification" {
					inside = true
					depth = 1
				}
				continue
			}
			if depth == 1 {
				switch t.Name.Local {
				case "task-id", "tool-use-id", "status":
					var value string
					if d.DecodeElement(&value, &t) != nil {
						return claudeNotification{}, false
					}
					switch t.Name.Local {
					case "task-id":
						out.TaskID = strings.TrimSpace(value)
					case "tool-use-id":
						out.ToolUseID = strings.TrimSpace(value)
					case "status":
						out.Status = strings.TrimSpace(value)
					}
					if out.TaskID != "" && out.ToolUseID != "" && out.Status != "" {
						return out, true
					}
					continue
				case "summary", "result":
					return out, out.TaskID != ""
				}
			}
			depth++
		case xml.EndElement:
			if inside {
				depth--
				if depth <= 0 || t.Name.Local == "task-notification" {
					return out, out.TaskID != ""
				}
			}
		}
	}
	return out, out.TaskID != ""
}

// applyQueuedNotification settles tracked workflows, async subagents, and
// parent-launched background commands from a queue-operation(enqueue)
// <task-notification>. Unmatched IDs (such as a subagent's b* bash
// notifications) are ignored.
func (f *claudeFile) applyQueuedNotification(agent *model.Agent, s *model.Snapshot, n claudeNotification, stamp time.Time) {
	if n.TaskID == "" {
		return
	}
	if f.settleWorkflowNotification(n, stamp) {
		return
	}
	if s != nil {
		if a := agentByID(s, n.TaskID); (a != nil && a.ID != agent.ID) || f.asyncAgents[n.TaskID] {
			var nativeStatus model.Status
			switch n.Status {
			case "completed":
				nativeStatus = model.Complete
			case "failed":
				nativeStatus = model.Failed
			case "killed", "stopped":
				nativeStatus = model.Stopped
			default:
				return
			}
			if a != nil {
				model.SetAgentStatus(a, nativeStatus, stamp)
			}
			for i := range s.Tasks {
				t := &s.Tasks[i]
				if len(t.Entries) == 0 || t.Entries[0].Role != "native call" {
					continue
				}
				if n.ToolUseID != "" && t.Entries[0].Text == n.ToolUseID || n.ToolUseID == "" && t.Owner == n.TaskID && !t.Status.Ended() {
					t.Owner = n.TaskID
					model.SetTaskStatus(t, nativeStatus, stamp)
				}
			}
			return
		}
	}
	if _, tracked := agent.Background[n.TaskID]; tracked || f.launchedBackground[n.TaskID] {
		delete(agent.Background, n.TaskID)
		f.backgroundChanges[n.TaskID] = stamp
	}
}

func (f *claudeFile) endBackground(agent *model.Agent, text string, stamp time.Time) {
	n, ok := parseClaudeNotification(text)
	if !ok || n.TaskID == "" {
		return
	}
	delete(agent.Background, n.TaskID)
	f.backgroundChanges[n.TaskID] = stamp
}

// isBackgroundCommandTask reports whether a Stop hook background_tasks entry
// represents a background command/monitor (as opposed to a subagent or
// workflow tracked separately in Snapshot.Agents / Snapshot.Workflows).
func isBackgroundCommandTask(task HookBackgroundTask) bool {
	if task.ID == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(task.Status)) {
	case "completed", "failed", "killed", "stopped":
		return false
	}
	switch strings.ToLower(strings.TrimSpace(task.Type)) {
	case "subagent", "agent", "local_agent", "remote_agent", "in_process_teammate", "workflow", "local_workflow":
		return false
	}
	return true
}

// The Stop hook is a complete snapshot. Transcript changes after it still
// win, including a completion that arrived before the next Stop hook.
func (f *claudeFile) reconcileBackground(a *model.Agent, events []HookEvent) {
	var latest *HookEvent
	for i := range events {
		e := &events[i]
		if e.Event != "Stop" || e.AgentID != "" || e.Background == nil || (latest != nil && e.Received.Before(latest.Received)) {
			continue
		}
		latest = e
	}
	if latest == nil {
		return
	}
	if a.Background == nil {
		a.Background = map[string]model.BackgroundTask{}
	}
	old := a.Background
	next := map[string]model.BackgroundTask{}
	for _, task := range *latest.Background {
		if !isBackgroundCommandTask(task) || f.workflowTasks[task.ID] != "" || f.asyncAgents[task.ID] {
			continue
		}
		if at := f.backgroundChanges[task.ID]; at.After(latest.Received) {
			continue
		}
		v, ok := old[task.ID]
		if !ok {
			v = model.BackgroundTask{Description: task.Description, Started: latest.Received}
		}
		next[task.ID] = v
	}
	for id, task := range old {
		if f.backgroundChanges[id].After(latest.Received) {
			next[id] = task
		}
	}
	a.Background = next
}

func applyClaudeNotification(s *model.Snapshot, parent, text string, at time.Time) {
	n, ok := parseClaudeNotification(text)
	if !ok {
		return
	}
	id, call, status := n.TaskID, n.ToolUseID, n.Status
	var nativeStatus model.Status
	switch status {
	case "completed":
		nativeStatus = model.Complete
	case "failed":
		nativeStatus = model.Failed
	case "killed", "stopped":
		nativeStatus = model.Stopped
	default:
		return
	}
	if id == "" {
		return
	}
	a := agentByID(s, id)
	if a == nil {
		if call == "" {
			return
		}
		// Background shell commands notify the same way; only a completion
		// of an Agent call adds a member.
		delegated := false
		for _, t := range s.Tasks {
			if len(t.Entries) > 0 && t.Entries[0].Role == "native call" && t.Entries[0].Text == call {
				delegated = true
			}
		}
		if !delegated {
			return
		}
		s.Agents = append(s.Agents, model.Agent{ID: id, ParentID: parent, Name: id, Kind: "subagent"})
		a = &s.Agents[len(s.Agents)-1]
	}
	model.SetAgentStatus(a, nativeStatus, at)
	for i := range s.Tasks {
		t := &s.Tasks[i]
		if len(t.Entries) == 0 || t.Entries[0].Role != "native call" {
			continue
		}
		if call != "" && t.Entries[0].Text == call || call == "" && t.Owner == id && !t.Status.Ended() {
			t.Owner = id
			model.SetTaskStatus(t, nativeStatus, at)
		}
	}
}

func applyClaudeTaskTool(s *model.Snapshot, name string, in object, stamp time.Time) {
	if name != "TaskUpdate" {
		return
	}
	id := str(in["taskId"])
	if id == "" {
		return
	}
	t := taskByID(s, id)
	if str(in["status"]) == "deleted" {
		for i := range s.Tasks {
			if s.Tasks[i].ID == id {
				s.Tasks = append(s.Tasks[:i], s.Tasks[i+1:]...)
				break
			}
		}
		return
	}
	if t == nil {
		s.Tasks = append(s.Tasks, model.Task{ID: id, Title: "Task " + id, Status: model.Unknown})
		t = &s.Tasks[len(s.Tasks)-1]
	}
	if title := str(in["subject"]); title != "" {
		t.Title = title
	}
	if owner := str(in["owner"]); owner != "" {
		t.Owner = owner
	}
	if desc := str(in["description"]); desc != "" {
		t.Description = desc
	}
	if status := claudeTaskStatus(str(in["status"])); status != model.Unknown {
		model.SetTaskStatus(t, status, stamp)
	}
}

func claudeTaskStatus(s string) model.Status {
	switch s {
	case "pending":
		return model.Pending
	case "in_progress":
		return model.Active
	case "completed":
		return model.Complete
	default:
		return model.Unknown
	}
}

type claudeTaskFile struct {
	ID          string   `json:"id"`
	Subject     string   `json:"subject"`
	Description string   `json:"description"`
	Owner       string   `json:"owner"`
	Status      string   `json:"status"`
	BlockedBy   []string `json:"blockedBy"`
}

type cachedClaudeTask struct {
	size    int64
	modTime int64
	task    model.Task
	hasTask bool
	warning string
}

var claudeTasksCache = struct {
	sync.Mutex
	byPath map[string]cachedClaudeTask
}{byPath: map[string]cachedClaudeTask{}}

func loadClaudeTasks(m model.Manifest, s *model.Snapshot) {
	dir := filepath.Join(claudeHome(m), "tasks", m.ID)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		s.Warnings = append(s.Warnings, "任务列表："+err.Error())
		return
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		fullPath := filepath.Join(dir, e.Name())
		info, infoErr := e.Info()
		if infoErr == nil {
			size, mod := info.Size(), info.ModTime().UnixNano()
			claudeTasksCache.Lock()
			cached, ok := claudeTasksCache.byPath[fullPath]
			claudeTasksCache.Unlock()
			if ok && cached.size == size && cached.modTime == mod {
				if cached.warning != "" {
					s.Warnings = append(s.Warnings, cached.warning)
					continue
				}
				if !cached.hasTask {
					continue
				}
				t := cached.task
				if len(t.BlockedBy) > 0 {
					t.BlockedBy = append([]string(nil), t.BlockedBy...)
				}
				if existing := taskByID(s, t.ID); existing != nil {
					*existing = t
				} else {
					s.Tasks = append(s.Tasks, t)
				}
				continue
			}
		}
		b, err := os.ReadFile(fullPath)
		if err != nil {
			s.Warnings = append(s.Warnings, "任务文件："+err.Error())
			continue
		}
		var raw claudeTaskFile
		if err := json.Unmarshal(b, &raw); err != nil {
			warn := fmt.Sprintf("任务 %s 正在写入或格式无效", model.OneLine(e.Name()))
			s.Warnings = append(s.Warnings, warn)
			if infoErr == nil {
				claudeTasksCache.Lock()
				if len(claudeTasksCache.byPath) >= 512 {
					clear(claudeTasksCache.byPath)
				}
				claudeTasksCache.byPath[fullPath] = cachedClaudeTask{size: info.Size(), modTime: info.ModTime().UnixNano(), warning: warn}
				claudeTasksCache.Unlock()
			}
			continue
		}
		if raw.ID == "" {
			if infoErr == nil {
				claudeTasksCache.Lock()
				if len(claudeTasksCache.byPath) >= 512 {
					clear(claudeTasksCache.byPath)
				}
				claudeTasksCache.byPath[fullPath] = cachedClaudeTask{size: info.Size(), modTime: info.ModTime().UnixNano()}
				claudeTasksCache.Unlock()
			}
			continue
		}
		t := model.Task{ID: raw.ID, Title: raw.Subject, Description: raw.Description, Owner: raw.Owner, Status: claudeTaskStatus(raw.Status)}
		if infoErr == nil {
			t.StatusAt = info.ModTime()
		}
		for _, id := range raw.BlockedBy {
			if id != "" {
				t.BlockedBy = append(t.BlockedBy, id)
			}
		}
		if infoErr == nil {
			stored := t
			if len(stored.BlockedBy) > 0 {
				stored.BlockedBy = append([]string(nil), stored.BlockedBy...)
			}
			claudeTasksCache.Lock()
			if len(claudeTasksCache.byPath) >= 512 {
				clear(claudeTasksCache.byPath)
			}
			claudeTasksCache.byPath[fullPath] = cachedClaudeTask{size: info.Size(), modTime: info.ModTime().UnixNano(), task: stored, hasTask: true}
			claudeTasksCache.Unlock()
		}
		if existing := taskByID(s, t.ID); existing != nil {
			*existing = t
		} else {
			s.Tasks = append(s.Tasks, t)
		}
	}
	sort.SliceStable(s.Tasks, func(i, j int) bool { return s.Tasks[i].ID < s.Tasks[j].ID })
}

func claudeTaskNotification(o object) bool {
	return str(o["type"]) == "user" && str(nested(o["origin"], "kind")) == "task-notification" &&
		str(o["promptSource"]) == "system" && str(o["turnOrigin"]) == "task_notification"
}

func addClaudeUserTurn(a *model.Agent, o object) bool {
	var f claudeFile
	return f.addUserTurnRecord(a, o, claudeRecordTime(o))
}

// claudeUserPrompt returns the real user text/images of one native user
// record. A content string is checked as a whole; in an array, known injected
// text blocks are skipped individually, real text blocks are joined in order,
// and images outside tool_result blocks are kept. It never inspects another
// record, so snapshot/replay idempotence stays with AddUserTurn.
func claudeUserPrompt(content any) (string, []model.Image) {
	if text := str(content); text != "" {
		if isHarnessInjectedUserText(text) {
			return "", nil
		}
		return text, nil
	}
	parts := []string{}
	plain := []any{}
	for _, block := range arr(content) {
		c := obj(block)
		switch str(c["type"]) {
		case "tool_result":
			continue // tool output, not a user prompt
		case "text":
			text := str(c["text"])
			if strings.TrimSpace(text) == "" || isHarnessInjectedUserText(text) {
				continue
			}
			parts = append(parts, text)
		default:
			plain = append(plain, block)
		}
	}
	return strings.Join(parts, "\n"), claudeImages(plain)
}

// claudeWakeup is the turn's agreed wakeup after a tool call (FT99-02): set by
// ScheduleWakeup (its delay from the call), cleared by any other call.
func claudeWakeup(name, id string, in object, at time.Time) *model.Wakeup {
	if name != "ScheduleWakeup" {
		return nil
	}
	delay, _ := in["delaySeconds"].(float64)
	return &model.Wakeup{At: at.Add(time.Duration(delay * float64(time.Second))), Prompt: str(in["prompt"]), CallID: id}
}

// wakeupIn is the delay Claude Code reports in ScheduleWakeup's result:
// "Next wakeup scheduled for 20:02:00 (in 1520s)".
var wakeupIn = regexp.MustCompile(`\(in (\d+)s\)`)

// wakeupResult applies the schedule's result: a failed one schedules nothing;
// the result's own delay, counted from the result, is the time it fires.
func wakeupResult(w *model.Wakeup, text string, failed bool, at time.Time) *model.Wakeup {
	if failed {
		return nil
	}
	if m := wakeupIn.FindStringSubmatch(text); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			next := *w
			next.At = at.Add(time.Duration(n) * time.Second)
			return &next
		}
	}
	return w
}

// claudeTaskRoot is this user's Claude Code temp directory, where background
// commands write their output; tests replace it.
var claudeTaskRoot = func() string { return fmt.Sprintf("/tmp/claude-%d", os.Getuid()) }

// taskOutputIn finds the path a background Bash result names: "Output is
// being written to: <path>. You will be notified…".
var taskOutputIn = regexp.MustCompile(`Output is being written to: (/\S+?\.output)\b`)

// claudeTaskOutput is the output file of background task id named in a
// tool result, accepted only as <root>/<project>/<session>/tasks/<id>.output
// of this transcript's session (a subagent's transcript belongs to its
// parent session); "" otherwise (FT120-01).
func claudeTaskOutput(transcript, text, id string) string {
	m := taskOutputIn.FindStringSubmatch(text)
	if m == nil || id == "" {
		return ""
	}
	path := m[1]
	if filepath.Clean(path) != path {
		return ""
	}
	session := strings.TrimSuffix(filepath.Base(transcript), ".jsonl")
	if dir := filepath.Dir(transcript); filepath.Base(dir) == "subagents" {
		session = filepath.Base(filepath.Dir(dir))
	}
	rel, err := filepath.Rel(claudeTaskRoot(), path)
	if err != nil {
		return ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 4 || parts[0] == ".." || parts[1] != session || parts[2] != "tasks" || parts[3] != id+".output" {
		return ""
	}
	return path
}

// failureMark finds the line that names a failure in a command's output.
var failureMark = regexp.MustCompile(`(?i)\bFAIL\b|error|panic|fatal|错误|失败`)

// failureLine is what a failed call said, in one line (FT129-01). A Bash
// result is "Exit code N" then the output: the first output line that names
// the failure wins, else the first output line, else the header itself.
func failureLine(text string) string {
	text = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(text), "<tool_use_error>"), "</tool_use_error>")
	var lines []string
	for _, l := range strings.Split(model.Clean(text), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	header, rest := "", lines
	if strings.HasPrefix(lines[0], "Exit code ") {
		header, rest = lines[0], lines[1:]
	}
	for _, l := range rest {
		if failureMark.MatchString(l) {
			return l
		}
	}
	if len(rest) > 0 {
		return rest[0]
	}
	return header
}
