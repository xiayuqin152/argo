package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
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
	"loom/internal/paths"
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

type claudeProjectDirCacheEntry struct {
	checkedAt time.Time
	modNano   int64
	files     map[string]struct{}
}

var claudeTranscriptCache struct {
	mu       sync.Mutex
	found    map[string]string // home + "\x00" + id -> resolved path
	projList map[string]struct {
		checkedAt time.Time
		modNano   int64
		dirs      []string
	}
	projDirs map[string]claudeProjectDirCacheEntry // full project subdir -> jsonl basenames
}

func claudeProjectSubdirs(projectsRoot string, now time.Time) []string {
	info, err := os.Stat(projectsRoot)
	if err != nil || !info.IsDir() {
		return nil
	}
	modNano := info.ModTime().UnixNano()
	claudeTranscriptCache.mu.Lock()
	if claudeTranscriptCache.projList != nil {
		if ent, ok := claudeTranscriptCache.projList[projectsRoot]; ok && ent.modNano == modNano && now.Sub(ent.checkedAt) < 2*time.Second {
			dirs := ent.dirs
			claudeTranscriptCache.mu.Unlock()
			return dirs
		}
	}
	claudeTranscriptCache.mu.Unlock()

	entries, err := os.ReadDir(projectsRoot)
	if err != nil {
		return nil
	}
	dirs := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	sort.Strings(dirs)

	claudeTranscriptCache.mu.Lock()
	if claudeTranscriptCache.projList == nil {
		claudeTranscriptCache.projList = map[string]struct {
			checkedAt time.Time
			modNano   int64
			dirs      []string
		}{}
	}
	if len(claudeTranscriptCache.projList) >= 64 {
		clear(claudeTranscriptCache.projList)
	}
	claudeTranscriptCache.projList[projectsRoot] = struct {
		checkedAt time.Time
		modNano   int64
		dirs      []string
	}{checkedAt: now, modNano: modNano, dirs: dirs}
	claudeTranscriptCache.mu.Unlock()
	return dirs
}

func claudeProjectDirHasFile(subDir, fileName string, now time.Time) bool {
	claudeTranscriptCache.mu.Lock()
	if claudeTranscriptCache.projDirs != nil {
		if ent, ok := claudeTranscriptCache.projDirs[subDir]; ok && now.Sub(ent.checkedAt) < 2*time.Second {
			_, has := ent.files[fileName]
			claudeTranscriptCache.mu.Unlock()
			if has {
				_, err := os.Stat(filepath.Join(subDir, fileName))
				return err == nil
			}
			return false
		}
	}
	claudeTranscriptCache.mu.Unlock()

	info, err := os.Stat(subDir)
	if err != nil || !info.IsDir() {
		return false
	}
	// Freshly modified directories (e.g. active sessions or unit tests) are probed
	// directly without negative caching so sub-second file creations are seen at once.
	if now.Sub(info.ModTime()) <= 5*time.Second {
		_, ferr := os.Stat(filepath.Join(subDir, fileName))
		return ferr == nil
	}

	modNano := info.ModTime().UnixNano()
	claudeTranscriptCache.mu.Lock()
	if claudeTranscriptCache.projDirs != nil {
		if ent, ok := claudeTranscriptCache.projDirs[subDir]; ok && ent.modNano == modNano {
			ent.checkedAt = now
			claudeTranscriptCache.projDirs[subDir] = ent
			_, has := ent.files[fileName]
			claudeTranscriptCache.mu.Unlock()
			return has
		}
	}
	claudeTranscriptCache.mu.Unlock()

	entries, err := os.ReadDir(subDir)
	if err != nil {
		_, ferr := os.Stat(filepath.Join(subDir, fileName))
		return ferr == nil
	}
	files := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			files[e.Name()] = struct{}{}
		}
	}
	claudeTranscriptCache.mu.Lock()
	if claudeTranscriptCache.projDirs == nil {
		claudeTranscriptCache.projDirs = map[string]claudeProjectDirCacheEntry{}
	}
	if len(claudeTranscriptCache.projDirs) >= 4096 {
		clear(claudeTranscriptCache.projDirs)
	}
	claudeTranscriptCache.projDirs[subDir] = claudeProjectDirCacheEntry{checkedAt: now, modNano: modNano, files: files}
	claudeTranscriptCache.mu.Unlock()
	_, has := files[fileName]
	return has
}

func claudeCandidateTranscripts(home, id string) []string {
	if home == "" || id == "" {
		return nil
	}
	now := time.Now()
	projectsRoot := filepath.Join(home, "projects")
	fileName := id + ".jsonl"
	dirs := claudeProjectSubdirs(projectsRoot, now)
	var found []string
	for _, d := range dirs {
		subDir := filepath.Join(projectsRoot, d)
		if claudeProjectDirHasFile(subDir, fileName, now) {
			found = append(found, filepath.Join(subDir, fileName))
		}
	}
	return found
}

// ClaudeTranscriptPath is where session id's transcript is: under whichever
// project directory holds it, else where Claude Code will create it for cwd.
// The directory name is only a guess for a session not written yet.
func ClaudeTranscriptPath(home, cwd, id string) string {
	direct := filepath.Join(home, "projects", ClaudeProjectPath(cwd), id+".jsonl")
	if _, err := os.Stat(direct); err == nil || id == "" {
		return direct
	}
	if cwd != "" {
		if realCWD, err := filepath.EvalSymlinks(cwd); err == nil && realCWD != "" && realCWD != cwd {
			realDirect := filepath.Join(home, "projects", ClaudeProjectPath(realCWD), id+".jsonl")
			if _, rerr := os.Stat(realDirect); rerr == nil {
				return realDirect
			}
		}
	}
	cacheKey := home + "\x00" + id
	claudeTranscriptCache.mu.Lock()
	cached := claudeTranscriptCache.found[cacheKey]
	claudeTranscriptCache.mu.Unlock()
	if cached != "" {
		if _, err := os.Stat(cached); err == nil {
			return cached
		}
		claudeTranscriptCache.mu.Lock()
		delete(claudeTranscriptCache.found, cacheKey)
		claudeTranscriptCache.mu.Unlock()
	}
	if found := claudeCandidateTranscripts(home, id); len(found) > 0 {
		claudeTranscriptCache.mu.Lock()
		if claudeTranscriptCache.found == nil {
			claudeTranscriptCache.found = map[string]string{}
		}
		if len(claudeTranscriptCache.found) >= 8192 {
			clear(claudeTranscriptCache.found)
		}
		claudeTranscriptCache.found[cacheKey] = found[0]
		claudeTranscriptCache.mu.Unlock()
		return found[0]
	}
	return direct
}

func claudeHome(m model.Manifest) string {
	if home := firstNonEmpty(m.NativeHome, m.Profile.NativeHome); home != "" {
		return cleanCLIPath(home)
	}
	home, _ := defaultNativeHome("claude", os.Getenv)
	return cleanCLIPath(home)
}

// claudeSession is the accumulated state of one run's native transcripts.
type claudeSession struct {
	readContext context.Context // only for this load, including newly discovered subs
	readSource  func(context.Context, *os.File) io.Reader
	path        string
	since       time.Time // the launch: hook failures before it belong to earlier runs
	before      time.Time // exit cutoff for an ended managed run; zero while live
	observed    bool
	mainWarning string
	// argoHooks are the hook commands this run registered (its observer
	// plugin's hooks.json), read once (FT68-01).
	argoHooks map[string]bool
	root      model.Agent
	base      model.Snapshot // delegations, notifications and task updates from the main transcript
	links     map[string]string
	main      *claudeFile
	subs      map[string]*claudeSub
	subDirMod time.Time                     // cached mtime of subagents
	subFiles  []string                      // cached agent-*.jsonl names under subagents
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
	owners            promptOwners
	inRelay           bool // parentless receipts still follow a Persona relay
	queuedAliases     recentMap[*model.PromptRef]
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
	calls             map[string]claudeToolCall // open call ID -> activity and owning input
	shellCalls        map[string]shellCall      // Bash calls waiting for their result: what ran, where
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
	// Managed leads defer desktop prompts after Stop until markAutoInputs
	// identifies which ones Argo typed. Other transcripts have no such log.
	resumePrompts map[string]bool
	// before stops scanning at the first record with timestamp > before (UX-09).
	before     time.Time
	pastCutoff bool
	seenAny    bool
	maxTime    time.Time
}

type claudeHookFailures struct {
	count int
	last  model.HookFailure
}

func newClaudeFile(path string) *claudeFile {
	return &claudeFile{jsonl: jsonlFile{path: path, maxSize: maxImageRecord, acceptLarge: claudeLargeRecord}, toolTitles: map[string]string{}, taskUpdates: map[string]object{}, edits: map[string][]model.Change{}, asks: map[string]bool{}, launchCalls: map[string]string{}, dispatchCalls: map[string]bool{}, ephemeralCalls: map[string]ephemeralCall{}, backgroundCalls: map[string]model.BackgroundTask{}, calls: map[string]claudeToolCall{}, shellCalls: map[string]shellCall{}, stopCalls: map[string]string{}, backgroundChanges: map[string]time.Time{}, searches: map[string]model.Entry{}, workflowTasks: map[string]string{}, workflowStates: map[string]claudeWorkflowState{}, asyncAgents: map[string]bool{}, launchedBackground: map[string]bool{}}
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

// claudeParseRecord reports from a record's leading fields whether claudeFile
// needs to decode it. Unlike claudeRecord (which relies on leadingTypes), it
// also handles Claude Code's native field order where "attachment":{...} or
// escaped scalar strings appear before the top-level "type".
func claudeParseRecord(b []byte) bool {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return true
	}
	i++
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return true
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return true
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return true
		}
		switch b[i] {
		case '"':
			if string(key) == "type" {
				val, next, ok := plainString(b, i)
				if !ok {
					return true
				}
				switch string(val) {
				case "", "assistant", "user", "system", "queue-operation", "custom-title", "ai-title", "summary":
					return true
				case "attachment":
					i = next
				default:
					return false
				}
			} else {
				next, ok := skipJSONString(b, i)
				if !ok {
					return true
				}
				i = next
			}
		case '{':
			if string(key) != "attachment" {
				return true
			}
			attType := leadingTypes(b[i:], func([]string) string { return "" })[0]
			switch attType {
			case "", "queued_command", "instructions", "nested_memory", "hook_non_blocking_error":
				return true
			default:
				return false
			}
		case '[':
			return true
		default: // number, true, false or null
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return true
			}
			i = j
		}
	}
}

// A progress or attachment record can link a tool result to an answer.
// A partial read may end before the link fields. readRecords calls us
// again with the whole line, including its newline.
func (f *claudeFile) keepRecord(b []byte) bool {
	return claudeParseRecord(b) || (f.owners.current != nil || f.inRelay) &&
		(!bytes.HasSuffix(b, []byte("\n")) || bytes.Contains(b, []byte(`"uuid"`)) && bytes.Contains(b, []byte(`"parentUuid"`)))
}

// ClaudeRunTranscript is the lead transcript a Claude run reads now (its
// current session, see BindExplicit); "" before the session has an id.
func ClaudeRunTranscript(m model.Manifest) string { return claudeTranscript(m, BindExplicit(m)) }

func claudeTranscript(m model.Manifest, binding Binding) string {
	if binding.Transcript == "" && binding.SessionID != "" {
		home := RunSessionHomeFor(m, binding)
		if home == "" {
			return ""
		}
		return ClaudeTranscriptPath(home, m.CWD, binding.SessionID)
	}
	// When Claude Code resumes a session from another directory (such as a git
	// worktree), its hook payload synthesizes transcript_path from the current
	// cwd even though Claude keeps appending to the session's existing project
	// transcript. Fall back to the existing transcript for the same session ID.
	if binding.SessionID != "" && claudeTranscriptOf(binding.SessionID, binding.Transcript) {
		if _, err := os.Stat(binding.Transcript); errors.Is(err, os.ErrNotExist) {
			home := TranscriptHome("claude", binding.Transcript)
			if binding.SessionID == m.RootSessionID && claudeTranscriptOf(m.RootSessionID, m.Transcript) &&
				paths.SameDir(home, TranscriptHome("claude", m.Transcript)) {
				if _, merr := os.Stat(m.Transcript); merr == nil {
					return m.Transcript
				}
			}
			resolved := ClaudeTranscriptPath(home, m.CWD, binding.SessionID)
			if resolved != "" && resolved != binding.Transcript {
				if _, rerr := os.Stat(resolved); rerr == nil {
					return resolved
				}
			}
		}
	}
	return binding.Transcript
}

func loadClaude(m model.Manifest, s *model.Snapshot, state *runState, ctx context.Context) {
	if state.nativeFrozen && state.claude != nil {
		c := state.claude
		s.Agents[0].ID = c.root.ID
		s.Agents[0].Source = c.path
		s.Source = c.path
		s.Title = c.main.claudeTitles.title()
		s.TitleManual = c.main.customTitle != ""
		if m.ForkSourceID != "" {
			s.Created = m.Created
		} else if !c.main.created.IsZero() {
			s.Created = c.main.created
		}
		s.Agents = cloneAgentsWithRoot(c.root, c.base.Agents)
		agentIdx := claudeBuildAgentIndex(s.Agents)
		s.Rules = slices.Clone(c.main.rules)
		s.Tasks = slices.Clone(c.base.Tasks)
		if c.mainWarning != "" {
			s.Warnings = append(s.Warnings, c.mainWarning)
		}
		s.Observed = c.observed
		if !c.observed && c.mainWarning == "" {
			s.Source = "Waiting for Claude's first message"
		}
		for _, name := range c.subFiles {
			id := strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), ".jsonl")
			if sub := c.subs[id]; sub != nil && !(sub.file.pastCutoff && !sub.file.seenAny) {
				c.mergeSubIndexed(s, agentIdx, id, sub)
			}
		}
		wfIDs := make([]string, 0, len(c.runs))
		for id, r := range c.runs {
			if r == nil || r.postExit {
				continue
			}
			wfIDs = append(wfIDs, id)
		}
		sort.Strings(wfIDs)
		for _, id := range wfIDs {
			r := c.runs[id]
			for _, agent := range r.order {
				if !r.have[agent] {
					continue
				}
				if sub := c.subs[agent]; sub != nil && !(sub.file.pastCutoff && !sub.file.seenAny) {
					c.mergeSubIndexed(s, agentIdx, agent, sub)
					r.applyWorkflowAgentMetaIndexed(s, agentIdx, id, agent)
				}
			}
		}
		readHooksWith(m, s, &state.hooks, c.openCalls())
		c.main.reconcileBackgroundWithStop(&s.Agents[0], state.hooks.latestStopEvent())
		c.settleWorkflowsWithHookSummary(s, state.hooks.latestStopEvent(), state.hooks.latestEnd)
		s.HookFailure, s.UserHookFailures = c.hookFailuresAt(m, state.hooks.lastNonLoomHookAt)
		loadClaudeTasks(m, s)
		launches := slices.Clone(c.main.launches)
		for _, sub := range c.subs {
			if sub.file.pastCutoff && !sub.file.seenAny {
				continue
			}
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
		return
	}
	binding := BindExplicit(m)
	path := binding.Transcript
	// Only a managed hook can supply a synthetic worktree path. A history
	// read with an explicit path must never search a sibling project.
	if m.ID != "" || path == "" {
		path = claudeTranscript(m, binding)
	}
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
	newSession := func() *claudeSession {
		c := newClaudeSession(path, s.Agents[0], m.Created)
		c.main.owners.index = &promptIndex{history: state.history}
		c.main.resumePrompts = make(map[string]bool)
		return c
	}
	c := state.claude
	if c == nil || c.path != path {
		if c != nil && state.keep {
			state.rebuild = true // rebound: the new session is read from its start elsewhere
			return
		}
		c = newSession()
	}
	c.before = state.exitCutoff
	c.main.before = c.before
	for _, sub := range c.subs {
		if sub != nil && sub.file != nil {
			sub.file.before = c.before
		}
	}
	err := c.main.parseContext(ctx, &c.root, &c.base, c.links, after)
	if errors.Is(err, errTruncated) {
		if state.keep {
			state.rebuild = true
			return
		}
		c = newSession()
		c.before = state.exitCutoff
		c.main.before = c.before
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
	s.Agents = cloneAgentsWithRoot(c.root, c.base.Agents)
	agentIdx := claudeBuildAgentIndex(s.Agents)
	s.Rules = slices.Clone(c.main.rules)
	s.Tasks = slices.Clone(c.base.Tasks)
	if os.IsNotExist(err) {
		s.Source = "Waiting for Claude's first message"
		c.observed, c.mainWarning = false, ""
	} else if err != nil {
		c.observed, c.mainWarning = false, "主会话记录："+err.Error()
		s.Warnings = append(s.Warnings, c.mainWarning)
	} else {
		c.observed, c.mainWarning = true, ""
		s.Observed = true
	}
	// Native subagent transcripts live below this exact root session directory.
	dir := filepath.Join(filepath.Dir(path), strings.TrimSuffix(filepath.Base(path), ".jsonl"), "subagents")
	var subDirMod time.Time
	dirInfo, statErr := os.Stat(dir)
	switch {
	case statErr == nil && dirInfo.IsDir():
		subDirMod = dirInfo.ModTime()
		if !subDirMod.Equal(c.subDirMod) || c.subFiles == nil {
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				c.subDirMod, c.subFiles = time.Time{}, nil
				if !os.IsNotExist(readErr) {
					s.Warnings = append(s.Warnings, "子 Agent 记录："+readErr.Error())
				}
			} else {
				files := make([]string, 0, len(entries))
				for _, e := range entries {
					if !e.IsDir() && strings.HasPrefix(e.Name(), "agent-") && strings.HasSuffix(e.Name(), ".jsonl") {
						files = append(files, e.Name())
					}
				}
				c.subFiles = files
				c.subDirMod = subDirMod
			}
		}
	case os.IsNotExist(statErr):
		c.subDirMod, c.subFiles = time.Time{}, nil
	case statErr != nil:
		c.subDirMod, c.subFiles = time.Time{}, nil
		s.Warnings = append(s.Warnings, "子 Agent 记录："+statErr.Error())
	default:
		c.subDirMod, c.subFiles = time.Time{}, nil
		if _, readErr := os.ReadDir(dir); readErr != nil && !os.IsNotExist(readErr) {
			s.Warnings = append(s.Warnings, "子 Agent 记录："+readErr.Error())
		}
	}
	for _, name := range c.subFiles {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), ".jsonl")
		c.readSubIndexed(s, agentIdx, id, filepath.Join(dir, name), subDirMod)
	}
	// Workflow runs keep their agents one level deeper (FT99-01).
	if ctx != nil && ctx.Err() != nil {
		return
	}
	c.readWorkflowsIndexed(s, agentIdx, filepath.Dir(dir))
	if ctx != nil && ctx.Err() != nil {
		return
	}
	readHooksWith(m, s, &state.hooks, c.openCalls())
	c.main.reconcileBackgroundWithStop(&s.Agents[0], state.hooks.latestStopEvent())
	c.settleWorkflowsWithHookSummary(s, state.hooks.latestStopEvent(), state.hooks.latestEnd)
	s.HookFailure, s.UserHookFailures = c.hookFailuresAt(m, state.hooks.lastNonLoomHookAt)
	loadClaudeTasks(m, s)
	launches := slices.Clone(c.main.launches)
	for _, sub := range c.subs {
		if sub.file.pastCutoff && !sub.file.seenAny {
			continue
		}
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

func (c *claudeSession) openCalls() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	if c.main != nil && len(c.main.calls) > 0 {
		m := make(map[string]bool, len(c.main.calls))
		for id := range c.main.calls {
			if id != "" {
				m[id] = true
			}
		}
		if len(m) > 0 {
			out[""] = m
		}
	}
	for subID, sub := range c.subs {
		if sub == nil || sub.file == nil || len(sub.file.calls) == 0 {
			continue
		}
		m := make(map[string]bool, len(sub.file.calls))
		for id := range sub.file.calls {
			if id != "" {
				m[id] = true
			}
		}
		if len(m) > 0 {
			out[subID] = m
		}
	}
	return out
}

func claudeBuildAgentIndex(agents []model.Agent) map[string]int {
	idx := make(map[string]int, len(agents))
	for i := range agents {
		if _, exists := idx[agents[i].ID]; !exists {
			idx[agents[i].ID] = i
		}
	}
	return idx
}

// readSub parses a subagent transcript into c.subs[id] and merges it into s.
func (c *claudeSession) readSub(s *model.Snapshot, id, source string, dirMod time.Time) {
	c.readSubIndexed(s, nil, id, source, dirMod)
}

func (c *claudeSession) readSubIndexed(s *model.Snapshot, agentIdx map[string]int, id, source string, dirMod time.Time) {
	sub := c.subs[id]
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if sub == nil {
			sub = &claudeSub{file: newClaudeFile(source), agent: model.Agent{ID: id, ParentID: firstNonEmpty(s.Agents[0].ID, "main"), Kind: "subagent", Status: model.Unknown, Source: source}}
			sub.file.hookSince = c.since
		}
		sub.file.before = c.before
		sub.file.jsonl.reader = c.readSource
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
	if sub.file.pastCutoff && !sub.file.seenAny {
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
	c.mergeSubIndexed(s, agentIdx, id, sub)
}

func (c *claudeSession) mergeSub(s *model.Snapshot, id string, sub *claudeSub) {
	c.mergeSubIndexed(s, nil, id, sub)
}

func (c *claudeSession) mergeSubIndexed(s *model.Snapshot, agentIdx map[string]int, id string, sub *claudeSub) {
	if sub == nil {
		return
	}
	a := sub.agent.Clone()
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
	var existing *model.Agent
	if agentIdx != nil {
		if i, ok := agentIdx[id]; ok {
			existing = &s.Agents[i]
		}
	} else {
		existing = agentByID(s, id)
	}
	if existing != nil {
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
			if a.Status != model.Active {
				a.SettleTools(a.StatusAt)
			}
			if a.Status.Ended() && a.Ask != nil && !a.Ask.At.After(a.StatusAt) {
				a.Ask = nil
			}
		}
		*existing = a
	} else {
		if agentIdx != nil {
			agentIdx[id] = len(s.Agents)
		}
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

func cloneAgentsWithRoot(root model.Agent, base []model.Agent) []model.Agent {
	if len(base) == 0 {
		return []model.Agent{root.Clone()}
	}
	out := make([]model.Agent, len(base))
	out[0] = root.Clone()
	for i := 1; i < len(base); i++ {
		out[i] = base[i].Clone()
	}
	return out
}

func parseClaude(path string, agent *model.Agent, s *model.Snapshot, links map[string]string) error {
	return newClaudeFile(path).parse(agent, s, links, time.Time{})
}

// claudeRawJSON aliases the backing line slice without copying during
// json.Unmarshal. Values are strictly scoped to one visit(line) callback.
type claudeRawJSON []byte

func (r *claudeRawJSON) UnmarshalJSON(b []byte) error {
	*r = b
	return nil
}

type claudeLazyString struct {
	raw     claudeRawJSON
	decoded bool
	val     string
}

func (s *claudeLazyString) value() string {
	if s == nil {
		return ""
	}
	if !s.decoded {
		s.decoded = true
		b := bytes.TrimSpace(s.raw)
		if len(b) > 0 && b[0] == '"' {
			_ = json.Unmarshal(b, &s.val)
		}
	}
	return s.val
}

func claudeLazyStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case *claudeLazyString:
		return x.value()
	default:
		return ""
	}
}

type claudeRawTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type claudeLazyContent struct {
	raw     claudeRawJSON
	decoded bool
	isStr   bool
	strVal  string
	blocks  []claudeRawTextBlock
}

var (
	claudeRunIDNeedle  = []byte("Run ID:")
	claudeTaskIDNeedle = []byte("Task ID:")
	claudeImageNeedle  = []byte(`"image"`)
)

func (c *claudeLazyContent) hasRunIDHint() bool {
	return c != nil && len(c.raw) > 0 && bytes.Contains(c.raw, claudeRunIDNeedle)
}

func (c *claudeLazyContent) decode() {
	if c == nil || c.decoded {
		return
	}
	c.decoded = true
	b := bytes.TrimSpace(c.raw)
	if len(b) == 0 {
		return
	}
	switch b[0] {
	case '"':
		if json.Unmarshal(b, &c.strVal) == nil {
			c.isStr = true
		}
	case '[':
		if json.Unmarshal(b, &c.blocks) != nil {
			var items []claudeRawJSON
			if json.Unmarshal(b, &items) == nil {
				c.blocks = make([]claudeRawTextBlock, 0, len(items))
				for _, item := range items {
					var blk claudeRawTextBlock
					if json.Unmarshal(item, &blk) == nil {
						c.blocks = append(c.blocks, blk)
					}
				}
			}
		}
	}
}

func (c *claudeLazyContent) resultText() string {
	if c == nil {
		return ""
	}
	c.decode()
	if c.isStr {
		return c.strVal
	}
	var parts []string
	for _, b := range c.blocks {
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func (c *claudeLazyContent) contentText() string {
	if c == nil {
		return ""
	}
	c.decode()
	if c.isStr {
		return ""
	}
	var parts []string
	for _, b := range c.blocks {
		switch b.Type {
		case "input_text", "output_text", "text", "Text":
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func claudeContentResultText(v any) string {
	if c, ok := v.(*claudeLazyContent); ok {
		return c.resultText()
	}
	return claudeResultText(v)
}

func claudeToolResultText(v any) string {
	if c, ok := v.(*claudeLazyContent); ok {
		c.decode()
		if c.isStr {
			return c.strVal
		}
		return c.contentText()
	}
	if s := str(v); s != "" {
		return s
	}
	return contentText(v)
}

func claudeJoinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

type claudeUsageWire struct {
	InputTokens              float64       `json:"input_tokens"`
	CacheCreationInputTokens float64       `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     float64       `json:"cache_read_input_tokens"`
	CacheCreation            claudeRawJSON `json:"cache_creation"`
}

type claudeContentBlockWire struct {
	Type      string        `json:"type"`
	Text      string        `json:"text"`
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Input     claudeRawJSON `json:"input"`
	ToolUseID string        `json:"tool_use_id"`
	IsError   bool          `json:"is_error"`
	Content   claudeRawJSON `json:"content"`
	Source    claudeRawJSON `json:"source"`
}

type claudeMessageWire struct {
	ID         string           `json:"id"`
	Model      string           `json:"model"`
	StopReason string           `json:"stop_reason"`
	Usage      *claudeUsageWire `json:"usage"`
	Content    claudeRawJSON    `json:"content"`
}

type claudeToolUseResultFileWire struct {
	StartLine  float64       `json:"startLine"`
	NumLines   float64       `json:"numLines"`
	TotalLines float64       `json:"totalLines"`
	FilePath   string        `json:"filePath"`
	Content    claudeRawJSON `json:"content"`
}

type claudeToolUseResultTaskWire struct {
	ID string `json:"id"`
}

type claudeToolUseResultWire struct {
	Type              string        `json:"type"`
	File              claudeRawJSON `json:"file"`
	BackgroundTaskID  string        `json:"backgroundTaskId"`
	Description       string        `json:"description"`
	TaskID            string        `json:"taskId"`
	TaskIDSnake       string        `json:"task_id"`
	ShellID           string        `json:"shell_id"`
	Stdout            claudeRawJSON `json:"stdout"`
	Success           bool          `json:"success"`
	AgentID           string        `json:"agentId"`
	AgentIDSnake      string        `json:"agent_id"`
	Status            string        `json:"status"`
	Task              claudeRawJSON `json:"task"`
	SearchCount       *float64      `json:"searchCount"`
	RunID             string        `json:"runId"`
	RunIDSnake        string        `json:"run_id"`
	ScriptPath        string        `json:"scriptPath"`
	ScriptPathSnake   string        `json:"script_path"`
	WorkflowName      string        `json:"workflowName"`
	WorkflowNameSnake string        `json:"workflow_name"`
	Summary           string        `json:"summary"`
}

type claudeOriginWire struct {
	Kind  string `json:"kind"`
	MsgID string `json:"msg_id"`
}

type claudeAttachmentWire struct {
	Type        string        `json:"type"`
	Timestamp   string        `json:"timestamp"`
	Files       claudeRawJSON `json:"files"`
	Content     claudeRawJSON `json:"content"`
	Command     string        `json:"command"`
	HookEvent   string        `json:"hookEvent"`
	HookName    string        `json:"hookName"`
	Stderr      string        `json:"stderr"`
	CommandMode string        `json:"commandMode"`
	Origin      claudeRawJSON `json:"origin"`
	Prompt      claudeRawJSON `json:"prompt"`
}

type claudeRuleFileWire struct {
	Path    string `json:"path"`
	Type    string `json:"type"`
	Content string `json:"content"`
}

type claudeWireRecord struct {
	Type                string             `json:"type"`
	Timestamp           string             `json:"timestamp"`
	SessionID           string             `json:"sessionId"`
	UUID                string             `json:"uuid"`
	ParentUUID          string             `json:"parentUuid"`
	CWD                 string             `json:"cwd"`
	IsMeta              bool               `json:"isMeta"`
	IsCompactSummary    bool               `json:"isCompactSummary"`
	QueueTranscriptOnly bool               `json:"queueTranscriptOnly"`
	TranscriptOnly      bool               `json:"isVisibleInTranscriptOnly"`
	IsSidechain         bool               `json:"isSidechain"`
	ParentToolUseID     string             `json:"parent_tool_use_id"`
	IsAPIErrorMessage   bool               `json:"isApiErrorMessage"`
	Error               claudeRawJSON      `json:"error"`
	TurnOrigin          string             `json:"turnOrigin"`
	PromptSource        string             `json:"promptSource"`
	Origin              claudeRawJSON      `json:"origin"`
	CustomTitle         *string            `json:"customTitle"`
	AITitle             string             `json:"aiTitle"`
	Summary             string             `json:"summary"`
	Effort              string             `json:"effort"`
	Message             *claudeMessageWire `json:"message"`
	ToolUseResult       claudeRawJSON      `json:"toolUseResult"`
	ToolUseResultSnake  claudeRawJSON      `json:"tool_use_result"`
	// system record fields
	Subtype         string        `json:"subtype"`
	CompactMetadata claudeRawJSON `json:"compactMetadata"`
	OriginalModel   string        `json:"originalModel"`
	FallbackModel   string        `json:"fallbackModel"`
	Trigger         string        `json:"trigger"`
	RetryAttempt    float64       `json:"retryAttempt"`
	MaxRetries      float64       `json:"maxRetries"`
	// queue-operation record fields
	Operation string        `json:"operation"`
	Content   claudeRawJSON `json:"content"`
	// attachment record field
	Attachment claudeRawJSON `json:"attachment"`
}

func claudePlanOwnerWire(agent *model.Agent, w *claudeWireRecord) bool {
	if agent.ParentID != "" {
		return true
	}
	return !w.IsSidechain && w.ParentToolUseID == ""
}

func claudeContentTextBlocks(blocks []claudeContentBlockWire) string {
	var parts []string
	for i := range blocks {
		switch blocks[i].Type {
		case "input_text", "output_text", "text", "Text":
			if blocks[i].Text != "" {
				parts = append(parts, blocks[i].Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func claudeInterruptWire(contentStr string, blocks []claudeContentBlockWire) bool {
	const mark = "[request interrupted by user"
	if contentStr != "" {
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentStr)), mark)
	}
	for i := range blocks {
		if blocks[i].Type == "text" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(blocks[i].Text)), mark) {
			return true
		}
	}
	return false
}

// Esc follows the same parent chain as a reply. An old branch's stop
// must not interrupt the latest question or dismiss its pending ask.
func (f *claudeFile) interrupt(a *model.Agent, uuid, parent string, at time.Time) {
	if parent == "" {
		f.inRelay = false // Esc is a user action, even just after a relay
	}
	if f.owners.current != nil || f.inRelay {
		owner := f.recordOwner(a, uuid, parent)
		f.owners.interrupt(a, owner, f.jsonl.offset)
		if owner != f.owners.current {
			return
		}
	}
	model.SetAgentStatus(a, model.Done, at)
	if a.Status == model.Done && a.StatusAt.Equal(at) {
		a.Interrupted = true
	}
	f.clearAsk(a, at)
}

func claudeHarnessTurnWire(w *claudeWireRecord, contentStr string, blocks []claudeContentBlockWire) bool {
	if w.IsCompactSummary || w.QueueTranscriptOnly || claudeInterruptWire(contentStr, blocks) {
		return false
	}
	for i := range blocks {
		if blocks[i].Type == "tool_result" {
			return false
		}
	}
	switch w.TurnOrigin {
	case "scheduled", "peer":
		return true
	}
	if w.IsMeta {
		return false
	}
	text := contentStr
	if text == "" {
		text = claudeContentTextBlocks(blocks)
	}
	switch leadingTagName(harnessTextHead(text)) {
	case "teammate-message", "agent-message", "cross-session-message":
		return true
	}
	return false
}

func addClaudeMessage(a *model.Agent, role, text, id string, at time.Time) {
	e := model.Entry{Time: at, Role: role, Text: text, NativeID: id}
	if role == "user" {
		if effort := claudeEffortFromLocalCommand(text); effort != "" {
			a.Effort = effort
		}
		// A pasted example can start with the same tag as a native injection.
		// Classify the original block before removing its paste wrapper.
		if isHarnessInjectedUserText(text) {
			e.Origin = model.EntryHarness
		} else {
			e.Text = UnwrapPastedContent(text)
		}
	}
	a.Entries = model.AddEntry(a.Entries, e)
}

func claudeUserPromptWire(contentStr string, blocks []claudeContentBlockWire, directImages []model.Image) (string, []model.Image) {
	if contentStr != "" {
		if isHarnessInjectedUserText(contentStr) {
			return "", nil
		}
		return contentStr, nil
	}
	if len(blocks) == 0 {
		return "", nil
	}
	var parts []string
	for i := range blocks {
		if blocks[i].Type != "text" {
			continue
		}
		text := blocks[i].Text
		if strings.TrimSpace(text) == "" || isHarnessInjectedUserText(text) {
			continue
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n"), directImages
}

// A phone Stop starts Claude's acknowledgement turn. Only a later user
// instruction can resume the work, irrespective of how that turn ends.
func (f *claudeFile) personaPrompt(a *model.Agent, s *model.Snapshot, id, text string, stamp time.Time, stop bool) {
	a.Wakeup = nil
	e := model.Entry{Time: stamp, Role: "user", Text: text, NativeID: id}
	if stop {
		e.Origin = model.EntryPersonaStop
		f.clearAsk(a, stamp)
	} else {
		a.UserTurns = model.AddUserTurn(a.UserTurns, e)
		if s != nil && a.Task == "" {
			a.Task = promptTitle(text)
		}
	}
	f.prompt(a, e)
	a.Entries = model.AddEntry(a.Entries, e)
	if !stamp.Before(a.StatusAt) {
		clear(f.resumePrompts)
		a.AutoContinueHeld = stop
	}
	model.SetAgentStatus(a, model.Active, stamp)
	f.replied = false
}

// As in claudeMatchPrompt, an image alone is input. An image accompanying
// only filtered harness text is part of that injected message.
func (f *claudeFile) resumeOnPrompt(a *model.Agent, id, text string, imageOnly bool, stamp time.Time) {
	if stamp.Before(a.StatusAt) || !imageOnly && strings.TrimSpace(UnwrapPastedContent(text)) == "" {
		return
	}
	if f.resumePrompts != nil && id != "" {
		f.resumePrompts[id] = true
		return
	}
	a.AutoContinueHeld = false
}

func claudeTranscriptOnly(o object) bool {
	return o["queueTranscriptOnly"] == true || o["isVisibleInTranscriptOnly"] == true
}

func claudeHumanRecord(o object) bool {
	return !claudeTranscriptOnly(o) && claudeHumanSource(str(nested(o["origin"], "kind")), str(o["promptSource"]), str(o["turnOrigin"]))
}

func (f *claudeFile) noteRuleRereadWire(tur *claudeToolUseResultWire, at time.Time) {
	if tur == nil || tur.Type != "text" || len(tur.File) == 0 {
		return
	}
	fb := bytes.TrimSpace(tur.File)
	if len(fb) == 0 || fb[0] != '{' {
		return
	}
	var fw claudeToolUseResultFileWire
	if json.Unmarshal(fb, &fw) != nil {
		return
	}
	if fw.StartLine != 1 || fw.NumLines < fw.TotalLines {
		return
	}
	if i := slices.IndexFunc(f.rules, func(x model.RuleFile) bool { return x.Path == fw.FilePath }); i >= 0 && at.After(f.rules[i].Read) {
		ls := claudeLazyString{raw: fw.Content}
		f.rules[i].Read, f.rules[i].Bytes = at, len(ls.value())
	}
}

func (f *claudeFile) applyToolUseWire(w *claudeWireRecord, blk *claudeContentBlockWire, agent *model.Agent, s *model.Snapshot, stamp time.Time) (asked bool) {
	name := blk.Name
	callID := blk.ID
	rawIn := bytes.TrimSpace(blk.Input)
	isObj := len(rawIn) > 0 && rawIn[0] == '{'

	var (
		activity string
		bgDesc   string
		edits    []model.Change
		wakeup   *model.Wakeup
		inObj    object
		needObj  bool
	)

	decodeObj := func() object {
		if inObj == nil && isObj {
			_ = json.Unmarshal(rawIn, &inObj)
		}
		return inObj
	}

	switch name {
	case "Bash":
		var in struct {
			Command         string `json:"command"`
			Description     string `json:"description"`
			RunInBackground bool   `json:"run_in_background"`
		}
		if isObj && json.Unmarshal(rawIn, &in) == nil {
			cwd := firstNonEmpty(w.CWD, agent.Cwd)
			noteCommandEffect(agent, callID, in.Command, stamp)
			f.shellCalls[callID] = shellCall{command: in.Command, cwd: cwd}
			if in.Command != "" {
				agent.Commands.Start(model.Command{ID: callID, Command: in.Command, Cwd: cwd, Started: stamp, Background: in.RunInBackground})
			}
			activity = describeCommand(in.Command)
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
			if dispatchCommand(in.Command) {
				f.dispatchCalls[callID] = true
			}
			if cli := externalTaskCLI(in.Command); cli != "" {
				f.launchCalls[callID] = cli
			}
			if ops := ephemeralOps(in.Command); len(ops) > 0 {
				f.ephemeralCalls[callID] = ephemeralCall{ops: ops, at: stamp}
			}
			commandStarted(agent, callID, in.Command, stamp)
		} else {
			needObj = true
		}
	case "Read":
		var in struct {
			FilePath    string `json:"file_path"`
			Description string `json:"description"`
			Command     string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "读 " + filepath.Base(in.FilePath)
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
		} else {
			needObj = true
		}
	case "Edit":
		var in struct {
			FilePath    string `json:"file_path"`
			NewString   string `json:"new_string"`
			OldString   string `json:"old_string"`
			Description string `json:"description"`
			Command     string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "改 " + filepath.Base(in.FilePath)
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
			edits = []model.Change{{Path: in.FilePath, Kind: "update", Added: lineCount(in.NewString), Removed: lineCount(in.OldString), At: stamp}}
		} else {
			needObj = true
		}
	case "MultiEdit":
		var in struct {
			FilePath    string `json:"file_path"`
			Description string `json:"description"`
			Command     string `json:"command"`
			Edits       []struct {
				NewString string `json:"new_string"`
				OldString string `json:"old_string"`
			} `json:"edits"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "改 " + filepath.Base(in.FilePath)
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
			c := model.Change{Path: in.FilePath, Kind: "update", At: stamp}
			for _, e := range in.Edits {
				c.Added += lineCount(e.NewString)
				c.Removed += lineCount(e.OldString)
			}
			edits = []model.Change{c}
		} else {
			needObj = true
		}
	case "Write":
		var in struct {
			FilePath    string `json:"file_path"`
			Content     string `json:"content"`
			Description string `json:"description"`
			Command     string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "改 " + filepath.Base(in.FilePath)
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
			edits = []model.Change{{Path: in.FilePath, Kind: "write", Added: lineCount(in.Content), At: stamp}}
		} else {
			needObj = true
		}
	case "NotebookEdit":
		var in struct {
			NotebookPath string `json:"notebook_path"`
			Description  string `json:"description"`
			Command      string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "改 " + filepath.Base(in.NotebookPath)
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
			edits = []model.Change{{Path: in.NotebookPath, Kind: "update", At: stamp}}
		} else {
			needObj = true
		}
	case "Grep":
		var in struct {
			Pattern     string `json:"pattern"`
			Description string `json:"description"`
			Command     string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "搜 " + in.Pattern
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
		} else {
			needObj = true
		}
	case "Glob":
		var in struct {
			Pattern     string `json:"pattern"`
			Description string `json:"description"`
			Command     string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "找 " + in.Pattern
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
		} else {
			needObj = true
		}
	case "WebFetch":
		var in struct {
			URL         string `json:"url"`
			Description string `json:"description"`
			Command     string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			if u, err := url.Parse(in.URL); err == nil && u.Host != "" {
				activity = "读网页 " + u.Host
			} else {
				activity = "读网页"
			}
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
		} else {
			needObj = true
		}
	case "WebSearch":
		var in struct {
			Query       string `json:"query"`
			Description string `json:"description"`
			Command     string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "搜索 " + in.Query
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
			f.searches[callID] = model.Entry{Time: stamp, Text: activity}
		} else {
			needObj = true
		}
	case "Skill":
		var in struct {
			Skill       string `json:"skill"`
			Description string `json:"description"`
			Command     string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "使用技能 " + in.Skill
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
		} else {
			needObj = true
		}
	case "KillShell", "TaskStop":
		var in struct {
			ShellID     string `json:"shell_id"`
			TaskIDSnake string `json:"task_id"`
			TaskID      string `json:"taskId"`
			Description string `json:"description"`
			Command     string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			f.stopCalls[callID] = firstNonEmpty(in.ShellID, in.TaskIDSnake, in.TaskID)
			activity = name
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
		} else {
			needObj = true
		}
	case "Agent", "Task":
		var in struct {
			Description  string `json:"description"`
			SubagentType string `json:"subagent_type"`
			Prompt       string `json:"prompt"`
			Command      string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "派出 " + firstNonEmpty(in.Description, in.SubagentType, "子 Agent")
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
			f.dispatchCalls[callID] = true
			title := in.Description
			if title == "" {
				title = in.Prompt
			}
			f.toolTitles[callID] = model.Clip(model.OneLine(title), 100)
			agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: "delegated · " + in.SubagentType, Text: title})
			if s != nil {
				taskID := "delegate:" + callID
				s.Tasks = append(s.Tasks, model.Task{ID: taskID, DisplayID: "D" + fmt.Sprint(len(f.toolTitles)), Title: f.toolTitles[callID], Description: in.Prompt, Status: model.Active, StatusAt: stamp, Entries: []model.Entry{{Time: stamp, Role: "native call", Text: callID}}})
			}
		} else {
			needObj = true
		}
	case "ScheduleWakeup":
		var in struct {
			DelaySeconds float64 `json:"delaySeconds"`
			Prompt       string  `json:"prompt"`
			Description  string  `json:"description"`
			Command      string  `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = name
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
			wakeup = &model.Wakeup{At: stamp.Add(time.Duration(in.DelaySeconds * float64(time.Second))), Prompt: in.Prompt, CallID: callID}
		} else {
			needObj = true
		}
	case "ExitPlanMode":
		var in struct {
			Description string `json:"description"`
			Command     string `json:"command"`
		}
		if !isObj || json.Unmarshal(rawIn, &in) == nil {
			activity = "提交计划"
			bgDesc = firstNonEmpty(in.Description, in.Command, activity)
		} else {
			needObj = true
		}
	case "TodoWrite", "TaskCreate", "TaskUpdate", "AskUserQuestion", "Workflow":
		needObj = true
	default:
		if server, tool, ok := strings.Cut(strings.TrimPrefix(name, "mcp__"), "__"); ok && strings.HasPrefix(name, "mcp__") {
			activity = server + " · " + tool
		} else {
			activity = name
		}
		if isObj {
			var in struct {
				Description string `json:"description"`
				Command     string `json:"command"`
			}
			if json.Unmarshal(rawIn, &in) == nil {
				bgDesc = firstNonEmpty(in.Description, in.Command, activity)
			} else {
				in := decodeObj()
				bgDesc = firstNonEmpty(str(in["description"]), str(in["command"]), activity)
			}
		} else {
			bgDesc = activity
		}
	}

	if needObj {
		in := decodeObj()
		if name == "Bash" {
			cwd := firstNonEmpty(w.CWD, agent.Cwd)
			noteCommandEffect(agent, callID, str(in["command"]), stamp)
			f.shellCalls[callID] = shellCall{command: str(in["command"]), cwd: cwd}
			if str(in["command"]) != "" {
				bg, _ := in["run_in_background"].(bool)
				agent.Commands.Start(model.Command{ID: callID, Command: str(in["command"]), Cwd: cwd, Started: stamp, Background: bg})
			}
		}
		if name == "KillShell" || name == "TaskStop" {
			f.stopCalls[callID] = firstNonEmpty(str(in["shell_id"]), str(in["task_id"]), str(in["taskId"]))
		}
		model.SetAgentStatus(agent, model.Active, stamp)
		activity = claudeToolActivity(name, in)
		agent.Act(activity, stamp)
		f.calls[callID] = claudeToolCall{activity, f.recordOwner(agent, w.UUID, w.ParentUUID)}
		f.backgroundCalls[callID] = model.BackgroundTask{Description: firstNonEmpty(str(in["description"]), str(in["command"]), activity), Started: stamp}
		agent.Wakeup = claudeWakeup(name, callID, in, stamp)
		if name == "WebSearch" {
			f.searches[callID] = model.Entry{Time: stamp, Text: activity}
		}
		if ed := claudeChanges(name, in, stamp); len(ed) > 0 {
			f.edits[callID] = ed
		}
		if name == "Agent" || name == "Task" || name == "Workflow" || name == "Bash" && dispatchCommand(str(in["command"])) {
			f.dispatchCalls[callID] = true
		}
		if cli := externalTaskCLI(str(in["command"])); name == "Bash" && cli != "" {
			f.launchCalls[callID] = cli
		}
		if ops := ephemeralOps(str(in["command"])); name == "Bash" && len(ops) > 0 {
			f.ephemeralCalls[callID] = ephemeralCall{ops: ops, at: stamp}
		}
		if name == "Workflow" {
			f.workflowCall(callID, in, stamp)
		}
		if name == "Bash" {
			commandStarted(agent, callID, str(in["command"]), stamp)
		}
		if name == "AskUserQuestion" {
			if ask := claudeAsk(in, stamp); ask != nil {
				ask.ID = callID
				agent.Ask = ask
				f.asks[callID] = true
				asked = true
			}
		}
		if name == "Agent" || name == "Task" {
			title := str(in["description"])
			if title == "" {
				title = str(in["prompt"])
			}
			f.toolTitles[callID] = model.Clip(model.OneLine(title), 100)
			agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: "delegated · " + str(in["subagent_type"]), Text: title})
			if s != nil {
				taskID := "delegate:" + callID
				s.Tasks = append(s.Tasks, model.Task{ID: taskID, DisplayID: "D" + fmt.Sprint(len(f.toolTitles)), Title: f.toolTitles[callID], Description: str(in["prompt"]), Status: model.Active, StatusAt: stamp, Entries: []model.Entry{{Time: stamp, Role: "native call", Text: callID}}})
			}
		}
		if s != nil && name == "TaskUpdate" {
			f.taskUpdates[callID] = in
		}
		if claudePlanOwnerWire(agent, w) {
			f.plan.call(agent, name, callID, in, stamp)
		}
		return asked
	}

	model.SetAgentStatus(agent, model.Active, stamp)
	agent.Act(activity, stamp)
	f.calls[callID] = claudeToolCall{activity, f.recordOwner(agent, w.UUID, w.ParentUUID)}
	f.backgroundCalls[callID] = model.BackgroundTask{Description: bgDesc, Started: stamp}
	agent.Wakeup = wakeup
	if len(edits) > 0 {
		f.edits[callID] = edits
	}
	return false
}

func (f *claudeFile) applyUserOrAssistantWire(
	w *claudeWireRecord,
	contentStr string,
	blocks []claudeContentBlockWire,
	origin claudeOriginWire,
	tur *claudeToolUseResultWire,
	hasTUR bool,
	errStr string,
	agent *model.Agent,
	s *model.Snapshot,
	links map[string]string,
	after time.Time,
) {
	stamp := when(w.Timestamp)
	if !stamp.IsZero() && (after.IsZero() || !stamp.Before(after)) && (f.created.IsZero() || stamp.Before(f.created)) {
		f.created = stamp
	}
	if w.Type == "user" && hasTUR && len(f.rules) > 0 {
		f.noteRuleRereadWire(tur, stamp)
	}
	if !after.IsZero() && (stamp.IsZero() || stamp.Before(after)) {
		return
	}
	agent.Note(stamp)
	msg := w.Message
	nativeID := w.UUID
	if w.Type == "assistant" {
		f.replied = true
		if effort := model.Clip(model.OneLine(w.Effort), 40); effort != "" {
			agent.Effort = effort
		}
		if msg != nil {
			if agent.Fallback.From != "" && msg.Model == agent.Fallback.From {
				agent.Fallback = model.ModelFallback{}
			}
			if u := msg.Usage; u != nil {
				if total := int(u.InputTokens) + int(u.CacheCreationInputTokens) + int(u.CacheReadInputTokens); total > 0 {
					agent.Usage.Context = total
					agent.Usage.At = stamp
				}
				if msg.Model != "" && msg.Model != "<synthetic>" {
					agent.Usage.Model = model.Clip(model.OneLine(msg.Model), 120)
				}
			}
		}
	}
	if w.Type == "user" && origin.Kind == "task-notification" && w.PromptSource == "system" && w.TurnOrigin == "task_notification" {
		if len(blocks) > 0 {
			addClaudeImagesList(agent, collectClaudeImagesWire(blocks, false).images, model.Entry{Time: stamp, Role: w.Type})
		}
		text := contentStr
		if text == "" {
			text = claudeContentTextBlocks(blocks)
		}
		if n, ok := parseClaudeNotification(text); ok {
			f.settleWorkflowNotification(n, stamp)
		}
		if s != nil {
			applyClaudeNotification(s, agent.ID, text, stamp)
		}
		f.endBackground(agent, text, stamp)
		model.SetAgentStatus(agent, model.Active, stamp)
		f.replied = false
		return
	}
	entryImages := collectClaudeImagesWire(blocks, true)
	var prompted bool
	if w.Type == "user" && !w.IsMeta && !w.IsCompactSummary {
		uText, uImages := claudeUserPromptWire(contentStr, blocks, entryImages.direct)
		if uText != "" || len(uImages) > 0 {
			var peerKey string
			if origin.MsgID != "" {
				peerKey = "peer_msg:" + origin.MsgID
			}
			if !f.noteCommandKeys(w.UUID, peerKey) {
				return
			}
			addUserTurn(agent, nativeID, uText, stamp, uImages)
			f.prompt(agent, model.Entry{Time: stamp, Role: "user", NativeID: nativeID, Text: uText})
			trimUserTurnImages(agent)
			if agent.AutoContinueHeld && !w.QueueTranscriptOnly && !w.TranscriptOnly && claudeHumanSource(origin.Kind, w.PromptSource, w.TurnOrigin) {
				imageOnly := len(uImages) > 0 && strings.TrimSpace(claudeContentTextBlocks(blocks)) == ""
				f.resumeOnPrompt(agent, nativeID, uText, imageOnly, stamp)
			}
			prompted = true
		}
	}
	titled := w.Type == "user" && s != nil && agent.Task == "" && !w.IsMeta && !w.IsCompactSummary
	started := prompted || (w.Type == "user" && claudeHarnessTurnWire(w, contentStr, blocks))
	if started {
		agent.Wakeup = nil
	}
	if contentStr != "" {
		addClaudeMessage(agent, w.Type, contentStr, nativeID, stamp)
		if titled {
			agent.Task = promptTitle(contentStr)
		}
	}
	asked := false
	imageCursor := 0
	for i := range blocks {
		blk := &blocks[i]
		firstImage := imageCursor
		for imageCursor < len(entryImages.topBlocks) && entryImages.topBlocks[imageCursor] == i {
			imageCursor++
		}
		if firstImage < imageCursor {
			addClaudeImagesList(agent, entryImages.images[firstImage:imageCursor], model.Entry{Time: stamp, Role: w.Type})
		}
		switch blk.Type {
		case "text":
			addClaudeMessage(agent, w.Type, blk.Text, nativeID, stamp)
			if w.Type == "assistant" && agent.ParentID != "" {
				msgID := ""
				if msg != nil {
					msgID = msg.ID
				}
				f.reply(agent, msgID, blk.Text, stamp)
			}
			if titled && agent.Task == "" {
				agent.Task = promptTitle(blk.Text)
			}
		case "tool_use":
			if f.applyToolUseWire(w, blk, agent, s, stamp) {
				asked = true
			}
		case "tool_result":
			callID := blk.ToolUseID
			failed := blk.IsError
			var lazy *claudeLazyContent
			if len(blk.Content) > 0 {
				lazy = &claudeLazyContent{raw: blk.Content}
			}
			if failed {
				agent.FailEffect(callID)
			}
			commandReturned(agent, callID, func() (bool, string) { return failed, lazy.resultText() })
			if cmd := claudeBashResultID(agent.Commands, callID, failed, stamp); cmd != nil {
				noteCheck(agent, *cmd)
			}
			if wk := agent.Wakeup; wk != nil && wk.CallID == callID {
				agent.Wakeup = wakeupResult(wk, lazy.resultText(), failed, stamp)
			}
			if activity, ok := f.finishCall(callID, nativeID, w.ParentUUID); ok {
				r := model.ToolResult{Text: activity, At: stamp, Failed: failed, Wait: waitActivity(activity), Dispatch: f.dispatchCalls[callID] && !failed}
				if failed {
					r.Error = failureLine(lazy.resultText())
				}
				if call, ok := f.shellCalls[callID]; ok {
					var code *int
					var silent bool
					if failed {
						code, silent = claudeExit(lazy.resultText())
					}
					r = commandResult(call.command, stamp, commandEnd{Cwd: call.cwd, Code: code, Failed: failed, Silent: silent, Reason: r.Error})
				}
				agent.Result(r)
			}
			task, hadBgCall := f.backgroundCalls[callID]
			if hadBgCall {
				delete(f.backgroundCalls, callID)
			}
			if hasTUR && tur.BackgroundTaskID != "" && !failed {
				id := tur.BackgroundTaskID
				if !hadBgCall {
					task = model.BackgroundTask{Description: firstNonEmpty(tur.Description, id), Started: stamp}
				}
				if agent.Background == nil {
					agent.Background = map[string]model.BackgroundTask{}
				}
				task.Output = claudeTaskOutput(f.jsonl.path, lazy.resultText(), id)
				agent.Background[id] = task
				f.backgroundChanges[id] = stamp
				if f.launchedBackground == nil {
					f.launchedBackground = map[string]bool{}
				}
				f.launchedBackground[id] = true
			}
			if id, ok := f.stopCalls[callID]; ok {
				delete(f.stopCalls, callID)
				if hasTUR {
					id = firstNonEmpty(id, tur.TaskIDSnake, tur.TaskID, tur.ShellID)
				}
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
			if len(f.plan.creates) > 0 || len(f.plan.updates) > 0 {
				var taskID string
				var success bool
				if hasTUR {
					success = tur.Success
					if len(tur.Task) > 0 {
						tb := bytes.TrimSpace(tur.Task)
						if len(tb) > 0 && tb[0] == '{' {
							var tw claudeToolUseResultTaskWire
							if json.Unmarshal(tb, &tw) == nil {
								taskID = tw.ID
							}
						}
					}
				}
				f.plan.resultFields(agent, callID, failed, taskID, success, stamp)
			}
			if call, ok := f.searches[callID]; ok {
				delete(f.searches, callID)
				var sc *float64
				if hasTUR {
					sc = tur.SearchCount
				} else if sb := bytes.TrimSpace(w.ToolUseResultSnake); len(sb) > 0 && sb[0] == '{' {
					var sw struct {
						SearchCount *float64 `json:"searchCount"`
					}
					if json.Unmarshal(sb, &sw) == nil {
						sc = sw.SearchCount
					}
				}
				if sc != nil && !failed {
					agent.NoteSearch(callID, call.Text, call.Time, stamp, *sc > 0)
				}
			}
			if f.asks[callID] {
				delete(f.asks, callID)
				if agent.Ask != nil && agent.Ask.ID == callID {
					agent.Ask = nil
				}
			}
			delete(f.dispatchCalls, callID)
			delete(f.shellCalls, callID)
			var turPtr *claudeToolUseResultWire
			if hasTUR {
				turPtr = tur
			}
			f.workflowStartedWire(callID, failed, turPtr, lazy, stamp)
			if cli := f.launchCalls[callID]; cli != "" {
				delete(f.launchCalls, callID)
				var stdout string
				if hasTUR && len(tur.Stdout) > 0 {
					ls := claudeLazyString{raw: tur.Stdout}
					stdout = ls.value()
				}
				output := claudeJoinNonEmpty("\n", claudeToolResultText(lazy), stdout)
				f.launches = append(f.launches, externalLaunches(output, cli, agent.ID, stamp)...)
			}
			if call, ok := f.ephemeralCalls[callID]; ok {
				delete(f.ephemeralCalls, callID)
				var stdout string
				if hasTUR && len(tur.Stdout) > 0 {
					ls := claudeLazyString{raw: tur.Stdout}
					stdout = ls.value()
				}
				noteEphemeralEnv(agent, call, claudeJoinNonEmpty("\n", claudeToolResultText(lazy), stdout), failed, stamp)
			}
			if in, hasUpdate := f.taskUpdates[callID]; hasUpdate {
				delete(f.taskUpdates, callID)
				if s != nil && in != nil && !failed && hasTUR && tur.Success {
					applyClaudeTaskTool(s, "TaskUpdate", in, stamp)
				}
			}
			var childID, statusStr string
			if hasTUR {
				childID = tur.AgentID
				if childID == "" {
					childID = tur.AgentIDSnake
				}
				statusStr = tur.Status
			}
			childStatus := claudeSubagentResultStatus(statusStr, failed)
			if s != nil {
				if _, isDelegation := f.toolTitles[callID]; isDelegation {
					for i := range s.Tasks {
						t := &s.Tasks[i]
						if len(t.Entries) == 0 || t.Entries[0].Text != callID {
							continue
						}
						if childID != "" {
							t.Owner = childID
						}
						if childStatus.Ended() {
							model.SetTaskStatus(t, childStatus, stamp)
						}
					}
				}
			}
			if childID != "" {
				title := f.toolTitles[callID]
				if links != nil {
					links[childID] = title
				}
				if childStatus == model.Active {
					if f.asyncAgents == nil {
						f.asyncAgents = map[string]bool{}
					}
					f.asyncAgents[childID] = true
				}
				if s != nil && childID != agent.ID {
					child := agentByID(s, childID)
					if child == nil {
						s.Agents = append(s.Agents, model.Agent{ID: childID, ParentID: agent.ID, Name: title, Kind: "subagent", Status: model.Unknown, Task: title})
						child = &s.Agents[len(s.Agents)-1]
					}
					if childStatus != "" {
						model.SetAgentStatus(child, childStatus, stamp)
						if child.Status.Ended() && child.Ask != nil && !child.Ask.At.After(child.StatusAt) {
							child.Ask = nil
						}
					}
				}
			}
		}
	}
	stopReason := ""
	if msg != nil {
		stopReason = msg.StopReason
	}
	switch {
	case w.Type == "user":
		switch {
		case claudeInterruptWire(contentStr, blocks):
			f.interrupt(agent, w.UUID, w.ParentUUID, stamp)
		case started:
			f.clearAsk(agent, stamp)
			model.SetAgentStatus(agent, model.Active, stamp)
			f.replied = false
		}
	case w.IsAPIErrorMessage:
		f.clearAsk(agent, stamp)
		text := claudeContentTextBlocks(blocks)
		claudeFail(agent, stamp, classifyAPIError(errStr, text, stamp, true), text)
	case stopReason == "refusal":
		f.clearAsk(agent, stamp)
		claudeFail(agent, stamp, policyRefusal, firstNonEmpty(claudeContentTextBlocks(blocks), "模型拒绝了这次请求"))
	case claudeTurnEnd(stopReason):
		if !asked {
			f.clearAsk(agent, stamp)
		}
		model.SetAgentStatus(agent, model.Done, stamp)
	}
}

// applyWire applies a pre-decoded claudeWireRecord directly without re-boxing
// to map[string]any. It returns needFallback=true (before mutating non-idempotent
// state) for type mismatches, peer/queued prompts and historical replies.
func (f *claudeFile) applyWire(w *claudeWireRecord, agent *model.Agent, s *model.Snapshot, links map[string]string, after time.Time) (needFallback bool, err error) {
	if err := f.checkCutoff(when(w.Timestamp)); err != nil {
		return false, err
	}
	if f.jsonl.path != "" && agent.ParentID == "" && claudePlanOwnerWire(agent, w) {
		defer func() {
			if !needFallback && err == nil {
				f.finishRecord(agent, w.UUID, w.ParentUUID)
			}
		}()
		if f.earlierReply(agent, w.Type, w.Subtype, w.UUID, w.ParentUUID) != nil {
			// Keep history-only handling of late assistant blocks in applyRecord.
			return w.Type == "assistant", nil
		}
	}
	switch w.Type {
	case "custom-title", "ai-title", "summary":
		if !claudePlanOwnerWire(agent, w) {
			return false, nil
		}
		f.seenAny = true
		if w.Timestamp != "" {
			if first := when(w.Timestamp); !first.IsZero() && (after.IsZero() || !first.Before(after)) && (f.created.IsZero() || first.Before(f.created)) {
				f.created = first
			}
		}
		switch w.Type {
		case "custom-title":
			if w.CustomTitle != nil {
				f.customTitle = model.TitleLine(*w.CustomTitle)
			}
		case "ai-title":
			if title := model.TitleLine(w.AITitle); title != "" {
				f.aiTitle = title
			}
		case "summary":
			if title := model.TitleLine(w.Summary); title != "" {
				f.summaryTitle = title
			}
		}
		return false, nil
	case "queue-operation":
		if !claudePlanOwnerWire(agent, w) {
			return false, nil
		}
		f.seenAny = true
		stamp := when(w.Timestamp)
		if !stamp.IsZero() && (after.IsZero() || !stamp.Before(after)) && (f.created.IsZero() || stamp.Before(f.created)) {
			f.created = stamp
		}
		if w.Operation == "enqueue" && (after.IsZero() || (!stamp.IsZero() && !stamp.Before(after))) {
			var lc claudeLazyContent
			if len(w.Content) > 0 {
				lc = claudeLazyContent{raw: w.Content}
			}
			text := claudeToolResultText(&lc)
			if n, ok := parseClaudeNotification(text); ok {
				f.applyQueuedNotification(agent, s, n, stamp)
			}
		}
		return false, nil
	case "system":
		if !claudePlanOwnerWire(agent, w) {
			return false, nil
		}
		f.seenAny = true
		stamp := when(w.Timestamp)
		if !stamp.IsZero() && (after.IsZero() || !stamp.Before(after)) && (f.created.IsZero() || stamp.Before(f.created)) {
			f.created = stamp
		}
		if after.IsZero() || (!stamp.IsZero() && !stamp.Before(after)) {
			agent.Note(stamp)
			switch w.Subtype {
			case "turn_duration":
				f.clearAsk(agent, stamp)
				if agent.ParentID == "" && agent.Status == model.Active {
					model.SetAgentStatus(agent, model.Done, stamp)
				}
			case "compact_boundary":
				agent.Usage.Compactions++
				if cb := bytes.TrimSpace(w.CompactMetadata); len(cb) > 0 && cb[0] == '{' {
					var cm struct {
						Trigger string `json:"trigger"`
					}
					if json.Unmarshal(cb, &cm) == nil && cm.Trigger == "manual" && agent.Status == model.Active && !f.replied {
						model.SetAgentStatus(agent, model.Done, stamp)
					}
				}
			case "model_fallback":
				agent.Fallback = model.ModelFallback{From: w.OriginalModel, To: w.FallbackModel, Trigger: w.Trigger, At: stamp}
				if agent.Status != model.Active {
					model.SetAgentStatus(agent, model.Active, stamp)
				}
			case "scheduled_task_fire":
				agent.Wakeup = nil
				model.SetAgentStatus(agent, model.Active, stamp)
				f.replied = false
			case "local_command":
				if cb := bytes.TrimSpace(w.Content); len(cb) > 0 && cb[0] == '"' {
					var text string
					if json.Unmarshal(cb, &text) == nil {
						if effort := claudeEffortFromLocalCommand(text); effort != "" {
							agent.Effort = effort
						}
					}
				}
			case "api_error":
				if w.MaxRetries > 0 && w.RetryAttempt >= w.MaxRetries {
					var errMsg string
					if eb := bytes.TrimSpace(w.Error); len(eb) > 0 && eb[0] == '{' {
						var eo struct {
							Message string `json:"message"`
						}
						if json.Unmarshal(eb, &eo) == nil {
							errMsg = eo.Message
						}
					}
					text := firstNonEmpty(errMsg, "请求重试次数用尽")
					f.clearAsk(agent, stamp)
					claudeFail(agent, stamp, classifyAPIError("", text, stamp, true), text)
				}
			}
		}
		return false, nil
	case "attachment":
		var att claudeAttachmentWire
		if ab := bytes.TrimSpace(w.Attachment); len(ab) > 0 && ab[0] == '{' {
			if err := json.Unmarshal(ab, &att); err != nil {
				var typeErr *json.UnmarshalTypeError
				if errors.As(err, &typeErr) {
					return true, nil
				}
				return false, err
			}
		}
		stamp := when(w.Timestamp)
		if stamp.IsZero() {
			stamp = when(att.Timestamp)
		}
		if err := f.checkCutoff(stamp); err != nil {
			return false, err
		}
		if !claudePlanOwnerWire(agent, w) {
			return false, nil
		}
		if att.Type == "queued_command" {
			var originKind string
			if ob := bytes.TrimSpace(att.Origin); len(ob) > 0 && ob[0] == '{' {
				var orig struct {
					Kind string `json:"kind"`
				}
				if json.Unmarshal(ob, &orig) == nil {
					originKind = orig.Kind
				}
			}
			if att.CommandMode == "task-notification" && originKind == "task-notification" {
				f.seenAny = true
				if !stamp.IsZero() && (after.IsZero() || !stamp.Before(after)) && (f.created.IsZero() || stamp.Before(f.created)) {
					f.created = stamp
				}
				if after.IsZero() || (!stamp.IsZero() && !stamp.Before(after)) {
					var text string
					if pb := bytes.TrimSpace(att.Prompt); len(pb) > 0 && pb[0] == '"' {
						_ = json.Unmarshal(pb, &text)
					}
					if n, ok := parseClaudeNotification(text); ok {
						f.settleWorkflowNotification(n, stamp)
					}
					if s != nil {
						applyClaudeNotification(s, agent.ID, text, stamp)
					}
					f.endBackground(agent, text, stamp)
				}
				return false, nil
			}
			return true, nil
		}
		f.seenAny = true
		if !stamp.IsZero() && (after.IsZero() || !stamp.Before(after)) && (f.created.IsZero() || stamp.Before(f.created)) {
			f.created = stamp
		}
		topStamp := when(w.Timestamp)
		switch att.Type {
		case "instructions":
			if fb := bytes.TrimSpace(att.Files); len(fb) > 0 && fb[0] == '[' {
				var files []claudeRuleFileWire
				if json.Unmarshal(fb, &files) == nil {
					for _, rf := range files {
						f.noteRuleFields(rf.Path, rf.Type, len(rf.Content), topStamp)
					}
				} else {
					return true, nil
				}
			}
		case "nested_memory":
			if cb := bytes.TrimSpace(att.Content); len(cb) > 0 && cb[0] == '{' {
				var rf claudeRuleFileWire
				if json.Unmarshal(cb, &rf) == nil {
					f.noteRuleFields(rf.Path, rf.Type, len(rf.Content), topStamp)
				} else {
					return true, nil
				}
			}
		case "hook_non_blocking_error":
			f.hookFailedFields(att.Command, firstNonEmpty(att.HookEvent, att.HookName), att.Stderr, topStamp)
		}
		return false, nil
	case "user", "assistant":
		if !claudePlanOwnerWire(agent, w) {
			return false, nil
		}
		// Decode nested slices/objects BEFORE mutating non-idempotent state so
		// any *json.UnmarshalTypeError cleanly falls back to applyRecord.
		var origin claudeOriginWire
		if ob := bytes.TrimSpace(w.Origin); len(ob) > 0 && ob[0] == '{' {
			if err := json.Unmarshal(ob, &origin); err != nil {
				var typeErr *json.UnmarshalTypeError
				if errors.As(err, &typeErr) {
					return true, nil
				}
				return false, err
			}
			// Use the queued prompt reader for peer messages too. Its text
			// blocks distinguish an empty paragraph from a missing field.
			if w.Type == "user" && origin.Kind == "peer" {
				return true, nil
			}
		}
		var contentStr string
		var blocks []claudeContentBlockWire
		if w.Message != nil {
			if rawContent := bytes.TrimSpace(w.Message.Content); len(rawContent) > 0 && !bytes.Equal(rawContent, []byte("null")) {
				switch rawContent[0] {
				case '"':
					if err := json.Unmarshal(rawContent, &contentStr); err != nil {
						return true, nil
					}
				case '[':
					if err := json.Unmarshal(rawContent, &blocks); err != nil {
						var typeErr *json.UnmarshalTypeError
						if errors.As(err, &typeErr) {
							return true, nil
						}
						return false, err
					}
				}
			}
		}
		var tur claudeToolUseResultWire
		hasTUR := false
		if tb := bytes.TrimSpace(w.ToolUseResult); len(tb) > 0 && tb[0] == '{' {
			if err := json.Unmarshal(tb, &tur); err != nil {
				var typeErr *json.UnmarshalTypeError
				if errors.As(err, &typeErr) {
					return true, nil
				}
				return false, err
			}
			hasTUR = true
		}
		var errStr string
		if eb := bytes.TrimSpace(w.Error); len(eb) > 0 && eb[0] == '"' {
			_ = json.Unmarshal(eb, &errStr)
		}
		f.seenAny = true
		f.applyUserOrAssistantWire(w, contentStr, blocks, origin, &tur, hasTUR, errStr, agent, s, links, after)
		return false, nil
	default:
		if !claudePlanOwnerWire(agent, w) {
			return false, nil
		}
		f.seenAny = true
		if w.Timestamp != "" {
			if first := when(w.Timestamp); !first.IsZero() && (after.IsZero() || !first.Before(after)) && (f.created.IsZero() || first.Before(f.created)) {
				f.created = first
			}
		}
		return false, nil
	}
}

func (f *claudeFile) checkCutoff(ts time.Time) error {
	if !ts.IsZero() {
		if !f.before.IsZero() && ts.After(f.before) {
			f.pastCutoff = true
			return errStopScan
		}
		if ts.After(f.maxTime) {
			f.maxTime = ts
		}
	}
	return nil
}

// parse applies records appended since the last call. s receives delegations
// and task updates of a main transcript; it is nil for subagent transcripts.
func (f *claudeFile) parse(agent *model.Agent, s *model.Snapshot, links map[string]string, after time.Time) error {
	if f.pastCutoff {
		return f.jsonl.err()
	}
	return f.jsonl.readRecords(f.keepRecord, func(line []byte) error {
		if int64(len(line)) > maxRecord && f.jsonl.acceptLarge != nil {
			trimmed := bytes.TrimSpace(line)
			if !json.Valid(trimmed) || (len(trimmed) > 0 && trimmed[0] != '{' && !bytes.Equal(trimmed, []byte("null"))) {
				return errors.New("invalid json")
			}
			if !bytes.Contains(trimmed, claudeImageNeedle) {
				f.jsonl.oversized++
				return nil
			}
			var record object
			if err := json.Unmarshal(trimmed, &record); err != nil {
				return err
			}
			if !f.jsonl.acceptLarge(record) {
				f.jsonl.oversized++
				return nil
			}
			if err := f.checkCutoff(claudeRecordTime(record)); err != nil {
				return err
			}
			f.seenAny = true
			f.applyRecord(record, agent, s, links, after)
			return nil
		}

		fallback := func() error {
			var record object
			if err := json.Unmarshal(line, &record); err != nil {
				return err
			}
			if err := f.checkCutoff(claudeRecordTime(record)); err != nil {
				return err
			}
			f.seenAny = true
			f.applyRecord(record, agent, s, links, after)
			return nil
		}

		var w claudeWireRecord
		if err := json.Unmarshal(line, &w); err != nil {
			var typeErr *json.UnmarshalTypeError
			if errors.As(err, &typeErr) {
				return fallback()
			}
			return err
		}
		needFallback, err := f.applyWire(&w, agent, s, links, after)
		if err != nil {
			return err
		}
		if needFallback {
			return fallback()
		}
		return nil
	})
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
	switch str(o["type"]) {
	case "custom-title":
		if raw, ok := o["customTitle"].(string); ok {
			t.customTitle = model.TitleLine(raw)
		}
		return true
	case "ai-title":
		if title := model.TitleLine(str(o["aiTitle"])); title != "" {
			t.aiTitle = title
		}
		return true
	case "summary":
		if title := model.TitleLine(str(o["summary"])); title != "" {
			t.summaryTitle = title
		}
		return true
	default:
		return false
	}
}

func (t *claudeTitles) title() string {
	return firstNonEmpty(t.customTitle, t.aiTitle, t.summaryTitle)
}

// noteRule keeps where, which kind and when of one instruction file; the
// text itself is not kept.
func (f *claudeFile) noteRule(file object, at time.Time) {
	f.noteRuleFields(str(file["path"]), str(file["type"]), len(str(file["content"])), at)
}

func (f *claudeFile) noteRuleFields(path, kind string, bytesLen int, at time.Time) {
	if path == "" {
		return
	}
	r := model.RuleFile{Path: path, Kind: kind, Bytes: bytesLen, Read: at}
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
		f.rules[i].Read, f.rules[i].Bytes = at, len(claudeLazyStr(file["content"]))
	}
}

func (f *claudeFile) clearAsk(agent *model.Agent, stamp time.Time) {
	if agent != nil && agent.Ask != nil && agent.Ask.At.After(stamp) {
		return
	}
	if agent != nil {
		agent.Ask = nil
	}
	if len(f.asks) > 0 {
		f.asks = map[string]bool{}
	}
}

func claudeSubagentResultStatus(status string, failed bool) model.Status {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "killed", "stopped", "aborted", "cancelled", "canceled":
		return model.Stopped
	case "failed", "error":
		return model.Failed
	case "completed":
		if !failed {
			return model.Complete
		}
		return model.Failed
	case "async_launched":
		if !failed {
			return model.Active
		}
		return model.Failed
	}
	if failed {
		return model.Failed
	}
	return ""
}

// applyRecord is shared by native history and the exact per-execution stream.
func (f *claudeFile) applyRecord(o object, agent *model.Agent, s *model.Snapshot, links map[string]string, after time.Time) {
	if !claudePlanOwner(agent, o) {
		return
	}
	var prior *model.PromptRef
	if f.jsonl.path != "" && agent.ParentID == "" {
		uuid, parent := str(o["uuid"]), str(o["parentUuid"])
		defer f.finishRecord(agent, uuid, parent)
		prior = f.earlierReply(agent, str(o["type"]), str(o["subtype"]), uuid, parent)
		if prior != nil && o["type"] == "system" {
			return
		}
	}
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
			keys := claudeCommandKeys(o)
			if p.persona && claudeTranscriptOnly(o) || !f.newCommand(agent, keys) {
				return
			}
			if p.persona && p.stop && stamp.Before(agent.StatusAt) {
				f.linkCommand(keys, &model.PromptRef{Detached: true})
				return
			}
			agent.Note(stamp)
			nativeID := claudePromptID(o)
			if p.persona {
				f.personaPrompt(agent, s, nativeID, p.text, stamp, p.stop)
			} else {
				addClaudeImages(agent, att["prompt"], model.Entry{Time: stamp, Role: "user", NativeID: nativeID})
				addUserTurn(agent, nativeID, p.text, stamp, p.images)
				f.prompt(agent, model.Entry{Time: stamp, Role: "user", NativeID: nativeID, Text: p.text})
				if agent.AutoContinueHeld && claudeHumanRecord(o) {
					imageOnly := len(p.images) > 0 && claudeLeadingPromptText(att["prompt"]) == ""
					f.resumeOnPrompt(agent, nativeID, p.text, imageOnly, stamp)
				}
				agent.Wakeup = nil
				if s != nil && agent.Task == "" && p.text != "" {
					agent.Task = promptTitle(p.text)
				}
				if text := str(att["prompt"]); text != "" && !isHarnessInjectedUserText(text) {
					if unwrapped := UnwrapPastedContent(text); unwrapped != "" {
						agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: "user", Text: unwrapped, NativeID: nativeID})
					}
				}
				for _, chunk := range arr(att["prompt"]) {
					c := obj(chunk)
					if str(c["type"]) == "text" {
						t := str(c["text"])
						if !isHarnessInjectedUserText(t) {
							if unwrapped := UnwrapPastedContent(t); unwrapped != "" {
								agent.Entries = model.AddEntry(agent.Entries, model.Entry{Time: stamp, Role: "user", Text: unwrapped, NativeID: nativeID})
							}
						}
					}
				}
				model.SetAgentStatus(agent, model.Active, stamp)
				f.replied = false
			}
			f.linkCommand(keys, f.owners.current)
		} else if !claudeTranscriptOnly(o) && claudePersonaDelivery(o).relay {
			f.relay(o)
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
	message := obj(o["message"])
	nativeID := str(o["uuid"])
	if usage := obj(message["usage"]); role == "assistant" && usage != nil {
		if total := claudeContextTokens(usage); total > 0 {
			agent.Usage.Context = total
			agent.Usage.At = stamp
		}
		if name := claudeModel(message); name != "" {
			agent.Usage.Model = name
		}
	}
	if prior != nil {
		// Keep old answers searchable and link their tools without changing
		// the active question, its status or its pending dialog.
		if o["isApiErrorMessage"] == true {
			return
		}
		content := message["content"]
		if !prior.Detached {
			addClaudeImages(agent, content, model.Entry{Time: stamp, Role: role})
			if text := str(content); text != "" {
				addClaudeMessage(agent, role, text, nativeID, stamp)
			}
		}
		for _, block := range arr(content) {
			b := obj(block)
			switch str(b["type"]) {
			case "tool_use":
				if id := str(b["id"]); id != "" {
					f.calls[id] = claudeToolCall{owner: prior}
				}
			case "text":
				if !prior.Detached {
					addClaudeMessage(agent, role, str(b["text"]), nativeID, stamp)
				}
			}
		}
		return
	}
	agent.Note(stamp)
	if role == "assistant" {
		f.replied = true
		if effort := model.Clip(model.OneLine(str(o["effort"])), 40); effort != "" {
			agent.Effort = effort
		}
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
			f.clearAsk(agent, stamp)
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
			if agent.Status != model.Active {
				model.SetAgentStatus(agent, model.Active, stamp)
			}
		case "scheduled_task_fire":
			agent.Wakeup = nil
			model.SetAgentStatus(agent, model.Active, stamp)
			f.replied = false
		case "local_command":
			if effort := claudeEffortFromLocalCommand(str(o["content"])); effort != "" {
				agent.Effort = effort
			}
		case "api_error":
			// Claude Code writes one of these per retry of a failed request;
			// the last retry is the turn's failure. Earlier ones keep working.
			attempt, _ := o["retryAttempt"].(float64)
			limit, _ := o["maxRetries"].(float64)
			if limit > 0 && attempt >= limit {
				text := firstNonEmpty(str(nested(o["error"], "message")), "请求重试次数用尽")
				f.clearAsk(agent, stamp)
				claudeFail(agent, stamp, classifyAPIError("", text, stamp, true), text)
			}
		}
		return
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
		if claudeTranscriptOnly(o) {
			return
		}
		delivery := claudePersonaDelivery(o)
		if delivery.relay {
			f.relay(o)
			return
		}
		text, stop, ok := delivery.owner()
		keys := claudeCommandKeys(o)
		if !ok || !f.newCommand(agent, keys) {
			return
		}
		if stop && stamp.Before(agent.StatusAt) {
			f.linkCommand(keys, &model.PromptRef{Detached: true})
			return
		}
		f.personaPrompt(agent, s, nativeID, text, stamp, stop)
		f.linkCommand(keys, f.owners.current)
		return
	}
	meta, _ := o["isMeta"].(bool)
	summary, _ := o["isCompactSummary"].(bool)
	entryImages := collectClaudeImages(content, true)
	var prompted bool
	if role == "user" && !meta && !summary {
		uText, uImages := claudeUserPromptText(content), entryImages.direct
		if uText != "" || len(uImages) > 0 {
			if !f.noteCommand(o) {
				return
			}
			addUserTurn(agent, nativeID, uText, stamp, uImages)
			f.prompt(agent, model.Entry{Time: stamp, Role: "user", NativeID: nativeID, Text: uText})
			if agent.AutoContinueHeld && claudeHumanRecord(o) {
				imageOnly := len(uImages) > 0 && claudeLeadingPromptText(content) == ""
				f.resumeOnPrompt(agent, nativeID, uText, imageOnly, stamp)
			}
			prompted = true
		}
	}
	titled := role == "user" && s != nil && agent.Task == "" && !meta && !summary
	started := prompted || (role == "user" && claudeHarnessTurn(o, content))
	if started {
		agent.Wakeup = nil // a new turn: the agreed wakeup is over (FT99-02)
	}
	if text := str(content); text != "" {
		addClaudeMessage(agent, role, text, nativeID, stamp)
		if titled {
			agent.Task = promptTitle(text)
		}
	}
	asked := false
	imageCursor := 0
	for i, chunk := range arr(content) {
		c := obj(chunk)
		firstImage := imageCursor
		for imageCursor < len(entryImages.topBlocks) && entryImages.topBlocks[imageCursor] == i {
			imageCursor++
		}
		if firstImage < imageCursor {
			addClaudeImagesList(agent, entryImages.images[firstImage:imageCursor], model.Entry{Time: stamp, Role: role})
		}
		switch str(c["type"]) {
		case "text":
			addClaudeMessage(agent, role, str(c["text"]), nativeID, stamp)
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
			f.calls[callID] = claudeToolCall{activity, f.recordOwner(agent, nativeID, str(o["parentUuid"]))}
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
					asked = true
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
			commandReturned(agent, callID, func() (bool, string) { return failed, claudeContentResultText(c["content"]) })
			if cmd := claudeBashResult(agent.Commands, c, stamp); cmd != nil {
				noteCheck(agent, *cmd)
			}
			if w := agent.Wakeup; w != nil && w.CallID == callID {
				agent.Wakeup = wakeupResult(w, claudeContentResultText(c["content"]), failed, stamp)
			}
			if activity, ok := f.finishCall(callID, nativeID, str(o["parentUuid"])); ok {
				r := model.ToolResult{Text: activity, At: stamp, Failed: failed, Wait: waitActivity(activity), Dispatch: f.dispatchCalls[callID] && !failed}
				if failed {
					r.Error = failureLine(claudeContentResultText(c["content"]))
				}
				if call, ok := f.shellCalls[callID]; ok {
					var code *int
					var silent bool
					if failed {
						code, silent = claudeExit(claudeContentResultText(c["content"]))
					}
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
				task.Output = claudeTaskOutput(f.jsonl.path, claudeContentResultText(c["content"]), id)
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
				if agent.Ask != nil && agent.Ask.ID == callID {
					agent.Ask = nil
				}
			}
			delete(f.dispatchCalls, callID)
			delete(f.shellCalls, callID)
			f.workflowStarted(callID, failed, result, c["content"], stamp)
			if cli := f.launchCalls[callID]; cli != "" {
				delete(f.launchCalls, callID)
				output := claudeJoinNonEmpty("\n", claudeToolResultText(c["content"]), claudeLazyStr(result["stdout"]))
				f.launches = append(f.launches, externalLaunches(output, cli, agent.ID, stamp)...)
			}
			if call, ok := f.ephemeralCalls[callID]; ok {
				delete(f.ephemeralCalls, callID)
				noteEphemeralEnv(agent, call, claudeJoinNonEmpty("\n", claudeToolResultText(c["content"]), claudeLazyStr(result["stdout"])), failed, stamp)
			}
			tuID := str(c["tool_use_id"])
			if in, hasUpdate := taskUpdates[tuID]; hasUpdate {
				delete(taskUpdates, tuID)
				bad, _ := c["is_error"].(bool)
				success, _ := result["success"].(bool)
				if s != nil && in != nil && !bad && success {
					applyClaudeTaskTool(s, "TaskUpdate", in, stamp)
				}
			}
			childID := str(result["agentId"])
			if childID == "" {
				childID = str(result["agent_id"])
			}
			childStatus := claudeSubagentResultStatus(str(result["status"]), failed)
			if s != nil {
				for i := range s.Tasks {
					t := &s.Tasks[i]
					if len(t.Entries) == 0 || t.Entries[0].Text != callID {
						continue
					}
					if childID != "" {
						t.Owner = childID
					}
					if childStatus.Ended() {
						model.SetTaskStatus(t, childStatus, stamp)
					}
				}
			}
			if childID != "" {
				title := toolTitles[callID]
				if links != nil {
					links[childID] = title
				}
				if childStatus == model.Active {
					if f.asyncAgents == nil {
						f.asyncAgents = map[string]bool{}
					}
					f.asyncAgents[childID] = true
				}
				if s != nil && childID != agent.ID {
					child := agentByID(s, childID)
					if child == nil {
						s.Agents = append(s.Agents, model.Agent{ID: childID, ParentID: agent.ID, Name: title, Kind: "subagent", Status: model.Unknown, Task: title})
						child = &s.Agents[len(s.Agents)-1]
					}
					if childStatus != "" {
						model.SetAgentStatus(child, childStatus, stamp)
						if child.Status.Ended() && child.Ask != nil && !child.Ask.At.After(child.StatusAt) {
							child.Ask = nil
						}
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
			f.interrupt(agent, nativeID, str(o["parentUuid"]), stamp)
		case started:
			// A text prompt, one with images (an array content), or a
			// harness-triggered turn (scheduled wakeup, peer, teammate/agent).
			f.clearAsk(agent, stamp)
			model.SetAgentStatus(agent, model.Active, stamp)
			f.replied = false
		}
	case o["isApiErrorMessage"] == true:
		// Claude Code records a failed model call (429/503, a cut-off
		// stream) as a synthetic assistant message and ends the turn.
		// The record's "error" is the kind StopFailure reports too.
		f.clearAsk(agent, stamp)
		text := contentText(content)
		claudeFail(agent, stamp, classifyAPIError(str(o["error"]), text, stamp, true), text)
	case str(message["stop_reason"]) == "refusal":
		f.clearAsk(agent, stamp)
		claudeFail(agent, stamp, policyRefusal, firstNonEmpty(contentText(content), "模型拒绝了这次请求"))
	case claudeTurnEnd(str(message["stop_reason"])):
		// An assistant turn ended; a subagent can receive another prompt, so
		// only a parent's completion result or native Stop hook completes it.
		if !asked {
			f.clearAsk(agent, stamp)
		}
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
	f.hookFailedFields(str(att["command"]), firstNonEmpty(str(att["hookEvent"]), str(att["hookName"])), str(att["stderr"]), at)
}

func (f *claudeFile) hookFailedFields(command, event, stderr string, at time.Time) {
	if at.IsZero() || at.Before(f.hookSince) {
		return
	}
	if f.hookFailures == nil {
		f.hookFailures = map[string]*claudeHookFailures{}
	}
	h := f.hookFailures[command]
	if h == nil {
		h = &claudeHookFailures{}
		f.hookFailures[command] = h
	}
	h.count++
	if !at.Before(h.last.At) {
		h.last = model.HookFailure{Event: event, At: at, Stderr: model.Clip(strings.TrimSpace(model.Clean(stderr)), 200)}
	}
}

// hookFailures splits the session's failed hook runs into this run's own
// Argo hook — its latest failure, unless a hook event arrived after it, which
// proves the hook works again — and a count of the user's own hooks.
func (c *claudeSession) hookFailures(m model.Manifest, events []HookEvent) (*model.HookFailure, int) {
	var latestNonLoom time.Time
	for i := len(events) - 1; i >= 0; i-- {
		if strings.HasPrefix(events[i].Event, "loom:") {
			continue // written by loomd itself, not by the hook
		}
		latestNonLoom = events[i].Received
		break
	}
	return c.hookFailuresAt(m, latestNonLoom)
}

func (c *claudeSession) hookFailuresAt(m model.Manifest, latestNonLoom time.Time) (*model.HookFailure, int) {
	hasAny := len(c.main.hookFailures) > 0
	if !hasAny {
		for _, sub := range c.subs {
			if len(sub.file.hookFailures) > 0 {
				hasAny = true
				break
			}
		}
	}
	if !hasAny {
		return nil, 0
	}
	if c.argoHooks == nil {
		c.argoHooks = registeredHooks(m)
	}
	var last *model.HookFailure
	user := 0
	scanFile := func(f *claudeFile) {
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
	scanFile(c.main)
	for _, sub := range c.subs {
		scanFile(sub.file)
	}
	if last == nil {
		return nil, user
	}
	if !latestNonLoom.IsZero() && latestNonLoom.After(last.At) {
		return nil, user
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
	f.reconcileBackgroundWithStop(a, latest)
}

func (f *claudeFile) reconcileBackgroundWithStop(a *model.Agent, latest *HookEvent) {
	if latest == nil || latest.Background == nil {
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

type claudeTaskEntry struct {
	name     string
	fullPath string
	info     os.FileInfo
	infoErr  error
	cached   cachedClaudeTask
	hit      bool
}

type claudeTaskCacheWrite struct {
	path  string
	entry cachedClaudeTask
}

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
	items := make([]claudeTaskEntry, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, infoErr := e.Info()
		items = append(items, claudeTaskEntry{
			name:     e.Name(),
			fullPath: filepath.Join(dir, e.Name()),
			info:     info,
			infoErr:  infoErr,
		})
	}
	if len(items) > 0 {
		claudeTasksCache.Lock()
		for i := range items {
			if items[i].infoErr != nil {
				continue
			}
			size, mod := items[i].info.Size(), items[i].info.ModTime().UnixNano()
			if cached, ok := claudeTasksCache.byPath[items[i].fullPath]; ok && cached.size == size && cached.modTime == mod {
				items[i].cached = cached
				items[i].hit = true
			}
		}
		claudeTasksCache.Unlock()
	}
	taskIdx := make(map[string]int, len(s.Tasks))
	for i := range s.Tasks {
		if _, exists := taskIdx[s.Tasks[i].ID]; !exists {
			taskIdx[s.Tasks[i].ID] = i
		}
	}
	upsertTask := func(t model.Task) {
		if i, ok := taskIdx[t.ID]; ok {
			s.Tasks[i] = t
		} else {
			taskIdx[t.ID] = len(s.Tasks)
			s.Tasks = append(s.Tasks, t)
		}
	}
	var writes []claudeTaskCacheWrite
	for i := range items {
		it := &items[i]
		if it.hit {
			if it.cached.warning != "" {
				s.Warnings = append(s.Warnings, it.cached.warning)
				continue
			}
			if !it.cached.hasTask {
				continue
			}
			t := it.cached.task
			if len(t.BlockedBy) > 0 {
				t.BlockedBy = append([]string(nil), t.BlockedBy...)
			}
			upsertTask(t)
			continue
		}
		b, err := os.ReadFile(it.fullPath)
		if err != nil {
			s.Warnings = append(s.Warnings, "任务文件："+err.Error())
			continue
		}
		var raw claudeTaskFile
		if err := json.Unmarshal(b, &raw); err != nil {
			warn := fmt.Sprintf("任务 %s 正在写入或格式无效", model.OneLine(it.name))
			s.Warnings = append(s.Warnings, warn)
			if it.infoErr == nil {
				writes = append(writes, claudeTaskCacheWrite{
					path:  it.fullPath,
					entry: cachedClaudeTask{size: it.info.Size(), modTime: it.info.ModTime().UnixNano(), warning: warn},
				})
			}
			continue
		}
		if raw.ID == "" {
			if it.infoErr == nil {
				writes = append(writes, claudeTaskCacheWrite{
					path:  it.fullPath,
					entry: cachedClaudeTask{size: it.info.Size(), modTime: it.info.ModTime().UnixNano()},
				})
			}
			continue
		}
		t := model.Task{ID: raw.ID, Title: raw.Subject, Description: raw.Description, Owner: raw.Owner, Status: claudeTaskStatus(raw.Status)}
		if it.infoErr == nil {
			t.StatusAt = it.info.ModTime()
		}
		for _, id := range raw.BlockedBy {
			if id != "" {
				t.BlockedBy = append(t.BlockedBy, id)
			}
		}
		if it.infoErr == nil {
			stored := t
			if len(stored.BlockedBy) > 0 {
				stored.BlockedBy = append([]string(nil), stored.BlockedBy...)
			}
			writes = append(writes, claudeTaskCacheWrite{
				path:  it.fullPath,
				entry: cachedClaudeTask{size: it.info.Size(), modTime: it.info.ModTime().UnixNano(), task: stored, hasTask: true},
			})
		}
		upsertTask(t)
	}
	if len(writes) > 0 {
		claudeTasksCache.Lock()
		for _, w := range writes {
			if len(claudeTasksCache.byPath) >= 512 {
				clear(claudeTasksCache.byPath)
			}
			claudeTasksCache.byPath[w.path] = w.entry
		}
		claudeTasksCache.Unlock()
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
	plain := []any{}
	for _, block := range arr(content) {
		c := obj(block)
		switch str(c["type"]) {
		case "tool_result", "text":
			continue
		default:
			plain = append(plain, block)
		}
	}
	return claudeUserPromptText(content), claudeImages(plain)
}

func claudeUserPromptText(content any) string {
	if text := str(content); text != "" {
		if isHarnessInjectedUserText(text) {
			return ""
		}
		return text
	}
	parts := []string{}
	for _, block := range arr(content) {
		c := obj(block)
		if str(c["type"]) != "text" {
			continue
		}
		text := str(c["text"])
		if strings.TrimSpace(text) == "" || isHarnessInjectedUserText(text) {
			continue
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n")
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
