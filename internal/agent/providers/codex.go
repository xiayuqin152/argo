package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/usage"
)

type codexCall struct {
	Name       string
	Input      object
	TaskID     string
	Time       time.Time
	Parent     string
	ParentTurn string
	// Activity is what the call is shown as, and Dispatch whether it hands
	// out work: the result they end up in when its output arrives.
	Activity string
	Dispatch bool
}
type codexTurn struct {
	ID, Parent string
	At         time.Time
}
type codexAssignment struct {
	Name, ParentTurn, Child, Turn string
	Created                       time.Time
}
type codexCompletion struct {
	Child, Turn string
	At          time.Time
}
type codexCollector struct {
	readContext context.Context
	readSource  func(context.Context, *os.File) io.Reader
	mark        func() // LoadTurns' hook on the root thread's file
	agents      map[string]*model.Agent
	order       []string
	tasks       map[string]*model.Task
	taskOrder   []string
	calls       map[string]codexCall
	aliases     map[string]string
	assignments map[string][]string
	rootID      string
	turns       map[string][]codexTurn
	links       map[string]*codexAssignment
	completions []codexCompletion
	rootAfter   time.Time
	files       map[string]*codexFile
	// answered marks agents whose pending question the user answered by
	// writing back instead of replying to it; it clears when that turn ends.
	answered map[string]bool
	// launchCalls are commands starting an external task, by call id, waiting
	// for the output that names it.
	launchCalls map[string]taskCall
	// ephemeralCalls are ephemeral-env CLI commands waiting for output.
	ephemeralCalls map[string]ephemeralCall
	launches []externalLaunch
	// FT94-02: code-mode scripts still running when their exec call
	// returned ("Script running with cell ID N"), so `wait {cell_id}` can say
	// which command it waits for. execActs keeps the latest exec calls'
	// activity by call id, cells the running cells' activity by cell id.
	execActs     *recentMap
	cells        *recentMap
	rootDir      string
	rootDirMod   time.Time
	rootDirFiles []string
	missing      map[string]time.Time
}

const codexMissingScanTTL = 5 * time.Second

// recentMap is a map keeping only its newest recentKeep keys.
type recentMap struct {
	m     map[string]string
	order []string
}

const recentKeep = 256

func newRecentMap() *recentMap { return &recentMap{m: map[string]string{}} }

func (r *recentMap) put(k, v string) {
	if _, ok := r.m[k]; !ok {
		r.order = append(r.order, k)
		if len(r.order) > recentKeep {
			delete(r.m, r.order[0])
			r.order = r.order[1:]
		}
	}
	r.m[k] = v
}

func (r *recentMap) get(k string) (string, bool) { v, ok := r.m[k]; return v, ok }

func (r *recentMap) clone() *recentMap {
	n := &recentMap{m: make(map[string]string, len(r.m)), order: slices.Clone(r.order)}
	for k, v := range r.m {
		n.m[k] = v
	}
	return n
}

// scriptRunning starts the output of an exec call whose script outlived the
// call (Codex 0.163 code mode); the model then polls it with `wait`.
var (
	scriptRunning   = []byte("Script running with cell ID ")
	scriptRunningID = regexp.MustCompile(`Script running with cell ID (\S+)`)
)

// cellWait is the activity of `wait {cell_id}`: the command the cell runs.
func (c *codexCollector) cellWait(cell string) string {
	if act, ok := c.cells.get(cell); ok && act != "" {
		return "等命令：" + act
	}
	return "等命令输出"
}

// codexFile is one thread transcript's read position and parse state, so a
// later poll continues after the records already applied.
type codexFile struct {
	jsonl        jsonlFile
	seen         map[string]bool
	startOrdinal float64
	metadataSeen bool
	turn         string
	// turnEvents is set once the thread wrote task_started: from then on
	// only task_complete/turn_aborted end a turn. A final_answer message
	// also closes an auto-compaction summary or an async question mid-turn.
	turnEvents bool
	// created is the earliest root-thread record instant seen.
	created time.Time
	// rules is the thread's latest AGENTS.md block (FT77-01).
	rules *model.CodexRules
	// spend accumulates the thread's token_count accounting.
	spend codexSpend
	// script is the latest code-mode call still waiting for its output.
	script codexScriptCall
}

// codexScriptCall is a code-mode `exec` call whose output has not come yet.
// The commands a script runs end as CommandExecution items, one result each;
// a script that ran none (an apply_patch, a view_image) ends only in its own
// output, whose status line is then its result.
type codexScriptCall struct {
	ID, Activity string
	Commands     int // CommandExecution items since the call
}

// silent reports a pending script that has run no command: the next output
// is its only result, so it is the one custom tool output worth decoding.
func (s codexScriptCall) silent() bool { return s.ID != "" && s.Commands == 0 }

// codexScriptStatus reads the status line code mode puts first in an exec
// call's output ("Script completed", "Script failed", "Script running with
// cell ID N"). known is false for a script still running or an output that
// does not start with one: those say nothing about how the call ended.
func codexScriptStatus(output string) (failed, known bool) {
	switch {
	case strings.HasPrefix(output, "Script failed"):
		return true, true
	case strings.HasPrefix(output, "Script completed"):
		return false, true
	}
	return false, false
}

// codexRunsCommands names the function calls whose commands end as
// CommandExecution items, which carry the exit code: their own output adds no
// result.
func codexRunsCommands(name string) bool {
	return name == "exec_command" || name == "shell" || name == "write_stdin"
}

// codexTokens is one token_count usage object. Codex counts cached and
// cache-write tokens inside input_tokens; Cached is false when the record
// has no cached_input_tokens, so a hit ratio is never made up from a zero.
type codexTokens struct {
	Input, Read, Write, Output int64
	Cached                     bool
}

func codexTokensOf(v any) (codexTokens, bool) {
	u := obj(v)
	input, ok := u["input_tokens"].(float64)
	if !ok {
		return codexTokens{}, false
	}
	read, cached := u["cached_input_tokens"].(float64)
	write, _ := u["cache_write_input_tokens"].(float64)
	output, _ := u["output_tokens"].(float64)
	return codexTokens{Input: int64(input), Read: int64(read), Write: int64(write), Output: int64(output), Cached: cached}, true
}

// telemetry is a total_token_usage in the OTel accounting's shape, whose
// input excludes cache reads and writes. requests is -1 when unknown.
func (t codexTokens) telemetry(requests int64) *model.TelemetryUsage {
	u := &model.TelemetryUsage{Requests: requests, InputTokens: max(0, t.Input-t.Read-t.Write), OutputTokens: t.Output, CacheReadTokens: t.Read, CacheCreationTokens: t.Write}
	if t.Input > 0 {
		u.CacheHitRate = float64(t.Read) / float64(t.Input)
	}
	return u
}

// cache is the prompt-cache health of a session total. Codex reports no
// cache expiry, so Warm and ExpiresAt stay empty; requests and misses are -1
// when unknown.
func (t codexTokens) cache(requests, misses int) *model.PromptCache {
	if !t.Cached {
		return nil
	}
	c := &model.PromptCache{Observed: true, HitRatio: -1, Requests: requests, Misses: misses}
	if t.Input > 0 {
		c.HitRatio = float64(t.Read) / float64(t.Input)
	}
	return c
}

// miss is one call that read under half its input from the cache, counted
// only for prompts large enough that rereading them costs (over 20k).
func (t codexTokens) miss() bool {
	return t.Cached && t.Input > 20_000 && t.Read*2 < t.Input
}

// codexSpend is a thread's token_count accounting. Codex repeats a
// token_count for the same call (about 1 in 10 in real rollouts), so a
// record whose cumulative total did not change is not another request.
type codexSpend struct {
	total    codexTokens
	requests int64
	misses   int
}

// settle ends an agent's turn, completed or aborted: a question the user
// answered by writing back during it no longer waits.
func (c *codexCollector) settle(id string, a *model.Agent) {
	if c.answered[id] {
		a.Ask = nil
		delete(c.answered, id)
	}
}

func newCodexCollector(root model.Agent) *codexCollector {
	return &codexCollector{agents: map[string]*model.Agent{root.ID: &root}, order: []string{root.ID}, tasks: map[string]*model.Task{}, calls: map[string]codexCall{}, aliases: map[string]string{}, assignments: map[string][]string{}, turns: map[string][]codexTurn{}, links: map[string]*codexAssignment{}, rootID: root.ID, files: map[string]*codexFile{}, answered: map[string]bool{}, launchCalls: map[string]taskCall{}, ephemeralCalls: map[string]ephemeralCall{}, execActs: newRecentMap(), cells: newRecentMap()}
}

// taskCall is a command that starts an external task, waiting for its
// output: the agent that ran it and the runner's CLI.
type taskCall struct{ parent, cli string }

// codexRecord reports from a record's leading fields whether it can change the
// collector; tool output, reasoning and most command items are skipped undecoded.
func codexRecord(prefix []byte) bool {
	t := append(leadingTypes(prefix, codexDescend), "", "")
	switch t[0] {
	case "", "session_meta", "turn_context":
		return true
	case "response_item":
		switch t[1] {
		case "", "function_call", "function_call_output", "message", "agent_message", "custom_tool_call":
			return true
		}
	case "event_msg":
		switch t[1] {
		case "", "task_started", "task_complete", "turn_aborted", "token_count", "thread_settings_applied":
			return true
		case "item_completed":
			switch t[2] {
			case "", "SubAgentActivity", "CollabAgentToolCall", "AgentMessage", "FileChange", "ContextCompaction":
				return true
			case "CommandExecution":
				// FT48-02: every command; its output is cut before decoding.
				return true
			}
		}
	}
	return false
}

// codexCurrentModel reads the CLI's structured model metadata. A turn_context
// names the model at the start of a turn; thread_settings_applied reports a
// picker change immediately, before another turn_context or token_count exists.
func codexCurrentModel(o object) string {
	p := obj(o["payload"])
	var name string
	switch str(o["type"]) {
	case "turn_context":
		name = str(p["model"])
	case "event_msg":
		if str(p["type"]) == "thread_settings_applied" {
			name = str(obj(p["thread_settings"])["model"])
		}
	}
	return model.Clip(model.OneLine(name), 120)
}

// trimCodexCommand cuts a CommandExecution record's output before decoding,
// except an ephemeral-env CLI command whose output names environments.
func trimCodexCommand(line []byte) []byte {
	if isCommandRecord(line) && !ephemeralOutputCandidate(line) {
		return dropCommandOutput(line)
	}
	return line
}

func codexDescend(types []string) string {
	switch {
	case len(types) == 1 && (types[0] == "response_item" || types[0] == "event_msg"):
		return "payload"
	case len(types) == 2 && types[1] == "item_completed":
		return "item"
	}
	return ""
}

func codexHome(m model.Manifest) string {
	if m.NativeHome != "" {
		return m.NativeHome
	}
	if h := os.Getenv("CODEX_HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".codex")
}

// codexThreadTitle reads the CLI's own session index for a native thread
// name. The file is small and changes rarely, so its parsed titles are kept
// until its size or mtime changes.
// codexTitleCache caches parsed session_index.jsonl tables per home path so
// multiple Codex profiles never thrash a single cache slot, and reads/parses
// outside the global lock.
type codexTitleEntry struct {
	size  int64
	mod   time.Time
	names map[string]string
}

var codexTitleCache = struct {
	sync.Mutex
	byPath map[string]codexTitleEntry
}{byPath: map[string]codexTitleEntry{}}

func codexThreadTitle(home, id string) string {
	if id == "" {
		return ""
	}
	path := filepath.Join(home, "session_index.jsonl")
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	codexTitleCache.Lock()
	if ent, ok := codexTitleCache.byPath[path]; ok && ent.size == info.Size() && ent.mod.Equal(info.ModTime()) {
		title := ent.names[id]
		codexTitleCache.Unlock()
		return title
	}
	codexTitleCache.Unlock()

	names := map[string]string{}
	if b, err := os.ReadFile(path); err == nil {
		var row struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
		}
		for len(b) > 0 {
			line := b
			if i := bytes.IndexByte(b, '\n'); i >= 0 {
				line, b = b[:i], b[i+1:]
			} else {
				b = nil
			}
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			row.ID, row.ThreadName = "", ""
			if json.Unmarshal(line, &row) == nil && row.ID != "" {
				names[row.ID] = model.TitleLine(row.ThreadName)
			}
		}
	}
	codexTitleCache.Lock()
	if len(codexTitleCache.byPath) >= 32 {
		clear(codexTitleCache.byPath)
	}
	codexTitleCache.byPath[path] = codexTitleEntry{size: info.Size(), mod: info.ModTime(), names: names}
	title := names[id]
	codexTitleCache.Unlock()
	return title
}

// Rebinding re-reads the process's open files: /proc on Linux is cheap, but
// every read on Darwin runs lsof, once per Codex Agent.
const (
	codexRebindLinux  = 2 * time.Second
	codexRebindDarwin = 15 * time.Second
)

func codexRebindInterval(goos string) time.Duration {
	if goos == "darwin" {
		return codexRebindDarwin
	}
	return codexRebindLinux
}

// codexRebindEvery bounds how often a poll re-reads the process's open files.
// The check before a delivery (LiveCodexThread) does not wait for it.
var codexRebindEvery = codexRebindInterval(runtime.GOOS)

func loadCodex(m model.Manifest, s *model.Snapshot, state *runState, ctx context.Context) {
	b := BindExplicit(m)
	if b.Transcript == "" {
		var err error
		b, err = discoverCodexProcess(m)
		if err != nil {
			s.Warnings = append(s.Warnings, err.Error())
		}
	} else if time.Since(state.rebound) >= codexRebindEvery {
		// A /new inside the running CLI opens another rollout.
		state.rebound = time.Now()
		b, _ = rebindCodexProcess(m, b)
	}
	if b.Transcript == "" {
		s.Source = "Send the first message in Codex to begin observing native activity"
		return
	}
	if b.SessionID == "" {
		b.SessionID = codexMetaID(b.Transcript)
	}
	if b.SessionID == "" {
		s.Warnings = append(s.Warnings, "Codex 记录尚未写入会话头")
		return
	}
	s.Source = b.Transcript
	s.Title = codexThreadTitle(codexHome(m), b.SessionID)
	c := state.codex
	if c == nil || c.rootID != b.SessionID || c.agents[c.rootID].Source != b.Transcript {
		if c != nil && state.keep {
			state.rebuild = true // rebound: the new session is read from its start elsewhere
			return
		}
		c = newCodexRun(m, s.Agents[0], b)
		c.mark = state.mark(func() *model.Agent { return c.agents[c.rootID] })
	}
	read := func() ([]string, bool, error) {
		c.readContext = ctx
		defer func() { c.readContext = nil }()
		return c.read(m, b)
	}
	warnings, observed, err := read()
	if errors.Is(err, errTruncated) {
		if state.keep {
			state.rebuild = true
			return
		}
		c = newCodexRun(m, s.Agents[0], b)
		c.mark = state.mark(func() *model.Agent { return c.agents[c.rootID] })
		warnings, observed, _ = read()
	}
	state.codex = c
	if ctx != nil && ctx.Err() != nil {
		return
	}
	if m.ForkSourceID != "" {
		s.Created = m.Created
	} else if f := c.files[b.SessionID]; f != nil && !f.created.IsZero() {
		s.Created = f.created
	}
	if f := c.files[b.SessionID]; f != nil && f.rules != nil {
		r := *f.rules
		s.CodexRules = &r
	}
	s.Warnings = append(s.Warnings, warnings...)
	s.Observed = observed
	view := c.clone()
	view.finalize()
	s.Agents = nil
	for _, id := range view.order {
		a := view.agents[id].Clone()
		if a.Name == "" {
			a.Name = model.Clip(id, 12)
		}
		s.Agents = append(s.Agents, a)
	}
	// Tasks are numbered by native creation time, independent of the order in
	// which thread transcripts were read.
	order := slices.Clone(view.taskOrder)
	sort.SliceStable(order, func(i, j int) bool { return view.links[order[i]].Created.Before(view.links[order[j]].Created) })
	for index, id := range order {
		t := *view.tasks[id]
		t.DisplayID = fmt.Sprintf("D%d", index+1)
		s.Tasks = append(s.Tasks, t)
	}
	readHooks(m, s, &state.hooks)
	state.launches = slices.Clone(c.launches)
	if state.external == nil {
		state.external = map[string]*externalTask{}
	}
	loadTasks(m, s, &state.tasks)
	if ctx != nil && ctx.Err() != nil {
		return
	}
	loadExternal(s, state.launches, state.external, externalHome())
}

func newCodexRun(m model.Manifest, root model.Agent, b Binding) *codexCollector {
	root.ID = b.SessionID
	root.Source = b.Transcript
	c := newCodexCollector(root)
	if m.ForkSourceID != "" {
		c.rootAfter = m.Created
	}
	return c
}

// read applies records appended to every known thread transcript, including
// threads discovered while reading.
func (c *codexCollector) read(m model.Manifest, b Binding) (warnings []string, observed bool, err error) {
	rootDir := filepath.Dir(b.Transcript)
	var rootDirFiles []string
	rootDirChecked := false
	var fallbackPaths []string
	fallbackListed := false
	fallbackMisses := 0
	now := time.Now()
	for i := 0; i < len(c.order); i++ {
		if c.readContext != nil && c.readContext.Err() != nil {
			return nil, false, c.readContext.Err()
		}
		id := c.order[i]
		a := c.agents[id]
		if a.Source == "" {
			if id == "" || strings.ContainsAny(id, `/\`) {
				continue
			}
			if !rootDirChecked {
				rootDirFiles = c.codexDirJSONL(rootDir)
				rootDirChecked = true
			}
			if found := codexFindTranscriptInDir(rootDir, rootDirFiles, id); found != "" {
				a.Source = found
				delete(c.missing, id)
			} else if lastMiss, missed := c.missing[id]; !missed || now.Sub(lastMiss) >= codexMissingScanTTL {
				if fallbackMisses == 0 {
					a.Source = codexFindTranscriptFallback(codexHome(m), id)
				} else {
					if !fallbackListed {
						fallbackPaths, fallbackListed = codexFallbackTranscripts(codexHome(m)), true
					}
					a.Source = findCodexTranscript(fallbackPaths, id)
				}
				fallbackMisses++
				if a.Source != "" {
					delete(c.missing, id)
				} else {
					if c.missing == nil {
						c.missing = map[string]time.Time{}
					}
					c.missing[id] = now
				}
			}
		}
		if a.Source == "" {
			continue
		}
		parseErr := c.parse(a.Source, id)
		if c.readContext != nil && c.readContext.Err() != nil {
			return nil, false, c.readContext.Err()
		}
		if errors.Is(parseErr, errTruncated) {
			return nil, false, parseErr
		}
		if parseErr != nil {
			warnings = append(warnings, "Codex "+model.Clip(id, 12)+"："+parseErr.Error())
		} else if id == b.SessionID {
			observed = true
		}
	}
	return warnings, observed, nil
}

// clone copies the state finalize derives task progress from, so the
// persistent collector only ever accumulates native records.
func (c *codexCollector) clone() *codexCollector {
	n := *c
	n.tasks = make(map[string]*model.Task, len(c.tasks))
	for id, t := range c.tasks {
		copied := *t
		n.tasks[id] = &copied
	}
	n.links = make(map[string]*codexAssignment, len(c.links))
	for id, l := range c.links {
		copied := *l
		n.links[id] = &copied
	}
	n.execActs, n.cells = c.execActs.clone(), c.cells.clone()
	return &n
}

func codexMetaID(path string) string {
	meta, err := readCodexMeta(path)
	if err != nil {
		return ""
	}
	return str(meta["id"])
}

func readCodexMeta(path string) (object, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64*1024)
	line, err := r.ReadString('\n')
	if err != nil && len(line) == 0 {
		return nil, err
	}
	var raw object
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return nil, err
	}
	if str(raw["type"]) != "session_meta" {
		return nil, fmt.Errorf("missing session_meta")
	}
	return obj(raw["payload"]), nil
}

// codexDirJSONL returns sorted .jsonl file names in dir, caching the listing
// until dir's modification time changes.
func (c *codexCollector) codexDirJSONL(dir string) []string {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		c.rootDir = dir
		c.rootDirMod = time.Time{}
		c.rootDirFiles = nil
		return nil
	}
	if c.rootDir == dir && c.rootDirFiles != nil && info.ModTime().Equal(c.rootDirMod) {
		return c.rootDirFiles
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	c.rootDir = dir
	c.rootDirMod = info.ModTime()
	c.rootDirFiles = names
	return names
}

func codexFindTranscriptInDir(dir string, names []string, id string) string {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return ""
	}
	suffix := id + ".jsonl"
	for _, name := range names {
		if strings.HasSuffix(name, suffix) {
			p := filepath.Join(dir, name)
			if codexMetaID(p) == id {
				return p
			}
		}
	}
	return ""
}

func codexFindTranscriptFallback(home, id string) string {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return ""
	}
	filePat := "*" + id + ".jsonl"
	if strings.ContainsAny(id, `[*?\`) {
		filePat = "*.jsonl"
	}
	for _, pattern := range []string{
		filepath.Join(home, "sessions", "*", "*", "*", filePat),
		filepath.Join(home, "archived_sessions", filePat),
	} {
		matches, _ := filepath.Glob(pattern)
		sort.Strings(matches)
		if found := findCodexTranscript(matches, id); found != "" {
			return found
		}
	}
	return ""
}

func codexFallbackTranscripts(home string) []string {
	var paths []string
	for _, pattern := range []string{
		filepath.Join(home, "sessions", "*", "*", "*", "*.jsonl"),
		filepath.Join(home, "archived_sessions", "*.jsonl"),
	} {
		matches, _ := filepath.Glob(pattern)
		sort.Strings(matches)
		paths = append(paths, matches...)
	}
	return paths
}

// codexTranscripts lists candidate transcript paths in lookup order: next to
// the root transcript, then all sessions, then archived sessions.
func codexTranscripts(home, rootPath string) []string {
	var paths []string
	for _, pattern := range []string{filepath.Join(filepath.Dir(rootPath), "*.jsonl"), filepath.Join(home, "sessions", "*", "*", "*", "*.jsonl"), filepath.Join(home, "archived_sessions", "*.jsonl")} {
		matches, _ := filepath.Glob(pattern)
		sort.Strings(matches)
		paths = append(paths, matches...)
	}
	return paths
}

// findCodexTranscript opens only files named for a known native UUID and
// validates them against session_meta.id. Unrelated transcripts are never opened.
func findCodexTranscript(paths []string, id string) string {
	for _, p := range paths {
		if strings.HasSuffix(filepath.Base(p), id+".jsonl") && codexMetaID(p) == id {
			return p
		}
	}
	return ""
}

func (c *codexCollector) ensure(id, parent, path string) *model.Agent {
	if a := c.agents[id]; a != nil {
		if a.ParentID == "" && id != c.rootID {
			a.ParentID = parent
		}
		return a
	}
	a := &model.Agent{ID: id, ParentID: parent, Name: filepath.Base(path), Kind: "subagent", Status: model.Unknown}
	if a.Name == "." || a.Name == "/" {
		a.Name = ""
	}
	c.agents[id] = a
	c.order = append(c.order, id)
	if path != "" {
		c.aliases[path] = id
	}
	return a
}

func (c *codexCollector) addTask(callID, name string, in object, parent, parentTurn string, at time.Time) string {
	id := "delegate:" + callID
	title := str(in["task_name"])
	if title == "" {
		title = str(in["target"])
	}
	if title == "" {
		title = name
	}
	title = filepath.Base(title)
	description, note := assignmentText(str(in["message"]))
	t := &model.Task{ID: id, Title: title, Description: description, ContentNote: note, Owner: str(in["task_name"]), Status: model.Pending, StatusAt: at}
	if t.Owner == "" {
		t.Owner = str(in["target"])
	}
	c.tasks[id] = t
	c.links[id] = &codexAssignment{Name: name, ParentTurn: parentTurn, Created: at}
	c.taskOrder = append(c.taskOrder, id)
	if childID := c.aliases[t.Owner]; childID != "" {
		c.links[id].Child = childID
		c.assignments[childID] = append(c.assignments[childID], id)
		t.Owner = childID
		c.agents[childID].Task = t.Description
	}
	c.calls[callID] = codexCall{Name: name, Input: in, TaskID: id, Time: at, Parent: parent, ParentTurn: parentTurn}
	return id
}

// parse applies the records appended to a thread transcript since the last call.
func (c *codexCollector) parse(path, id string) error {
	f := c.files[id]
	if f == nil || f.jsonl.path != path {
		var err error
		f, err = newCodexFile(path, id)
		if err != nil {
			return err
		}
		if id == c.rootID {
			f.jsonl.mark = c.mark
		}
		c.files[id] = f
	}
	f.jsonl.ctx, f.jsonl.reader = c.readContext, c.readSource
	defer func() { f.jsonl.ctx = nil }()
	// Tool output is skipped undecoded, except while a command that starts an
	// external task waits for the output naming it.
	keep := func(prefix []byte) bool {
		if codexRecord(prefix) {
			return true
		}
		// A script still running (FT94-02) says so at the start of its output.
		running := bytes.Contains(prefix[:min(len(prefix), 1024)], scriptRunning)
		if len(c.launchCalls) == 0 && !running && !f.script.silent() {
			return false
		}
		t := append(leadingTypes(prefix, codexDescend), "", "")
		return t[0] == "response_item" && t[1] == "custom_tool_call_output"
	}
	return f.jsonl.read(keep, func(o object) { c.apply(f, id, o) })
}

func newCodexFile(path, id string) (*codexFile, error) {
	meta, err := readCodexMeta(path)
	if err != nil {
		return nil, err
	}
	if str(meta["id"]) != id {
		return nil, fmt.Errorf("记录所属线程与该 Agent 不符")
	}
	start, _ := meta["subagent_history_start_ordinal"].(float64)
	return &codexFile{jsonl: jsonlFile{path: path, trim: trimCodexCommand}, seen: map[string]bool{}, startOrdinal: start}, nil
}

// apply is one record of thread id's transcript. The read-only session page
// (sessions_ux S1) applies records one at a time from a window of the file.
func (c *codexCollector) apply(f *codexFile, id string, o object) {
	a := c.agents[id]
	seenMessages := f.seen
	kind := str(o["type"])
	p := obj(o["payload"])
	at := when(o["timestamp"])
	if id == c.rootID && !at.IsZero() && (c.rootAfter.IsZero() || !at.Before(c.rootAfter)) && (f.created.IsZero() || at.Before(f.created)) {
		f.created = at
	}
	if name := codexCurrentModel(o); name != "" {
		a.Usage.Model = name
	}
	// Model settings are metadata, not Agent activity. In particular, picking a
	// model after task_complete must leave the session's done state untouched.
	if kind == "turn_context" || kind == "event_msg" && str(p["type"]) == "thread_settings_applied" {
		return
	}
	if kind == "session_meta" {
		if f.metadataSeen {
			return
		}
		f.metadataSeen = true
		if str(p["id"]) != id {
			return
		}
		parent := str(p["parent_thread_id"])
		spawn := obj(nested(p["source"], "subagent", "thread_spawn"))
		if parent == "" {
			parent = str(spawn["parent_thread_id"])
		}
		if id != c.rootID && parent != "" {
			a.ParentID = parent
		}
		alias := str(p["agent_path"])
		if alias == "" {
			alias = str(spawn["agent_path"])
		}
		if alias != "" {
			c.aliases[alias] = id
			if id != c.rootID {
				a.Name = filepath.Base(alias)
			}
		}
		if role := str(spawn["agent_role"]); role != "" {
			a.Kind = role
		}
		return
	}
	// Before the fork and ordinal cuts: a fork's inherited block is still
	// the one in its context.
	if kind == "response_item" && str(p["type"]) == "message" && str(p["role"]) == "user" {
		if r := codexRules(p["content"], at); r != nil {
			f.rules = r
		}
	}
	if f.startOrdinal > 0 {
		ordinal, ok := o["ordinal"].(float64)
		if !ok || ordinal < f.startOrdinal {
			return
		}
	}
	if id == c.rootID && !c.rootAfter.IsZero() && (at.IsZero() || at.Before(c.rootAfter)) {
		return
	}
	a.Note(at)
	if kind == "response_item" {
		switch str(p["type"]) {
		case "custom_tool_call":
			act := codexExecActivity(str(p["input"]))
			a.Act(act, at)
			c.execActs.put(str(p["call_id"]), act)
			for i, command := range execCommandList(str(p["input"])) {
				noteCommandEffect(a, fmt.Sprintf("%s#%d", str(p["call_id"]), i), command, at)
			}
			commandStarted(a, str(p["call_id"]), execScriptCommands(str(p["input"])), at)
			f.script = codexScriptCall{ID: str(p["call_id"]), Activity: act}
			if cli := externalTaskCLI(str(p["input"])); cli != "" {
				c.launchCalls[str(p["call_id"])] = taskCall{parent: id, cli: cli}
			}
		case "custom_tool_call_output":
			commandReturned(a, str(p["call_id"]), func() (bool, string) { return codexCommandResult(str(p["output"]) + "\n" + contentText(p["output"])) })
			if m := scriptRunningID.FindStringSubmatch(str(p["output"]) + "\n" + contentText(p["output"])); m != nil {
				act, _ := c.execActs.get(str(p["call_id"]))
				c.cells.put(m[1], act)
			}
			if call, ok := c.launchCalls[str(p["call_id"])]; ok {
				delete(c.launchCalls, str(p["call_id"]))
				output := str(p["output"]) + "\n" + contentText(p["output"])
				c.launches = append(c.launches, externalLaunches(output, call.cli, call.parent, at)...)
			}
			if script := f.script; script.ID == str(p["call_id"]) {
				f.script = codexScriptCall{}
				if failed, known := codexScriptStatus(strings.TrimSpace(firstNonEmpty(str(p["output"]), contentText(p["output"])))); known && script.Commands == 0 {
					a.Result(model.ToolResult{Text: script.Activity, At: at, Failed: failed, Wait: waitActivity(script.Activity)})
				}
			}
		case "function_call":
			name := str(p["name"])
			callID := str(p["call_id"])
			var in object
			_ = json.Unmarshal([]byte(str(p["arguments"])), &in)
			if strings.Contains(name, ".") {
				parts := strings.Split(name, ".")
				name = parts[len(parts)-1]
			}
			if name == "spawn_agent" || name == "followup_task" {
				parentTurn := f.turn
				c.addTask(callID, name, in, id, parentTurn, at)
				a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: "delegated · " + str(in["task_name"]), Text: publicAssignment(str(in["message"]))})
			} else {
				c.calls[callID] = codexCall{Name: name, Input: in, Time: at, Parent: id}
			}
			if name == "update_plan" {
				if steps, ok := codexPlan(in); ok {
					a.Plan = model.NewPlan(steps, at)
				}
			}
			if name == "send_message" {
				a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: "message → " + str(in["target"]), Text: publicAssignment(str(in["message"]))})
			}
			act := codexCallActivity(name, in)
			if cell := fmt.Sprint(in["cell_id"]); name == "wait" && in["cell_id"] != nil {
				act = c.cellWait(cell) // its own script, not a sub-Agent (FT94-02)
			}
			a.Act(act, at)
			if call, ok := c.calls[callID]; ok {
				call.Activity = act
				call.Dispatch = name == "spawn_agent" || name == "followup_task" || name == "send_message"
				c.calls[callID] = call
			}
			if name == "exec_command" || name == "shell" {
				noteCommandEffect(a, callID, firstNonEmpty(str(in["cmd"]), commandText(in["command"])), at)
			}
			if cli := externalTaskCLI(firstNonEmpty(str(in["cmd"]), commandText(in["command"]))); (name == "exec_command" || name == "shell") && cli != "" {
				c.launchCalls[callID] = taskCall{parent: id, cli: cli}
			}
			if name == "exec_command" || name == "shell" {
				commandStarted(a, callID, firstNonEmpty(str(in["cmd"]), commandText(in["command"])), at)
			}
			if ops := ephemeralOps(firstNonEmpty(str(in["cmd"]), commandText(in["command"]))); (name == "exec_command" || name == "shell") && len(ops) > 0 {
				c.ephemeralCalls[callID] = ephemeralCall{ops: ops, at: at}
			}
			if name == "request_user_input" || name == "request_user_input_async" {
				if ask := codexAsk(in, at); ask != nil {
					ask.ID = callID
					ask.Async = name == "request_user_input_async"
					a.Ask = ask
					delete(c.answered, id)
					a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: "question", Text: ask.Text})
				}
			}
		case "function_call_output":
			commandReturned(a, str(p["call_id"]), func() (bool, string) { return codexCommandResult(str(p["output"]) + "\n" + contentText(p["output"])) })
			if call, ok := c.launchCalls[str(p["call_id"])]; ok {
				delete(c.launchCalls, str(p["call_id"]))
				c.launches = append(c.launches, externalLaunches(str(p["output"]), call.cli, call.parent, at)...)
			}
			if call, ok := c.ephemeralCalls[str(p["call_id"])]; ok {
				delete(c.ephemeralCalls, str(p["call_id"]))
				noteEphemeralEnv(a, call, str(p["output"])+"\n"+contentText(p["output"]), false, at)
			}
			call := c.calls[str(p["call_id"])]
			if call.Name == "request_user_input" && a.Ask != nil && !a.Ask.At.After(call.Time) {
				a.Ask = nil // the synchronous variant returns the answer itself
			}
			var result object
			_ = json.Unmarshal([]byte(str(p["output"])), &result)
			if call.Activity != "" && !codexRunsCommands(call.Name) {
				// A result's own error field is the only structured failure a
				// call without an exit code has.
				failed := result["error"] != nil
				r := model.ToolResult{Text: call.Activity, At: at, Failed: failed, Wait: waitActivity(call.Activity), Dispatch: call.Dispatch && !failed}
				if failed {
					r.Error = fmt.Sprint(result["error"])
				}
				a.Result(r)
			}
			if call.TaskID != "" && result["error"] != nil {
				model.SetTaskStatus(c.tasks[call.TaskID], model.Failed, at)
			}
			if call.TaskID != "" {
				childID := str(result["agent_id"])
				if childID == "" {
					childID = str(result["id"])
				}
				if childID != "" {
					child := c.ensure(childID, id, str(call.Input["task_name"]))
					c.bindTask(child, call, at)
				}
			}
		case "message", "agent_message":
			if str(p["type"]) == "message" && str(p["role"]) != "user" && str(p["role"]) != "assistant" {
				return
			}
			messageID := str(p["id"])
			if messageID != "" && seenMessages[messageID] {
				return
			}
			if messageID != "" {
				seenMessages[messageID] = true
			}
			role := str(p["role"])
			if role == "" {
				role = str(p["author"]) + " → " + str(p["recipient"])
			}
			a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: role, Text: contentText(p["content"]), NativeID: messageID})
			if role == "user" {
				model.SetAgentStatus(a, model.Active, at)
				text := contentText(p["content"])
				addUserTurn(a, messageID, text, at, nil)
				if id == c.rootID && a.Task == "" {
					a.Task = promptTitle(text)
				}
				switch {
				case strings.HasPrefix(strings.TrimSpace(text), "<send_user_message_question_reply>"):
					a.Ask = nil
				case a.Ask != nil && !at.Before(a.Ask.At):
					// A message may steer the running turn rather than answer;
					// once the turn it joins ends, the question is behind the user.
					c.answered[id] = true
				}
			}
			if role == "assistant" && (str(p["phase"]) == "final_answer" || str(p["phase"]) == "final") {
				// With turn events only task_complete/turn_aborted end the
				// turn; a final answer still puts a question the user wrote
				// back to behind them.
				if !f.turnEvents {
					model.SetAgentStatus(a, model.Done, at)
				}
				c.settle(id, a)
			}
		}
	}
	if kind != "event_msg" {
		return
	}
	switch str(p["type"]) {
	case "task_started":
		f.script = codexScriptCall{}
		f.turnEvents = true
		f.turn = str(p["turn_id"])
		if f.turn != "" {
			c.turns[id] = append(c.turns[id], codexTurn{ID: f.turn, Parent: str(nested(p["turn_attribution"], "parent_turn_id")), At: at})
		}
		model.SetAgentStatus(a, model.Active, at)
	case "task_complete":
		f.script = codexScriptCall{}
		// A failed turn also ends with task_complete: the error is on the
		// payload and last_agent_message is null (Codex 0.163). It is not a
		// completed task and must not notify as one.
		if e := obj(p["error"]); len(e) > 0 {
			message := strings.TrimSpace(str(e["message"]))
			if message == "" {
				message = "Codex 回合出错"
			}
			model.SetAgentStatus(a, model.Failed, at)
			if !at.Before(a.StatusAt) {
				f := classifyCodexError(e["codex_error_info"], message, at)
				applyFailure(a, f)
			}
			a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: "error", Text: message})
		} else {
			model.SetAgentStatus(a, model.Done, at)
		}
		c.settle(id, a)
	case "turn_aborted":
		f.script = codexScriptCall{}
		model.SetAgentStatus(a, model.Done, at)
		if !at.Before(a.StatusAt) {
			a.Interrupted = true
		}
		if a.Ask != nil && !a.Ask.At.After(at) {
			a.Ask = nil
			delete(c.answered, id)
		}
		c.settle(id, a)
	case "token_count":
		info := obj(p["info"])
		if total, ok := nested(info, "last_token_usage", "total_tokens").(float64); ok {
			a.Usage.Context = int(total)
			a.Usage.At = at
			a.Usage.Source = "codex"
		}
		if window, ok := info["model_context_window"].(float64); ok {
			a.Usage.Window = int(window)
		}
		if total, ok := codexTokensOf(info["total_token_usage"]); ok && total != f.spend.total {
			f.spend.total = total
			f.spend.requests++
			if last, _ := codexTokensOf(info["last_token_usage"]); last.miss() {
				f.spend.misses++
			}
			// Fresh values each time: snapshots keep the pointers.
			a.Usage.Telemetry = total.telemetry(f.spend.requests)
			a.Usage.Cache = total.cache(int(f.spend.requests), f.spend.misses)
		}
		// Codex reports its account windows natively, no statusLine.
		if limits := usage.CodexLimits(p["rate_limits"], at); len(limits) > 0 {
			a.Usage.Limits = limits
		}
	case "item_completed":
		item := obj(p["item"])
		switch str(item["type"]) {
		case "FileChange":
			if status := str(item["status"]); status != "" && status != "completed" {
				return
			}
			changes := obj(item["changes"])
			paths := make([]string, 0, len(changes))
			for path := range changes {
				paths = append(paths, path)
			}
			sort.Strings(paths)
			for _, path := range paths {
				change := obj(changes[path])
				edit := model.Change{Path: path, Kind: str(change["type"]), At: at}
				switch edit.Kind {
				case "update":
					edit.Added, edit.Removed = diffCounts(str(change["unified_diff"]))
				case "add":
					edit.Added = lineCount(str(change["content"]))
				case "delete":
					edit.Removed = lineCount(str(change["content"]))
				}
				if moved := str(change["move_path"]); moved != "" {
					edit.Path = moved
					a.Changes = model.MoveChange(a.Changes, path, edit)
					continue
				}
				a.Changes = model.AddChange(a.Changes, edit)
			}
		case "CommandExecution":
			cmd := codexCommand(item, at)
			a.Commands.Start(cmd)
			noteCheck(a, cmd)
			f.script.Commands++
			reason := "命令失败"
			if cmd.ExitCode != nil {
				reason = fmt.Sprintf("退出码 %d", *cmd.ExitCode)
			}
			a.Result(commandResult(cmd.Command, at, commandEnd{Cwd: cmd.Cwd, Code: cmd.ExitCode, Failed: cmd.Failed, Silent: commandSilent(item), Reason: reason}))
			// A finished command with its output in one record (code mode).
			if ops := ephemeralOps(commandText(item["command"])); len(ops) > 0 {
				start := at
				if secs, ok := nested(item, "duration", "secs").(float64); ok {
					start = at.Add(-time.Duration(secs) * time.Second)
				}
				code := fmt.Sprint(item["exit_code"]) // a number, sometimes a string
				noteEphemeralEnv(a, ephemeralCall{ops: ops, at: start}, str(item["aggregated_output"]), str(item["status"]) == "failed" || code != "0" && code != "<nil>", at)
			}
		case "ContextCompaction":
			a.Usage.Compactions++
		case "SubAgentActivity":
			childID := str(item["agent_thread_id"])
			if childID == "" {
				return
			}
			child := c.ensure(childID, id, str(item["agent_path"]))
			call := c.calls[str(item["id"])]
			if alias := str(item["agent_path"]); alias != "" {
				c.aliases[alias] = childID
				child.Name = filepath.Base(alias)
			}
			if call.TaskID != "" {
				c.bindTask(child, call, at)
			}
			switch str(item["kind"]) {
			case "started":
				model.SetAgentStatus(child, model.Active, at)
				if call.TaskID != "" {
					model.SetTaskStatus(c.tasks[call.TaskID], model.Active, at)
				}
			case "completed":
				model.SetAgentStatus(child, model.Complete, at)
				if completionID := str(item["id"]); strings.HasPrefix(completionID, "subagent-completed-") {
					c.completions = append(c.completions, codexCompletion{Child: childID, Turn: strings.TrimPrefix(completionID, "subagent-completed-"), At: at})
				}
			}
		case "CollabAgentToolCall":
			for childID, v := range obj(item["agents_states"]) {
				state := str(v)
				if state == "" {
					state = str(obj(v)["status"])
				}
				child := c.ensure(childID, id, "")
				if state == "errored" || state == "failed" {
					model.SetAgentStatus(child, model.Failed, at)
				}
				if state == "completed" {
					model.SetAgentStatus(child, model.Complete, at)
				}
			}
		case "AgentMessage":
			messageID := str(item["id"])
			if messageID != "" && seenMessages[messageID] {
				return
			}
			// An async ask echoes its question as an AgentMessage (id = the
			// call id, delivery "async", Codex 0.163); the question entry
			// already holds it.
			if str(item["delivery"]) == "async" {
				return
			}
			if messageID != "" {
				seenMessages[messageID] = true
			}
			a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: "assistant", Text: contentText(item["content"]), NativeID: messageID})
			if phase := str(item["phase"]); !f.turnEvents && (phase == "final_answer" || phase == "final") {
				model.SetAgentStatus(a, model.Done, at)
			}
		}
	}
}

func (c *codexCollector) bindTask(child *model.Agent, call codexCall, at time.Time) {
	if call.TaskID == "" {
		return
	}
	t := c.tasks[call.TaskID]
	if t == nil {
		return
	}
	t.Owner = child.ID
	c.links[call.TaskID].Child = child.ID
	child.Task = t.Description
	for _, id := range c.assignments[child.ID] {
		if id == call.TaskID {
			return
		}
	}
	c.assignments[child.ID] = append(c.assignments[child.ID], call.TaskID)
}
func (c *codexCollector) finalize() {
	for child, assignments := range c.assignments {
		turns := c.turns[child]
		// Creating a new native child binds spawn to its first own turn. The
		// inherited parent history was removed before these turns were collected.
		if len(turns) > 0 {
			for _, taskID := range assignments {
				link := c.links[taskID]
				if link.Name == "spawn_agent" {
					link.Turn = turns[0].ID
					break
				}
			}
		}
		for _, turn := range turns {
			alreadyBound := false
			for _, taskID := range assignments {
				if c.links[taskID].Turn == turn.ID {
					alreadyBound = true
					break
				}
			}
			if alreadyBound {
				continue
			}
			var candidates []string
			for _, taskID := range assignments {
				link := c.links[taskID]
				if link.Turn == "" && link.ParentTurn != "" && link.ParentTurn == turn.Parent && !link.Created.After(turn.At) {
					candidates = append(candidates, taskID)
				}
			}
			if len(candidates) == 1 {
				c.links[candidates[0]].Turn = turn.ID
			} else if len(candidates) > 1 {
				for _, taskID := range candidates {
					t := c.tasks[taskID]
					t.Status = model.Unknown
					t.StateReason = "多个分派共用同一个原生回合，进度无法确认。"
				}
			}
		}
		for _, taskID := range assignments {
			link := c.links[taskID]
			for _, turn := range turns {
				if link.Turn == turn.ID && c.tasks[taskID].Status != model.Failed {
					model.SetTaskStatus(c.tasks[taskID], model.Active, turn.At)
				}
			}
		}
	}
	for _, completion := range c.completions {
		assignments := c.assignments[completion.Child]
		// A single initial spawn remains attributable even if its transcript
		// has not been flushed yet. Multiple assignments require a native turn.
		if len(assignments) == 1 {
			link := c.links[assignments[0]]
			if link.Name == "spawn_agent" && link.Turn == "" {
				link.Turn = completion.Turn
			}
		}
		for _, taskID := range assignments {
			if c.links[taskID].Turn == completion.Turn && c.tasks[taskID].Status != model.Failed {
				model.SetTaskStatus(c.tasks[taskID], model.Complete, completion.At)
			}
		}
	}
	for taskID, link := range c.links {
		if link.Turn == "" && c.tasks[taskID].StateReason == "" {
			c.tasks[taskID].StateReason = "等待唯一的原生回合来确认此分派的进度。"
		}
	}
}

// codexAgentsHeader starts the user message Codex builds from the AGENTS.md
// files of a directory: the header, then the files' text in <INSTRUCTIONS>.
const codexAgentsHeader = "# AGENTS.md instructions for "

func codexRules(content any, at time.Time) *model.CodexRules {
	for _, chunk := range arr(content) {
		text := str(obj(chunk)["text"])
		rest, ok := strings.CutPrefix(text, codexAgentsHeader)
		if !ok {
			continue
		}
		dir, body, _ := strings.Cut(rest, "\n")
		body = strings.TrimSpace(body)
		body = strings.TrimSuffix(strings.TrimPrefix(body, "<INSTRUCTIONS>"), "</INSTRUCTIONS>")
		return &model.CodexRules{Dir: strings.TrimSpace(dir), Bytes: len(strings.TrimSpace(body)), Read: at}
	}
	return nil
}

func contentText(v any) string {
	var parts []string
	for _, chunk := range arr(v) {
		c := obj(chunk)
		switch str(c["type"]) {
		case "input_text", "output_text", "text", "Text":
			if t := str(c["text"]); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// CodexRuleFiles are the AGENTS.md files Codex builds its block for dir from,
// by its own lookup (codex-cli 0.163): AGENTS.override.md, else AGENTS.md, in
// the Codex home, then in every directory from the project root (the nearest
// ancestor holding .git, else dir itself) down to dir (projectChain).
// Empty files are skipped as Codex skips them. Fallback names from the
// user's project_doc_fallback_filenames are not followed.
func CodexRuleFiles(home, dir string) []RuleCandidate {
	var out []RuleCandidate
	pick := func(d, kind string) {
		if p := codexDoc(d); p != "" {
			out = append(out, RuleCandidate{Path: p, Kind: kind})
		}
	}
	if home != "" {
		pick(home, "User")
	}
	for _, d := range projectChain(dir) {
		pick(d, "Project")
	}
	return out
}

// codexDoc is the doc Codex reads in directory d: AGENTS.override.md, else
// AGENTS.md, a non-empty regular file; "" for none.
func codexDoc(d string) string {
	for _, name := range []string{"AGENTS.override.md", "AGENTS.md"} {
		if p := filepath.Join(d, name); nonEmptyFile(p) {
			return p
		}
	}
	return ""
}

func nonEmptyFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular() && st.Size() > 0
}

// projectChain is every directory from dir's project root (the nearest
// ancestor holding .git, a directory or a worktree's file, else dir itself)
// down to dir, symlinks resolved: where Codex looks for project docs.
func projectChain(dir string) []string {
	if dir == "" {
		return nil
	}
	dir = filepath.Clean(dir)
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real // the files are where the directory really is (macOS /tmp too)
	}
	root := dir
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			root = d
			break
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	var chain []string
	for d := dir; ; d = filepath.Dir(d) {
		chain = append(chain, d)
		if d == root || filepath.Dir(d) == d {
			break
		}
	}
	slices.Reverse(chain)
	return chain
}

// ClaudeOnlyRules are the CLAUDE.md files (and .claude/CLAUDE.md) on dir's
// project chain when Codex finds no project doc there (FT77-03): a Codex
// started in dir reads none of these rules. Nil when there is an AGENTS file
// or no non-empty CLAUDE.md.
func ClaudeOnlyRules(dir string) []string {
	var claude []string
	for _, d := range projectChain(dir) {
		if codexDoc(d) != "" {
			return nil // Codex reads this directory's AGENTS file
		}
		for _, name := range []string{"CLAUDE.md", filepath.Join(".claude", "CLAUDE.md")} {
			if p := filepath.Join(d, name); nonEmptyFile(p) {
				claude = append(claude, p)
			}
		}
	}
	return claude
}

// CodexRulesNote is the line task start prints for a Codex task whose
// project rules are only in CLAUDE.md files it has not attached with --with
// (FT77-03); "" otherwise.
func CodexRulesNote(t TaskMeta) string {
	if t.Engine != "codex" {
		return ""
	}
	var missed []string
	for _, p := range ClaudeOnlyRules(t.Workdir) {
		if !slices.ContainsFunc(t.With, func(w TaskWithFile) bool { return sameFile(w.Path, p) }) {
			missed = append(missed, p)
		}
	}
	if len(missed) == 0 {
		return ""
	}
	return "提示：这个仓库的规则只写在 CLAUDE.md，Codex 不会读；可以用 --with " + strings.Join(missed, " --with ") + " 附上"
}

// sameFile: a and b name the same file, symlinks resolved.
func sameFile(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

// RuleCandidate is one rule file a CLI reads by its lookup rules.
type RuleCandidate struct {
	Path, Kind string
}

// CodexHome is the Codex home the run's CLI reads.
func CodexHome(m model.Manifest) string { return codexHome(m) }
