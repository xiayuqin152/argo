package providers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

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
	index       *promptIndex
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
	launches       []externalLaunch
	// FT94-02: code-mode scripts still running when their exec call
	// returned ("Script running with cell ID N"), so `wait {cell_id}` can say
	// which command it waits for. execActs keeps the latest exec calls'
	// activity by call id, cells the running cells' activity by cell id.
	execActs     *recentMap[string]
	cells        *recentMap[string]
	rootDir      string
	rootDirMod   time.Time
	rootDirFiles []string
	missing      map[string]time.Time
	before       time.Time
	title        string
	observed     bool
	warnings     []string
}

func (c *codexCollector) rootPastCutoff() bool {
	if c == nil {
		return false
	}
	if f := c.files[c.rootID]; f != nil && f.pastCutoff {
		return true
	}
	return false
}

func (c *codexCollector) checkCutoff(f *codexFile, at time.Time) error {
	if !at.IsZero() {
		if !c.before.IsZero() && at.After(c.before) {
			f.pastCutoff = true
			return errStopScan
		}
		if at.After(f.maxTime) {
			f.maxTime = at
		}
	}
	return nil
}

const codexMissingScanTTL = 5 * time.Second

// recentMap is a map keeping only its newest recentKeep keys.
type recentMap[T any] struct {
	m     map[string]T
	order []string
}

const recentKeep = 256

func newRecentMap() *recentMap[string] { return &recentMap[string]{m: map[string]string{}} }

func (r *recentMap[T]) put(k string, v T) {
	if r.m == nil {
		r.m = make(map[string]T)
	}
	if _, ok := r.m[k]; !ok {
		r.order = append(r.order, k)
		if len(r.order) > recentKeep {
			delete(r.m, r.order[0])
			r.order = r.order[1:]
		}
	}
	r.m[k] = v
}

func (r *recentMap[T]) get(k string) (T, bool) { v, ok := r.m[k]; return v, ok }

func (r *recentMap[T]) clone() *recentMap[T] {
	n := &recentMap[T]{m: make(map[string]T, len(r.m)), order: slices.Clone(r.order)}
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
	owners        promptOwners
	promptTurn    string
	jsonl         jsonlFile
	seen          map[string]bool
	startOrdinal  codexHistoryStart
	metadataSeen  bool
	turn          string
	answerTurn    string
	pendingAnswer codexPendingAnswer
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
	script     codexScriptCall
	pastCutoff bool
	maxTime    time.Time
}

// codexScriptCall is a code-mode `exec` call whose output has not come yet.
// The commands a script runs end as CommandExecution items, one result each;
// a script that ran none (an apply_patch, a view_image) ends only in its own
// output, whose status line is then its result.
type codexScriptCall struct {
	ID, Activity string
	Commands     int  // CommandExecution items since the call
	hasCommand   bool // execScriptCommands(input) was non-empty
}

// silent reports a pending script that has run no command: the next output
// is its only result, so it is the one custom tool output worth decoding.
func (s codexScriptCall) silent() bool { return s.ID != "" && s.Commands == 0 }

func hasAnyPendingSCM(a *model.Agent) bool {
	return a != nil && slices.ContainsFunc(a.SCMBuilds, func(b model.SCMBuild) bool { return b.Result == "" })
}

func codexNeedsScriptOutput(a *model.Agent, script codexScriptCall) bool {
	b := commandReader.Load()
	if b == nil {
		return false
	}
	switch b.r.(type) {
	case RuleCommandReader, *RuleCommandReader:
		return a != nil && (a.AwaitsSCMResult(script.ID) || hasAnyPendingSCM(a))
	default:
		return script.hasCommand
	}
}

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
// cache-write tokens inside input_tokens. Presence distinguishes a missing
// cache split from an explicit correction to zero.
type codexTokens struct {
	Input, Read, Write, Output, Gross    int64
	Cached, Written, hasInput, hasOutput bool
}

func codexTokensOf(v any) codexTokens {
	u := obj(v)
	input, ok := u["input_tokens"].(float64)
	read, cached := u["cached_input_tokens"].(float64)
	write, written := u["cache_write_input_tokens"].(float64)
	output, hasOutput := u["output_tokens"].(float64)
	return codexTokens{Input: tokenCount(input), Read: tokenCount(read), Write: tokenCount(write), Output: tokenCount(output),
		Gross: tokenCount(u["total_tokens"]), Cached: cached, Written: written, hasInput: ok, hasOutput: hasOutput}.measured()
}

func (t codexTokens) measured() codexTokens {
	if t.hasInput && t.Gross > 0 && t.Input == 0 && t.Output == 0 {
		// Older records can pad a total-only observation with zero parts.
		return codexTokens{Gross: t.Gross}
	}
	return t
}

// Cache reads and writes are disjoint subsets of Codex input. Keep the
// same split in live telemetry, manual tails, history and output rates.
func (t codexTokens) normalized() codexTokens {
	t.Read = min(t.Read, t.Input)
	t.Write = min(t.Write, t.Input-t.Read)
	return t
}

func (t codexTokens) uncached() int64 { return t.Input - t.Read - t.Write }

// telemetry is a total_token_usage in the OTel accounting's shape, whose
// input excludes cache reads and writes. requests is -1 when unknown.
func (t codexTokens) telemetry(requests int64) *model.TelemetryUsage {
	u := &model.TelemetryUsage{Requests: requests, InputTokens: t.uncached(), OutputTokens: t.Output, CacheReadTokens: t.Read, CacheCreationTokens: t.Write}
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

// codexSpend projects the ledger onto the thread's native balance
// and, for managed sessions, its per-model budget.
type codexSpend struct {
	current      string // full, explicitly selected price key, independent of the displayed label
	total        codexTokens
	requests     int64
	misses       int
	level        int64
	ledger       *codexLedger
	err          error
	pending      bool
	pendingModel string
}

func (s *codexSpend) setModel(u *model.Usage, name string) {
	if name != "" {
		s.current = name
		u.Model = model.Clip(model.OneLine(name), 120)
	}
}

func (t codexTokens) withCache(older codexTokens) codexTokens {
	if !t.Cached {
		t.Read, t.Cached = older.Read, older.Cached
	}
	if !t.Written {
		t.Write, t.Written = older.Write, older.Written
	}
	return t
}

func (t codexTokens) withAmounts(older codexTokens) codexTokens {
	if !t.hasInput {
		t.Input, t.hasInput = older.Input, older.hasInput
	}
	if !t.hasOutput {
		t.Output, t.hasOutput = older.Output, older.hasOutput
	}
	return t
}

// The last call must account for the whole increase. A cache-only
// update has no size of its own, so the thread total identifies it.
func (t codexTokens) matches(base, last codexTokens) bool {
	gain := t.Gross - base.Gross
	split := last.Gross == 0 && !last.hasInput && !last.hasOutput && (last.Cached || last.Written)
	return gain > 0 && (split || gain == last.Gross || gain == last.Input+last.Output) && t.matchesAmounts(base, last)
}

func (s *codexSpend) markPending(name string) {
	if !s.pending {
		s.pending, s.pendingModel = true, name
	} else if s.pendingModel != name {
		s.pendingModel = ""
	}
}

// Managed and manual readers show the thread's native balance, even when
// the visible rollout starts part way through it. Only a managed reader
// also needs model attribution for the budget.
func (s *codexSpend) observe(f *jsonlFile, u *model.Usage, r codexReport, infoModel string) bool {
	name := firstString(s.current, infoModel)
	loose := !r.response && r.sum.Gross == 0
	// Legacy manual tails report the latest native balance. Without
	// a call identity a measured rollback replaces the old cache split.
	if u == nil && !r.response && r.ordinal == 0 && r.sum.hasInput && r.sum.hasOutput &&
		r.sum.Gross > 0 && r.sum.Gross < s.level && (s.total.Cached || s.total.Written) && !r.last.Cached && !r.last.Written &&
		s.ledger != nil && s.ledger.LastOrdinal == 0 && len(s.ledger.ids) == 0 {
		*s = codexSpend{}
	}
	if s.ledger == nil {
		s.ledger = &codexLedger{CodexCall: &CodexCall{}, local: true, unpriced: u == nil}
	}
	r.callModel = infoModel
	result, err := s.ledger.record(f, r, time.Time{}, s.current, "", func(c *CodexCall, before CodexCall, _ UsageCounters, current bool) {
		if c.Total > 0 {
			s.charge(u, *c, before, r.sum, current)
		} else if current && r.last.withTotal().Gross > 0 {
			s.markPending(name)
		}
	})
	s.err = err
	if result != currentCall {
		return false
	}
	if loose {
		return true
	}
	if u != nil && s.current == "" && infoModel != "" {
		u.Model = model.Clip(model.OneLine(infoModel), 120)
	}
	return true
}

func (s *codexSpend) charge(u *model.Usage, c, prev CodexCall, sum codexTokens, current bool) {
	parts := c.parts()
	before := s.total
	was := prev.Total > 0 && (prev.Total == s.level || prev.Quality == UsageComponents && prev.complete())
	// Unknown input must not turn an estimate into a measured budget.
	switch {
	case c.complete() && c.Quality == UsageComponents:
		if was && prev.complete() {
			old, next := prev.parts(), parts
			if prev.Gap || c.Gap {
				old, next = prev.balance(), c.balance()
			}
			s.total.Input += next.Input - old.Input
			s.total.Output += next.Output - old.Output
			s.total.Read += next.Read - old.Read
			s.total.Write += next.Write - old.Write
		} else if !was && (c.BaseTotal == s.level || c.BaseTotal == 0 && c.ResponseHash != 0) {
			s.total.Input += parts.Input
			s.total.Output += parts.Output
			s.total.Read += parts.Read
			s.total.Write += parts.Write
		} else {
			s.total = c.balance()
		}
		s.total.Cached = s.total.Cached || parts.Cached || sum.Cached
		s.total.Written = s.total.Written || parts.Written || sum.Written
	case current && sum.hasInput:
		s.total = sum
		was = s.level == c.Total
	default:
		if current && c.Total > s.level {
			s.markPending(c.Model)
		}
		return
	}
	s.total.Gross = s.total.Input + s.total.Output
	s.total.hasInput, s.total.hasOutput = true, true
	if !was {
		if s.pending && s.pendingModel != c.Model && c.BaseTotal != s.level {
			c.Model = "" // the measured advance spans multiple models
		}
		s.requests++
		s.level = c.Total
		if s.level >= s.ledger.Total {
			s.pending, s.pendingModel = false, ""
		}
	} else if prev.parts().miss() {
		s.misses--
	}
	if parts.miss() {
		s.misses++
	}
	if u == nil {
		return
	}
	if !was && s.total.Gross < before.Gross {
		// A balance rollback across models cannot be assigned a price.
		if len(u.ByModel) != 1 || u.ByModel[0].Model != c.Model {
			c.Model = ""
		}
		u.ByModel = nil
		before = codexTokens{}
	}
	u.ByModel.Add(model.ModelTokens{Model: c.Model, Input: s.total.uncached() - before.uncached(), Output: s.total.Output - before.Output,
		CacheRead: s.total.Read - before.Read, CacheWrite: s.total.Write - before.Write})
	u.Telemetry = s.total.telemetry(s.requests)
	u.Cache = s.total.cache(int(s.requests), s.misses)
}

func (c *codexCollector) startTurn(f *codexFile, a *model.Agent, turn, parent string, at time.Time) {
	c.flushAnswer(f, a)
	f.script = codexScriptCall{}
	f.turnEvents = true
	f.turn, f.answerTurn = turn, turn
	if turn != "" {
		c.turns[a.ID] = append(c.turns[a.ID], codexTurn{ID: turn, Parent: parent, At: at})
	}
	model.SetAgentStatus(a, model.Active, at)
}

// A completion or abort for another turn must not close the current
// question, clear the answer context or interrupt a pending message pair.
func (c *codexCollector) endTurn(f *codexFile, a *model.Agent, kind, turn string, at time.Time, failure object) {
	owner := f.identifyTurn(firstNonEmpty(turn, f.answerTurn))
	if kind == "turn_aborted" {
		f.owners.interrupt(a, owner, f.jsonl.offset)
	}
	// A native task can run without a new user message. Its matching end
	// still closes the task, even when its output has no prompt to claim.
	if !CodexCompatibleTurns(f.answerTurn, turn) || f.answerTurn == "" && owner != f.owners.current {
		return
	}
	c.flushAnswer(f, a)
	f.answerTurn = ""
	f.script = codexScriptCall{}
	aborted := kind == "turn_aborted"
	if !aborted && len(failure) > 0 {
		// A failed turn also ends with task_complete. The error is on
		// the payload, and last_agent_message is null (Codex 0.163).
		message := strings.TrimSpace(str(failure["message"]))
		if message == "" {
			message = "Codex 回合出错"
		}
		model.SetAgentStatus(a, model.Failed, at)
		if !at.Before(a.StatusAt) {
			applyFailure(a, classifyCodexError(failure["codex_error_info"], message, at))
		}
		a.Entries = model.AddEntry(a.Entries, model.Entry{Time: at, Role: "error", Text: message})
		f.owners.bind(a, &f.jsonl, owner)
	} else {
		model.SetAgentStatus(a, model.Done, at)
		if aborted && !at.Before(a.StatusAt) {
			a.Interrupted = true
		}
	}
	if c.answered[a.ID] || aborted && a.Ask != nil && !a.Ask.At.After(at) {
		a.Ask = nil
		delete(c.answered, a.ID)
	}
}

func newCodexCollector(root model.Agent) *codexCollector {
	return &codexCollector{agents: map[string]*model.Agent{root.ID: &root}, order: []string{root.ID}, tasks: map[string]*model.Task{}, calls: map[string]codexCall{}, aliases: map[string]string{}, assignments: map[string][]string{}, turns: map[string][]codexTurn{}, links: map[string]*codexAssignment{}, rootID: root.ID, files: map[string]*codexFile{}, answered: map[string]bool{}, launchCalls: map[string]taskCall{}, ephemeralCalls: map[string]ephemeralCall{}, execActs: newRecentMap(), cells: newRecentMap()}
}

// taskCall is a command that starts an external task, waiting for its
// output: the agent that ran it and the runner's CLI.
type taskCall struct{ parent, cli string }

// codexLeadingTypes mirrors leadingTypes(b, codexDescend) without allocating
// strings or slices: depth 0 "type" descends "payload" for response_item and
// event_msg; depth 1 "type" descends "item" for item_completed; depth 2 reads
// the item's "type". Returned slices alias b.
func codexLeadingTypes(b []byte) (t0, t1, t2 []byte) {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, nil, nil
	}
	i++
	depth := 0
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return t0, t1, t2
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return t0, t1, t2
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return t0, t1, t2
		}
		switch b[i] {
		case '"':
			value, next, ok := plainString(b, i)
			if !ok {
				return t0, t1, t2
			}
			if string(key) == "type" {
				switch depth {
				case 0:
					t0 = value
					if string(t0) != "response_item" && string(t0) != "event_msg" {
						return t0, t1, t2
					}
				case 1:
					t1 = value
					if string(t1) != "item_completed" {
						return t0, t1, t2
					}
				default:
					t2 = value
					return t0, t1, t2
				}
			}
			i = next
		case '{':
			switch depth {
			case 0:
				if len(t0) == 0 || (string(t0) != "response_item" && string(t0) != "event_msg") || string(key) != "payload" {
					return t0, t1, t2
				}
				depth = 1
				i++
			case 1:
				if len(t1) == 0 || string(t1) != "item_completed" || string(key) != "item" {
					return t0, t1, t2
				}
				depth = 2
				i++
			default:
				return t0, t1, t2
			}
		case '[':
			return t0, t1, t2
		default: // number, true, false or null
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return t0, t1, t2
			}
			i = j
		}
	}
}

// codexLeadingType returns the leading plain-string "type" field of a JSON
// object without allocating. ok is false when no leading plain "type" was seen.
func codexLeadingType(b []byte) ([]byte, bool) {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, false
	}
	i++
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return nil, false
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return nil, false
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return nil, false
		}
		switch b[i] {
		case '"':
			value, next, ok := plainString(b, i)
			if !ok {
				return nil, false
			}
			if string(key) == "type" {
				return value, true
			}
			i = next
		case '{', '[':
			return nil, false
		default:
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return nil, false
			}
			i = j
		}
	}
}

// codexRecordTypes reports from pre-classified leading types whether a record
// can change the collector.
func codexRecordTypes(t0, t1, t2 []byte) bool {
	switch string(t0) {
	case "", "session_meta", "turn_context", "token_usage_record":
		return true
	case "response_item":
		switch string(t1) {
		case "", "function_call", "function_call_output", "message", "agent_message", "custom_tool_call":
			return true
		}
	case "event_msg":
		switch string(t1) {
		case "", "task_started", "task_complete", "turn_aborted", "token_count", "thread_settings_applied":
			return true
		case "item_completed":
			switch string(t2) {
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

// codexRecord reports from a record's leading fields whether it can change the
// collector; tool output, reasoning and most command items are skipped undecoded.
func codexRecord(prefix []byte) bool {
	t0, t1, t2 := codexLeadingTypes(prefix)
	return codexRecordTypes(t0, t1, t2)
}

// A model can appear in the session header, the turn or the picker.
// token_count.info supplies a fallback when none of those named a model.
type codexModelFields struct {
	Model     string `json:"model"`
	ModelName string `json:"model_name"`
}

func (m codexModelFields) name() string {
	return firstNonEmpty(m.Model, m.ModelName)
}

func codexModelOf(o object) string {
	return codexModelFields{str(o["model"]), str(o["model_name"])}.name()
}

// codexCurrentModel reads the CLI's structured model metadata. A turn_context
// names the model at the start of a turn; thread_settings_applied reports a
// picker change immediately, before another turn_context or token_count exists.
func codexCurrentModel(o object) string {
	p := obj(o["payload"])
	switch str(o["type"]) {
	case "turn_context":
		return codexModelOf(p)
	case "event_msg":
		if str(p["type"]) == "thread_settings_applied" {
			return codexModelOf(obj(p["thread_settings"]))
		}
	}
	return ""
}

func codexCurrentEffort(o object) string {
	p := obj(o["payload"])
	var effort string
	switch str(o["type"]) {
	case "turn_context":
		effort = firstNonEmpty(
			str(p["effort"]),
			str(p["reasoning_effort"]),
			str(nested(p["collaboration_mode"], "settings", "reasoning_effort")),
		)
	case "event_msg":
		if str(p["type"]) == "thread_settings_applied" {
			ts := obj(p["thread_settings"])
			effort = firstNonEmpty(
				str(ts["effort"]),
				str(ts["reasoning_effort"]),
				str(nested(ts["collaboration_mode"], "settings", "reasoning_effort")),
			)
		}
	}
	return model.Clip(model.OneLine(effort), 40)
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
	// A /new or /resume can change the binding, never the launch home.
	// Older runs may have recorded it only in a rollout path.
	if home := firstNonEmpty(m.NativeHome, m.Profile.NativeHome); home != "" {
		return cleanCLIPath(home)
	}
	home := TranscriptHome("codex", m.Transcript)
	if home == "" && m.ID != "" {
		// The rollout itself may be the only record of the session ID.
		if b, err := ReadBinding(m.ID); err == nil {
			home = TranscriptHome("codex", b.Transcript)
		}
	}
	if home != "" {
		return home
	}
	home, _ = defaultNativeHome("codex", os.Getenv)
	return cleanCLIPath(home)
}

type codexTitleEntry struct {
	stamp TranscriptStamp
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
	return CodexThreadTitles(home)[id]
}

// CodexThreadTitles returns the immutable title index for this native home.
// An absent file clears titles. A failed read returns nil so the session
// library can keep the last good titles and retry on its next scan.
func CodexThreadTitles(home string) map[string]string {
	path := filepath.Join(home, "session_index.jsonl")
	codexTitleCache.Lock()
	cached := codexTitleCache.byPath[path]
	codexTitleCache.Unlock()

	f, info, err := OpenChangedTranscript(path, cached.stamp)
	if err != nil {
		invalidateCodexTitleCache(path)
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}
		}
		return nil
	}
	if f == nil {
		return cached.names
	}
	defer f.Close()
	stamp := StampTranscript(info)
	stable := stamp.Stable()
	names, err := codexThreadTitles(f)
	if err != nil {
		return nil
	}
	if stable {
		codexTitleCache.Lock()
		if len(codexTitleCache.byPath) >= 32 {
			clear(codexTitleCache.byPath)
		}
		codexTitleCache.byPath[path] = codexTitleEntry{stamp: stamp, names: names}
		codexTitleCache.Unlock()
	}
	return names
}

func codexThreadTitles(f *os.File) (map[string]string, error) {
	out := map[string]string{}
	type indexRow struct {
		ID         string `json:"id"`
		ThreadName string `json:"thread_name"`
	}
	// Keep just one line of the native index and accept a final row with
	// no newline, as the whole-file reader did.
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		if len(line) == 0 {
			return out, nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var row indexRow
		if err := json.Unmarshal(line, &row); err != nil {
			var te *json.UnmarshalTypeError
			if errors.As(err, &te) {
				var o map[string]any
				if json.Unmarshal(line, &o) == nil {
					if id := str(o["id"]); id != "" {
						out[id] = model.TitleLine(str(o["thread_name"]))
					}
				}
			}
			continue
		}
		if row.ID != "" {
			out[row.ID] = model.TitleLine(row.ThreadName)
		}
	}
}

func invalidateCodexTitleCache(paths ...string) {
	codexTitleCache.Lock()
	for _, p := range paths {
		if p != "" {
			delete(codexTitleCache.byPath, p)
		}
	}
	codexTitleCache.Unlock()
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
	if state.nativeFrozen && state.codex != nil {
		c := state.codex
		if root := c.agents[c.rootID]; root != nil {
			s.Source = root.Source
		}
		s.Title = c.title
		if m.ForkSourceID != "" {
			s.Created = m.Created
		} else if f := c.files[c.rootID]; f != nil && !f.created.IsZero() {
			s.Created = f.created
		}
		if f := c.files[c.rootID]; f != nil && f.rules != nil {
			r := *f.rules
			s.CodexRules = &r
		}
		s.Warnings = append(s.Warnings, c.warnings...)
		s.Observed = c.observed
		view := c.clone()
		view.finalize()
		s.Agents = view.snapshotAgents()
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
		return
	}
	b := BindExplicit(m)
	if b.Transcript == "" {
		if state.exitCutoff.IsZero() {
			var err error
			b, err = discoverCodexProcess(m)
			if err != nil {
				s.Warnings = append(s.Warnings, err.Error())
			}
		}
	} else if m.ID != "" && state.exitCutoff.IsZero() && time.Since(state.rebound) >= codexRebindEvery {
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
	s.Title = codexThreadTitle(RunSessionHomeFor(m, b), b.SessionID)
	c := state.codex
	if c == nil || c.rootID != b.SessionID || c.agents[c.rootID].Source != b.Transcript {
		if c != nil && state.keep {
			state.rebuild = true // rebound: the new session is read from its start elsewhere
			return
		}
		c = newCodexRun(m, s.Agents[0], b)
		c.index = &promptIndex{history: state.history}
	}
	c.before = state.exitCutoff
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
		c.before = state.exitCutoff
		c.index = &promptIndex{history: state.history}
		warnings, observed, _ = read()
	}
	c.title = s.Title
	c.warnings = slices.Clone(warnings)
	c.observed = observed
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
	s.Agents = view.snapshotAgents()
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
	home := RunSessionHomeFor(m, b)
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
					a.Source = codexFindTranscriptFallback(home, id)
				} else {
					if !fallbackListed {
						fallbackPaths, fallbackListed = codexFallbackTranscripts(home), true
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
	return &n
}

// codexRawJSON captures a JSON value without copying the underlying slice.
// Callers must never retain it past a single jsonlFile.readRecords visit.
type codexRawJSON []byte

func (r *codexRawJSON) UnmarshalJSON(b []byte) error {
	*r = b
	return nil
}

func codexTrimObject(raw codexRawJSON) ([]byte, bool) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || b[0] != '{' {
		return nil, false
	}
	return b, true
}

func codexNonEmptyObject(raw codexRawJSON) ([]byte, bool) {
	b, ok := codexTrimObject(raw)
	if !ok {
		return nil, false
	}
	i := skipSpace(b, 1)
	if i < len(b) && b[i] == '}' {
		return nil, false
	}
	return b, true
}

type codexThreadSpawnWire struct {
	ParentThreadID string `json:"parent_thread_id"`
	AgentPath      string `json:"agent_path"`
	AgentRole      string `json:"agent_role"`
}

type codexSessionMetaWire struct {
	codexModelFields
	ModelProvider               string               `json:"model_provider"`
	ID                          string               `json:"id"`
	CWD                         string               `json:"cwd"`
	ForkedFromID                string               `json:"forked_from_id"`
	ParentThreadID              string               `json:"parent_thread_id"`
	AgentPath                   string               `json:"agent_path"`
	SubagentHistoryStartOrdinal *float64             `json:"subagent_history_start_ordinal"`
	Source                      codexRawJSON         `json:"source"`
	Spawn                       codexThreadSpawnWire `json:"-"`
	HasSpawn                    bool                 `json:"-"`
}

// A positive lower bound excludes copied parent activity, including
// records without an ordinal (decoded as zero). The bound itself is local.
type codexHistoryStart float64

func (start codexHistoryStart) inherited(ordinal float64) bool {
	return start > 0 && ordinal < float64(start)
}

func (m *codexSessionMetaWire) historyStart() codexHistoryStart {
	if m.SubagentHistoryStartOrdinal == nil {
		return 0
	}
	return codexHistoryStart(*m.SubagentHistoryStartOrdinal)
}

func (m *codexSessionMetaWire) decodeSource() error {
	sb, ok := codexTrimObject(m.Source)
	if !ok {
		return nil
	}
	var src struct {
		Subagent codexRawJSON `json:"subagent"`
	}
	if err := json.Unmarshal(sb, &src); err != nil {
		return err
	}
	sub, ok := codexTrimObject(src.Subagent)
	if !ok {
		return nil
	}
	var sa struct {
		ThreadSpawn codexRawJSON `json:"thread_spawn"`
	}
	if err := json.Unmarshal(sub, &sa); err != nil {
		return err
	}
	ts, ok := codexTrimObject(sa.ThreadSpawn)
	if !ok {
		return nil
	}
	if err := json.Unmarshal(ts, &m.Spawn); err != nil {
		return err
	}
	m.HasSpawn = true
	return nil
}

func codexSessionMetaFromObject(p object) codexSessionMetaWire {
	meta := codexSessionMetaWire{
		codexModelFields: codexModelFields{Model: codexModelOf(p)},
		ModelProvider:    str(p["model_provider"]),
		ID:               str(p["id"]),
		CWD:              str(p["cwd"]),
		ForkedFromID:     str(p["forked_from_id"]),
		ParentThreadID:   str(p["parent_thread_id"]),
		AgentPath:        str(p["agent_path"]),
	}
	if start, ok := p["subagent_history_start_ordinal"].(float64); ok {
		meta.SubagentHistoryStartOrdinal = &start
	}
	if spawn := obj(nested(p["source"], "subagent", "thread_spawn")); spawn != nil {
		meta.HasSpawn = true
		meta.Spawn = codexThreadSpawnWire{
			ParentThreadID: str(spawn["parent_thread_id"]),
			AgentPath:      str(spawn["agent_path"]),
			AgentRole:      str(spawn["agent_role"]),
		}
	}
	return meta
}

type codexMetaCacheEntry struct {
	stamp TranscriptStamp
	meta  codexSessionMetaWire
}

var (
	codexMetaReaderPool = sync.Pool{
		New: func() any { return bufio.NewReaderSize(nil, 16*1024) },
	}
	codexMetaCache = struct {
		mu      sync.Mutex
		entries map[string]codexMetaCacheEntry
	}{}
)

func readCodexMetaWire(path string) (codexSessionMetaWire, error) {
	codexMetaCache.mu.Lock()
	cached := codexMetaCache.entries[path]
	codexMetaCache.mu.Unlock()
	f, info, err := OpenChangedTranscript(path, cached.stamp)
	if err != nil {
		return codexSessionMetaWire{}, err
	}
	if f == nil {
		return cached.meta, nil
	}
	defer f.Close()
	stamp := StampTranscript(info)
	stable := stamp.Stable()
	r := codexMetaReaderPool.Get().(*bufio.Reader)
	r.Reset(f)
	line, err := r.ReadBytes('\n')
	r.Reset(nil)
	codexMetaReaderPool.Put(r)
	if err != nil && len(line) == 0 {
		return codexSessionMetaWire{}, err
	}
	meta, parseErr := parseCodexMetaLine(line)
	if parseErr == nil && stable {
		codexMetaCache.mu.Lock()
		if codexMetaCache.entries == nil {
			codexMetaCache.entries = map[string]codexMetaCacheEntry{}
		}
		if len(codexMetaCache.entries) >= 4096 {
			clear(codexMetaCache.entries)
		}
		codexMetaCache.entries[path] = codexMetaCacheEntry{
			stamp: stamp,
			meta:  meta,
		}
		codexMetaCache.mu.Unlock()
	}
	return meta, parseErr
}

func parseCodexMetaLine(line []byte) (codexSessionMetaWire, error) {
	var env struct {
		Type    string       `json:"type"`
		Payload codexRawJSON `json:"payload"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) {
			return codexSessionMetaWire{}, err
		}
		var raw object
		if err := json.Unmarshal(line, &raw); err != nil {
			return codexSessionMetaWire{}, err
		}
		if str(raw["type"]) != "session_meta" {
			return codexSessionMetaWire{}, fmt.Errorf("missing session_meta")
		}
		return codexSessionMetaFromObject(obj(raw["payload"])), nil
	}
	if env.Type != "session_meta" {
		return codexSessionMetaWire{}, fmt.Errorf("missing session_meta")
	}
	var meta codexSessionMetaWire
	if pb, ok := codexTrimObject(env.Payload); ok {
		if err := json.Unmarshal(pb, &meta); err != nil {
			var typeErr *json.UnmarshalTypeError
			if !errors.As(err, &typeErr) {
				return codexSessionMetaWire{}, err
			}
			var raw object
			if err := json.Unmarshal(pb, &raw); err != nil {
				return codexSessionMetaWire{}, err
			}
			return codexSessionMetaFromObject(raw), nil
		}
		if err := meta.decodeSource(); err != nil {
			var typeErr *json.UnmarshalTypeError
			if !errors.As(err, &typeErr) {
				return codexSessionMetaWire{}, err
			}
			var raw object
			if err := json.Unmarshal(pb, &raw); err != nil {
				return codexSessionMetaWire{}, err
			}
			return codexSessionMetaFromObject(raw), nil
		}
		meta.Source = nil
	}
	return meta, nil
}

func codexMetaID(path string) string {
	meta, err := readCodexMetaWire(path)
	if err != nil {
		return ""
	}
	return meta.ID
}

// A thread_spawn is a child even when its parent ID was omitted. Use the
// same evidence for a live descriptor, a resumed CLI and a saved fork.
func readCodexRoot(path string) (codexSessionMetaWire, bool) {
	meta, err := readCodexMetaWire(path)
	return meta, err == nil && manualSessionID(meta.ID) && meta.ParentThreadID == "" && !meta.HasSpawn
}

// CodexRootBinding verifies a saved rollout in its native home. A missing
// path binding can be recovered by ID only when the recorded cwd agrees
// with the launch. Older rollouts may omit cwd.
func CodexRootBinding(home, cwd string, b Binding) Binding {
	path := SessionDir(b.Transcript)
	if !SameSessionDir(home, manualCodexHome(path)) {
		return Binding{}
	}
	meta, ok := readCodexRoot(path)
	if !ok || b.SessionID != "" && b.SessionID != meta.ID ||
		cwd != "" && meta.CWD != "" && !SameSessionDir(meta.CWD, cwd) {
		return Binding{}
	}
	return Binding{SessionID: meta.ID, Transcript: path}
}

func readCodexMeta(path string) (object, error) {
	meta, err := readCodexMetaWire(path)
	if err != nil {
		return nil, err
	}
	out := object{}
	if meta.ID != "" {
		out["id"] = meta.ID
	}
	if meta.CWD != "" {
		out["cwd"] = meta.CWD
	}
	if meta.ForkedFromID != "" {
		out["forked_from_id"] = meta.ForkedFromID
	}
	if meta.ParentThreadID != "" {
		out["parent_thread_id"] = meta.ParentThreadID
	}
	if meta.AgentPath != "" {
		out["agent_path"] = meta.AgentPath
	}
	if meta.SubagentHistoryStartOrdinal != nil {
		out["subagent_history_start_ordinal"] = *meta.SubagentHistoryStartOrdinal
	}
	if meta.HasSpawn {
		spawn := object{}
		if meta.Spawn.ParentThreadID != "" {
			spawn["parent_thread_id"] = meta.Spawn.ParentThreadID
		}
		if meta.Spawn.AgentPath != "" {
			spawn["agent_path"] = meta.Spawn.AgentPath
		}
		if meta.Spawn.AgentRole != "" {
			spawn["agent_role"] = meta.Spawn.AgentRole
		}
		if len(spawn) > 0 {
			out["source"] = object{"subagent": object{"thread_spawn": spawn}}
		}
	}
	return out, nil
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

type codexSubdirCacheEntry struct {
	checkedAt time.Time
	modNano   int64
	entries   []string
}

var codexFallbackDirCache = struct {
	mu   sync.Mutex
	dirs map[string]codexSubdirCacheEntry
}{}

func codexCachedSubdirs(dir string, now time.Time) []string {
	codexFallbackDirCache.mu.Lock()
	if codexFallbackDirCache.dirs != nil {
		if ent, ok := codexFallbackDirCache.dirs[dir]; ok && now.Sub(ent.checkedAt) < 2*time.Second {
			res := ent.entries
			codexFallbackDirCache.mu.Unlock()
			return res
		}
	}
	codexFallbackDirCache.mu.Unlock()

	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil
	}
	fresh := now.Sub(info.ModTime()) <= 5*time.Second
	modNano := info.ModTime().UnixNano()
	if !fresh {
		codexFallbackDirCache.mu.Lock()
		if codexFallbackDirCache.dirs != nil {
			if ent, ok := codexFallbackDirCache.dirs[dir]; ok && ent.modNano == modNano {
				ent.checkedAt = now
				codexFallbackDirCache.dirs[dir] = ent
				res := ent.entries
				codexFallbackDirCache.mu.Unlock()
				return res
			}
		}
		codexFallbackDirCache.mu.Unlock()
	}

	raw, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(raw))
	for _, e := range raw {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if !fresh {
		codexFallbackDirCache.mu.Lock()
		if codexFallbackDirCache.dirs == nil {
			codexFallbackDirCache.dirs = map[string]codexSubdirCacheEntry{}
		}
		if len(codexFallbackDirCache.dirs) >= 4096 {
			clear(codexFallbackDirCache.dirs)
		}
		codexFallbackDirCache.dirs[dir] = codexSubdirCacheEntry{checkedAt: now, modNano: modNano, entries: names}
		codexFallbackDirCache.mu.Unlock()
	}
	return names
}

func codexCachedJSONLFiles(dir string, now time.Time) []string {
	codexFallbackDirCache.mu.Lock()
	key := "jsonl:" + dir
	if codexFallbackDirCache.dirs != nil {
		if ent, ok := codexFallbackDirCache.dirs[key]; ok && now.Sub(ent.checkedAt) < 2*time.Second {
			res := ent.entries
			codexFallbackDirCache.mu.Unlock()
			return res
		}
	}
	codexFallbackDirCache.mu.Unlock()

	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil
	}
	fresh := now.Sub(info.ModTime()) <= 5*time.Second
	modNano := info.ModTime().UnixNano()
	if !fresh {
		codexFallbackDirCache.mu.Lock()
		if codexFallbackDirCache.dirs != nil {
			if ent, ok := codexFallbackDirCache.dirs[key]; ok && ent.modNano == modNano {
				ent.checkedAt = now
				codexFallbackDirCache.dirs[key] = ent
				res := ent.entries
				codexFallbackDirCache.mu.Unlock()
				return res
			}
		}
		codexFallbackDirCache.mu.Unlock()
	}

	raw, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	files := make([]string, 0, len(raw))
	for _, e := range raw {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	if !fresh {
		codexFallbackDirCache.mu.Lock()
		if codexFallbackDirCache.dirs == nil {
			codexFallbackDirCache.dirs = map[string]codexSubdirCacheEntry{}
		}
		if len(codexFallbackDirCache.dirs) >= 4096 {
			clear(codexFallbackDirCache.dirs)
		}
		codexFallbackDirCache.dirs[key] = codexSubdirCacheEntry{checkedAt: now, modNano: modNano, entries: files}
		codexFallbackDirCache.mu.Unlock()
	}
	return files
}

func codexFindTranscriptFallback(home, id string) string {
	if id == "" || strings.ContainsAny(id, `/\`) {
		return ""
	}
	hasGlobMeta := strings.ContainsAny(id, `[*?\`)
	suffix := id + ".jsonl"
	all := codexFallbackTranscripts(home)
	if hasGlobMeta {
		return findCodexTranscript(all, id)
	}
	var matches []string
	for _, p := range all {
		if strings.HasSuffix(filepath.Base(p), suffix) {
			matches = append(matches, p)
		}
	}
	return findCodexTranscript(matches, id)
}

func codexFallbackTranscripts(home string) []string {
	now := time.Now()
	var paths []string
	sessionsRoot := filepath.Join(home, "sessions")
	for _, y := range codexCachedSubdirs(sessionsRoot, now) {
		yDir := filepath.Join(sessionsRoot, y)
		for _, m := range codexCachedSubdirs(yDir, now) {
			mDir := filepath.Join(yDir, m)
			for _, d := range codexCachedSubdirs(mDir, now) {
				paths = append(paths, codexCachedJSONLFiles(filepath.Join(mDir, d), now)...)
			}
		}
	}
	paths = append(paths, codexCachedJSONLFiles(filepath.Join(home, "archived_sessions"), now)...)
	return paths
}

// codexTranscripts lists candidate transcript paths in lookup order: next to
// the root transcript, then all sessions, then archived sessions.
func codexTranscripts(home, rootPath string) []string {
	now := time.Now()
	paths := append([]string(nil), codexCachedJSONLFiles(filepath.Dir(rootPath), now)...)
	paths = append(paths, codexFallbackTranscripts(home)...)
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

type codexMetadata struct {
	CompactionOutput bool `json:"compaction_output"`
}

type codexWireRecord struct {
	Type      string        `json:"type"`
	Timestamp string        `json:"timestamp"`
	Ordinal   float64       `json:"ordinal"`
	Payload   codexRawJSON  `json:"payload"`
	Metadata  codexMetadata `json:"metadata"`
}

// CodexUserMessage holds the user-authored blocks after separating
// injected context, image framing and native replies to async questions.
type CodexUserMessage struct {
	Raw      string // filtered input before unwrapping pasted logs
	Text     string // visible content, including quoted native markup
	hasImage bool
	replies  []codexQuestionReply
}

// IsPrompt includes image-only turns and excludes injected context and
// standalone replies to an async question.
func (m CodexUserMessage) IsPrompt() bool {
	return m.Text != "" || m.hasImage
}

func codexUserBlocks(n int, blockType, blockText func(int) string) CodexUserMessage {
	var m CodexUserMessage
	var hasImage, injected bool
	var fence markdownFence
	parts := make([]string, 0, 2)
	for i := range n {
		switch blockType(i) {
		case "image", "input_image", "local_image":
			hasImage = true
		case "input_text", "output_text", "text", "Text":
			text := blockText(i)
			trimmed := strings.TrimSpace(text)
			if trimmed == "" || IsCodexImageFramingBlock(i, n, blockType, blockText) {
				continue
			}
			// Only native blocks outside Markdown code can affect the turn.
			if fence.marker == 0 && !markdownIndentedCode(text) &&
				(isHarnessInjectedUserText(trimmed) || strings.HasPrefix(trimmed, "<permissions instructions>")) {
				if !strings.HasPrefix(trimmed, codexQuestionReplyOpen) || m.addQuestionReplies(trimmed) {
					injected = true
					continue
				}
			}
			parts = append(parts, text)
			if i+1 < n {
				fence.scan(text)
			}
		}
	}
	m.Raw = strings.Join(parts, "\n")
	m.Text = UnwrapPastedContent(m.Raw)
	// A standalone image is a prompt. Images accompanying only injected
	// context stay hidden, including when a paste wrapper is empty.
	m.hasImage = hasImage && (!injected || m.Text != "")
	return m
}

// CodexUserChunks classifies the blocks of a typed user message.
func CodexUserChunks(chunks []TextBlock) CodexUserMessage {
	return codexUserBlocks(len(chunks),
		func(i int) string { return chunks[i].Type },
		func(i int) string { return chunks[i].Text })
}

// CodexUserContent handles decoded native arrays and legacy strings.
func CodexUserContent(value any) CodexUserMessage {
	if text, ok := value.(string); ok {
		return CodexUserChunks([]TextBlock{{Type: "text", Text: text}})
	}
	content := arr(value)
	return codexUserBlocks(len(content),
		func(i int) string { return str(obj(content[i])["type"]) },
		func(i int) string { return str(obj(content[i])["text"]) })
}

func (c *codexCollector) applyUserMessage(f *codexFile, a *model.Agent, messageID, turn string, at time.Time, m CodexUserMessage) {
	prompt := m.IsPrompt()
	if !prompt && len(m.replies) == 0 {
		return
	}
	if prompt {
		c.flushAnswer(f, a)
	}
	if f.replayed("user", messageID) {
		return
	}
	for _, reply := range m.replies {
		if reply.matches(a.Ask, at) {
			a.Ask = nil
			delete(c.answered, a.ID)
			break
		}
	}
	if !prompt {
		return
	}
	model.SetAgentStatus(a, model.Active, at)
	entry := model.Entry{Time: at, Role: "user", Text: m.Text, NativeID: messageID}
	a.UserTurns = model.AddUserTurn(a.UserTurns, entry)
	// The text rail omits image-only prompts. Keep their real boundary in
	// the live conversation without retaining image data or indexing a label.
	entry.UnindexedPrompt = messageID == "" || m.Text == ""
	if m.Text == "" && f.jsonl.offset > 0 {
		entry.Text = "[图片]"
	}
	a.Entries = model.AddEntry(a.Entries, entry)
	if f.jsonl.offset > 0 {
		f.promptTurn = firstNonEmpty(turn, f.answerTurn)
		f.owners.start(a, entry)
		f.owners.link(f.promptTurn, f.owners.current)
		f.owners.bind(a, &f.jsonl, f.owners.current)
	}
	if a.ID == c.rootID && a.Task == "" {
		a.Task = promptTitle(m.Raw)
	}
	if a.Ask != nil && !at.Before(a.Ask.At) {
		// A message may steer the running turn rather than answer. Once
		// the turn it joins ends, the question is behind the user.
		c.answered[a.ID] = true
	}
}

// Progress and the answer can share a native ID. Each owns its own
// replay decision, so only the answer supplies the record used for copy.
func (f *codexFile) replayed(kind, id string) bool {
	if id == "" {
		return false
	}
	key := kind + "\x00" + id
	if f.seen[key] {
		return true
	}
	f.seen[key] = true
	return false
}

// CodexAnswer is one side of a possible response_item / AgentMessage
// double write. Pair only adjacent candidates, never two distinct IDs or
// two messages from the same source, even if the user repeated a question.
type CodexAnswer struct {
	Source, ID, TurnID, Text string
	hash                     string
}

func codexAnswer(source, id, turn, phase, text string) CodexAnswer {
	switch phase {
	case "", "final_answer", "final":
		return CodexAnswer{Source: source, ID: id, TurnID: turn, Text: text}
	}
	return CodexAnswer{}
}

// Compact keeps full-text equality available without retaining an unclipped
// transcript body in a page or in every file matched by a search.
func (a CodexAnswer) Compact() CodexAnswer {
	if len(a.Text) > sha256.Size {
		a.hash, a.Text = answerTextHash(a.Text), ""
	}
	return a
}

func (a CodexAnswer) PairsWith(b CodexAnswer) bool {
	if a.Source == "" || b.Source == "" || a.Source == b.Source {
		return false
	}
	if a.ID != "" && b.ID != "" && a.ID != b.ID {
		return false
	}
	if a.ID == "" && b.ID == "" || !CodexCompatibleTurns(a.TurnID, b.TurnID) {
		return false
	}
	if b.hash != "" {
		if a.hash != "" {
			return a.hash == b.hash
		}
		return matchesAnswerText(b.Text, b.hash, a.Text)
	}
	return matchesAnswerText(a.Text, a.hash, b.Text)
}

// CodexCompatibleTurns rejects conflicting native contexts. Older messages
// may omit the turn ID on one or both records.
func CodexCompatibleTurns(a, b string) bool {
	return a == "" || b == "" || a == b
}

// Two long answers can have identical previews. Retain a digest only when
// the displayed text differs from the original.
func answerTextHash(text string) string {
	hash := sha256.Sum256([]byte(text))
	return string(hash[:])
}

func matchesAnswerText(display, hash, text string) bool {
	if hash != "" {
		return hash == answerTextHash(text)
	}
	return display == text
}

// CodexAnswerBoundary separates messages at tool and task transitions.
func CodexAnswerBoundary(kind string) bool {
	switch kind {
	case "task_started", "task_complete", "turn_aborted", "function_call", "custom_tool_call", "CommandExecution", "FileChange", "ContextCompaction":
		return true
	}
	return false
}

// CodexEventKind lets navigation recognize completed tool steps without
// decoding their output. An unknown prefix needs the full record decoder.
func CodexEventKind(prefix []byte) string {
	_, kind, item := codexLeadingTypes(prefix)
	if string(kind) == "item_completed" {
		return string(item)
	}
	return string(kind)
}

func (c *codexCollector) answerBoundary(f *codexFile, a *model.Agent, kind string) {
	if f.pendingAnswer.Source != "" && CodexAnswerBoundary(kind) {
		c.flushAnswer(f, a)
	}
}

// An anonymous record can be the first half of a replay. Keep it out of
// the persistent entry window and completion state until the next boundary.
// An observer at EOF still sees the complete standalone answer.
type codexPendingAnswer struct {
	CodexAnswer
	anonymous     *model.Entry
	final, replay bool
}

func (c *codexCollector) agentSnapshot(id string, f *codexFile) model.Agent {
	a := c.agents[id].Clone()
	if f != nil && f.pendingAnswer.anonymous != nil {
		p := f.pendingAnswer
		a.Entries = model.AddEntry(a.Entries, *p.anonymous)
		if p.final && p.anonymous.Owner == f.owners.current {
			c.showAnswerFinal(f, &a, p.anonymous.Time)
		}
	}
	return a
}

func (c *codexCollector) snapshotAgents() []model.Agent {
	agents := make([]model.Agent, 0, len(c.order))
	for _, id := range c.order {
		a := c.agentSnapshot(id, c.files[id])
		if a.Name == "" {
			a.Name = model.Clip(id, 12)
		}
		agents = append(agents, a)
	}
	return agents
}

func (c *codexCollector) flushAnswer(f *codexFile, a *model.Agent) {
	prev := f.pendingAnswer
	f.pendingAnswer = codexPendingAnswer{}
	if prev.anonymous != nil {
		a.Entries = model.AddEntry(a.Entries, *prev.anonymous)
		if x := f.owners.index; x != nil && prev.anonymous.Owner != nil {
			if h := x.history[prev.anonymous.Owner.ID]; h != nil {
				h.RetainTurn([]model.Entry{*prev.anonymous}, nil)
			}
		}
		if prev.final && prev.anonymous.Owner == f.owners.current {
			c.commitAnswerFinal(f, a, prev.anonymous.Time)
		}
	}
}

// With native turn events, only task_complete or turn_aborted ends a turn.
func (c *codexCollector) showAnswerFinal(f *codexFile, a *model.Agent, at time.Time) {
	if !f.turnEvents {
		model.SetAgentStatus(a, model.Done, at)
	}
	if c.answered[a.ID] {
		a.Ask = nil
	}
}

func (c *codexCollector) commitAnswerFinal(f *codexFile, a *model.Agent, at time.Time) {
	c.showAnswerFinal(f, a, at)
	delete(c.answered, a.ID)
}

func visibleCodexText(text string) bool {
	return strings.TrimSpace(model.Clean(text)) != ""
}

func (c *codexCollector) applyAgentMessage(f *codexFile, a *model.Agent, entry model.Entry, phase, turn, source string) {
	// Encrypted or empty representations cannot own a replay ID or be
	// promoted when a visible final arrives with the same ID.
	if !visibleCodexText(entry.Text) {
		return
	}
	entry.Commentary = phase == "commentary"
	final := entry.Role == "assistant" && (phase == "final_answer" || phase == "final")
	kind := entry.Role
	if entry.Commentary {
		kind = "commentary"
	}
	replay := f.replayed(kind, entry.NativeID)
	turn = firstNonEmpty(turn, f.answerTurn)
	owner := f.owner(turn)
	if f.jsonl.offset > 0 {
		defer f.owners.bind(a, &f.jsonl, owner)
	}
	var msg CodexAnswer
	if f.jsonl.offset > 0 && entry.Role == "assistant" {
		msg = codexAnswer(source, entry.NativeID, turn, phase, entry.Text)
	}
	if prev := f.pendingAnswer; prev.PairsWith(msg) {
		// Use the named record's identity and replay decision. Either side
		// may supply the final phase missing from a legacy message.
		f.pendingAnswer = codexPendingAnswer{}
		if prev.ID != "" {
			if prev.replay {
				return
			}
			last := &a.Entries[len(a.Entries)-1]
			if prev.TurnID == "" && turn != "" {
				record := last.AnswerRecord()
				record.TurnID = turn
				last.SetAnswerRecord(record)
			}
			if final && !prev.final {
				last.NativeFinalAnswer = true
				if owner == f.owners.current {
					c.commitAnswerFinal(f, a, entry.Time)
				}
			}
			if x := f.owners.index; x != nil && last.Owner != nil {
				if h := x.history[last.Owner.ID]; h != nil {
					h.Entries[len(h.Entries)-1] = *last
				}
			}
			return
		}
		turn = firstNonEmpty(turn, prev.TurnID)
		final = final || prev.final
	} else {
		c.flushAnswer(f, a)
		f.pendingAnswer = codexPendingAnswer{CodexAnswer: msg, final: final, replay: replay}
	}
	if replay {
		return
	}
	entry.NativeFinalAnswer = final
	var added *model.Entry
	if entry.NativeID == "" && msg.Source != "" {
		added = &model.AddEntry(nil, entry)[0]
		added.Owner, added.NativeOrder = owner, f.owners.order+1
		f.pendingAnswer.anonymous = added
	} else {
		a.Entries = model.AddEntry(a.Entries, entry)
		added = &a.Entries[len(a.Entries)-1]
		if final && owner == f.owners.current {
			c.commitAnswerFinal(f, a, entry.Time)
		}
	}
	if entry.Role == "assistant" && !entry.Commentary && f.jsonl.offset > 0 {
		r := model.AnswerRecord{Start: f.jsonl.recordStart, End: f.jsonl.offset, TurnID: turn}
		if added.Text != entry.Text {
			r.TextHash = answerTextHash(entry.Text)
			f.pendingAnswer.Text, f.pendingAnswer.hash = "", r.TextHash
		}
		added.SetAnswerRecord(r)
	}
}

func codexCallResultObject(output any) object {
	var b []byte
	switch out := output.(type) {
	case codexRawJSON:
		b = bytes.TrimSpace(out)
		if len(b) > 0 && b[0] == '"' {
			var s string
			if json.Unmarshal(b, &s) != nil {
				return nil
			}
			b = []byte(s)
		}
	case string:
		b = []byte(out)
	default:
		return obj(output)
	}
	var result object
	if len(b) == 0 || json.Unmarshal(b, &result) != nil {
		return nil
	}
	return result
}

type codexLazyOutput struct {
	raw     codexRawJSON
	strDone bool
	strVal  string
	txtDone bool
	txtVal  string
}

func (o *codexLazyOutput) str() string {
	if o.strDone {
		return o.strVal
	}
	o.strDone = true
	b := bytes.TrimSpace(o.raw)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if json.Unmarshal(b, &s) == nil {
			o.strVal = s
		}
	}
	return o.strVal
}

func (o *codexLazyOutput) contentText() string {
	if o.txtDone {
		return o.txtVal
	}
	o.txtDone = true
	b := bytes.TrimSpace(o.raw)
	if len(b) > 0 && b[0] == '[' {
		var chunks []TextBlock
		if json.Unmarshal(b, &chunks) == nil {
			o.txtVal = BlockText(chunks)
		} else {
			var raw any
			if json.Unmarshal(b, &raw) == nil {
				o.txtVal = contentText(raw)
			}
		}
	}
	return o.txtVal
}

func (o *codexLazyOutput) combined() string {
	return o.str() + "\n" + o.contentText()
}

func (o *codexLazyOutput) commandResult() (bool, string) {
	if _, ok := codexTrimObject(o.raw); ok {
		return codexCommandOutput(codexCallResultObject(o.raw))
	}
	return codexCommandResult(o.combined())
}

type codexDurationWire struct {
	Secs  *float64 `json:"secs"`
	Nanos *float64 `json:"nanos"`
}

func codexDecodeCommand(raw codexRawJSON) (script, cmdText string, err error) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return "", "", nil
	}
	switch b[0] {
	case '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return "", "", err
		}
		return codexScript(s), s, nil
	case '[':
		var parts []string
		if err := json.Unmarshal(b, &parts); err != nil {
			return "", "", err
		}
		var text string
		if len(parts) == 3 && (parts[1] == "-lc" || parts[1] == "-c") {
			text = parts[2]
		} else {
			text = strings.Join(parts, " ")
		}
		return text, text, nil
	default:
		return "", "", nil
	}
}

// codexRawOutputSilent mirrors commandSilent(item) on a raw JSON value without
// allocating: absent key -> false, null/non-string -> true, empty or
// whitespace-only JSON string (including \n, \r, \t, \f and \uXXXX space
// escapes) -> true, any non-blank string -> false in O(1).
func codexRawOutputSilent(raw codexRawJSON) bool {
	if len(raw) == 0 {
		return false
	}
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return false
	}
	if b[0] != '"' {
		return true
	}
	if len(b) < 2 || b[len(b)-1] != '"' {
		return false
	}
	inner := b[1 : len(b)-1]
	for i := 0; i < len(inner); {
		c := inner[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f':
			i++
		case c == '\\':
			if i+1 >= len(inner) {
				return false
			}
			switch inner[i+1] {
			case 'n', 'r', 't', 'f':
				i += 2
			case 'u':
				if i+6 > len(inner) {
					return false
				}
				v, ok := codexHex4(inner[i+2 : i+6])
				if !ok || !unicode.IsSpace(rune(v)) {
					return false
				}
				i += 6
			default:
				return false
			}
		case c >= 0x80:
			r, size := utf8.DecodeRune(inner[i:])
			if !unicode.IsSpace(r) {
				return false
			}
			i += size
		default:
			return false
		}
	}
	return true
}

func codexHex4(b []byte) (uint16, bool) {
	var v uint16
	for i := 0; i < 4; i++ {
		var d byte
		switch c := b[i]; {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, false
		}
		v = v<<4 | uint16(d)
	}
	return v, true
}

func codexWhen(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func codexPayloadType(pb []byte) (string, error) {
	if pt, ok := codexLeadingType(pb); ok {
		return string(pt), nil
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(pb, &head); err != nil {
		return "", err
	}
	return head.Type, nil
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
			f.owners.index = c.index
		}
		c.files[id] = f
	}
	if f.pastCutoff {
		return f.jsonl.err()
	}
	f.jsonl.ctx, f.jsonl.reader = c.readContext, c.readSource
	defer func() {
		f.jsonl.ctx = nil
		if f.spend.ledger != nil {
			f.spend.ledger.compact()
		}
	}()
	// Tool output is skipped undecoded, except while a command that starts an
	// external task waits for the output naming it.
	keep := func(prefix []byte) bool {
		t0, t1, t2 := codexLeadingTypes(prefix)
		if codexRecordTypes(t0, t1, t2) {
			return true
		}
		if string(t0) != "response_item" || string(t1) != "custom_tool_call_output" {
			return false
		}
		// A script still running (FT94-02) says so at the start of its output.
		return len(c.launchCalls) > 0 || f.script.silent() || codexNeedsScriptOutput(c.agents[id], f.script) || bytes.Contains(prefix[:min(len(prefix), 1024)], scriptRunning)
	}
	fallback := func(line []byte) error {
		if f.jsonl.trim != nil {
			line = f.jsonl.trim(line)
		}
		var record object
		if err := json.Unmarshal(line, &record); err != nil {
			return err
		}
		if err := c.checkCutoff(f, when(record["timestamp"])); err != nil {
			return err
		}
		c.apply(f, id, record)
		return f.spend.err
	}
	return f.jsonl.readRecords(keep, func(line []byte) error {
		if err := c.codexApplyWire(f, id, line); err != nil {
			var typeErr *json.UnmarshalTypeError
			if errors.As(err, &typeErr) {
				return fallback(line)
			}
			return err
		}
		return nil
	})
}

func newCodexFile(path, id string) (*codexFile, error) {
	meta, err := readCodexMetaWire(path)
	if err != nil {
		return nil, err
	}
	if meta.ID != id {
		return nil, fmt.Errorf("记录所属线程与该 Agent 不符")
	}
	return &codexFile{jsonl: jsonlFile{path: path, trim: trimCodexCommand}, seen: map[string]bool{}, startOrdinal: meta.historyStart()}, nil
}

// codexApplyWire is the typed fast path for codexCollector.parse. Every
// json.Unmarshal for a record runs before mutating non-idempotent state so a
// *json.UnmarshalTypeError can fall back to c.apply cleanly.
func (c *codexCollector) codexApplyWire(f *codexFile, id string, line []byte) error {
	line = trimCodexCommand(line)
	var env codexWireRecord
	if err := json.Unmarshal(line, &env); err != nil {
		return err
	}
	a := c.agents[id]
	at := codexWhen(env.Timestamp)
	if err := c.checkCutoff(f, at); err != nil {
		return err
	}
	if id == c.rootID && !at.IsZero() && (c.rootAfter.IsZero() || !at.Before(c.rootAfter)) && (f.created.IsZero() || at.Before(f.created)) {
		f.created = at
	}
	pb, hasPayload := codexTrimObject(env.Payload)
	inherited := f.startOrdinal.inherited(env.Ordinal)

	switch env.Type {
	case "turn_context":
		if hasPayload && !inherited {
			var tc struct {
				codexModelFields
				TurnID            string `json:"turn_id"`
				Effort            string `json:"effort"`
				ReasoningEffort   string `json:"reasoning_effort"`
				CollaborationMode *struct {
					Settings *struct {
						ReasoningEffort string `json:"reasoning_effort"`
					} `json:"settings"`
				} `json:"collaboration_mode"`
			}
			if err := json.Unmarshal(pb, &tc); err != nil {
				return err
			}
			if tc.TurnID != "" {
				f.answerTurn = tc.TurnID
				f.identifyTurn(tc.TurnID)
			}
			f.spend.setModel(&a.Usage, tc.name())
			collabEffort := ""
			if tc.CollaborationMode != nil && tc.CollaborationMode.Settings != nil {
				collabEffort = tc.CollaborationMode.Settings.ReasoningEffort
			}
			if effort := model.Clip(model.OneLine(firstNonEmpty(tc.Effort, tc.ReasoningEffort, collabEffort)), 40); effort != "" {
				a.Effort = effort
			}
		}
		return nil
	case "session_meta":
		if f.metadataSeen {
			return nil
		}
		var meta struct {
			codexSessionMetaWire
			codexModelFields
		}
		if hasPayload {
			if err := json.Unmarshal(pb, &meta); err != nil {
				return err
			}
			if err := meta.decodeSource(); err != nil {
				return err
			}
		}
		f.metadataSeen = true
		if meta.ID != id {
			return nil
		}
		f.spend.setModel(&a.Usage, meta.name())
		parent := meta.ParentThreadID
		if parent == "" {
			parent = meta.Spawn.ParentThreadID
		}
		if id != c.rootID && parent != "" {
			a.ParentID = parent
		}
		alias := meta.AgentPath
		if alias == "" {
			alias = meta.Spawn.AgentPath
		}
		if alias != "" {
			c.aliases[alias] = id
			if id != c.rootID {
				a.Name = filepath.Base(alias)
			}
		}
		if meta.Spawn.AgentRole != "" {
			a.Kind = meta.Spawn.AgentRole
		}
		return nil
	case "event_msg":
		if hasPayload && !inherited {
			pt, err := codexPayloadType(pb)
			if err != nil {
				return err
			}
			if pt == "thread_settings_applied" {
				var ts struct {
					ThreadSettings codexRawJSON `json:"thread_settings"`
				}
				if err := json.Unmarshal(pb, &ts); err != nil {
					return err
				}
				if tsb, ok := codexTrimObject(ts.ThreadSettings); ok {
					var settings struct {
						codexModelFields
						Effort            string `json:"effort"`
						ReasoningEffort   string `json:"reasoning_effort"`
						CollaborationMode *struct {
							Settings *struct {
								ReasoningEffort string `json:"reasoning_effort"`
							} `json:"settings"`
						} `json:"collaboration_mode"`
					}
					if err := json.Unmarshal(tsb, &settings); err != nil {
						return err
					}
					f.spend.setModel(&a.Usage, settings.name())
					collabEffort := ""
					if settings.CollaborationMode != nil && settings.CollaborationMode.Settings != nil {
						collabEffort = settings.CollaborationMode.Settings.ReasoningEffort
					}
					if effort := model.Clip(model.OneLine(firstNonEmpty(settings.Effort, settings.ReasoningEffort, collabEffort)), 40); effort != "" {
						a.Effort = effort
					}
				}
				return nil
			}
		}
	}

	// Apply startOrdinal and rootAfter cuts before decoding Payload; on cut
	// records only inspect response_item user messages carrying AGENTS.md rules.
	if inherited || id == c.rootID && !c.rootAfter.IsZero() && (at.IsZero() || at.Before(c.rootAfter)) {
		if env.Type == "response_item" && !env.Metadata.CompactionOutput && hasPayload && bytes.Contains(pb, codexAgentsHeaderBytes) {
			var msg struct {
				Type    string      `json:"type"`
				Role    string      `json:"role"`
				Content []TextBlock `json:"content"`
			}
			if err := json.Unmarshal(pb, &msg); err != nil {
				return err
			}
			if msg.Type == "message" && msg.Role == "user" {
				if r := codexRulesChunks(msg.Content, at); r != nil {
					f.rules = r
				}
			}
		}
		return nil
	}

	if env.Type != "token_usage_record" && env.Type != "event_msg" {
		a.Note(at)
	}
	if !hasPayload {
		return nil
	}

	if env.Type == "token_usage_record" {
		var p codexResponseUsage
		if err := json.Unmarshal(pb, &p); err != nil {
			return err
		}
		f.spend.observe(&f.jsonl, &a.Usage, responseReport(p.ResponseID, p.Usage.tokens(), p.Thread.tokens()), "")
		return f.spend.err
	}
	if env.Type == "response_item" {
		if env.Metadata.CompactionOutput {
			return nil
		}
		pt, err := codexPayloadType(pb)
		if err != nil {
			return err
		}
		c.answerBoundary(f, a, pt)
		switch pt {
		case "custom_tool_call":
			var tc struct {
				CallID string `json:"call_id"`
				TurnID string `json:"turn_id"`
				Input  string `json:"input"`
			}
			if err := json.Unmarshal(pb, &tc); err != nil {
				return err
			}
			if f.jsonl.offset > 0 {
				defer f.owners.bind(a, &f.jsonl, f.owner(firstNonEmpty(tc.TurnID, f.answerTurn)))
			}
			act := codexExecActivity(tc.Input)
			a.Act(act, at)
			c.execActs.put(tc.CallID, act)
			for i, command := range execCommandList(tc.Input) {
				noteCommandEffect(a, fmt.Sprintf("%s#%d", tc.CallID, i), command, at)
			}
			cmds := execScriptCommands(tc.Input)
			commandStarted(a, tc.CallID, cmds, at)
			f.script = codexScriptCall{ID: tc.CallID, Activity: act, hasCommand: cmds != ""}
			if cli := externalTaskCLI(tc.Input); cli != "" {
				c.launchCalls[tc.CallID] = taskCall{parent: id, cli: cli}
			}
		case "custom_tool_call_output":
			var out struct {
				CallID string       `json:"call_id"`
				Output codexRawJSON `json:"output"`
			}
			if err := json.Unmarshal(pb, &out); err != nil {
				return err
			}
			lazy := codexLazyOutput{raw: out.Output}
			commandReturned(a, out.CallID, lazy.commandResult)
			if bytes.Contains(out.Output, scriptRunning) {
				if m := scriptRunningID.FindStringSubmatch(lazy.combined()); m != nil {
					act, _ := c.execActs.get(out.CallID)
					c.cells.put(m[1], act)
				}
			}
			if call, ok := c.launchCalls[out.CallID]; ok {
				delete(c.launchCalls, out.CallID)
				c.launches = append(c.launches, externalLaunches(lazy.combined(), call.cli, call.parent, at)...)
			}
			if script := f.script; script.ID == out.CallID {
				f.script = codexScriptCall{}
				if script.Commands == 0 {
					if failed, known := codexScriptStatus(strings.TrimSpace(firstNonEmpty(lazy.str(), lazy.contentText()))); known {
						a.Result(model.ToolResult{Text: script.Activity, At: at, Failed: failed, Wait: waitActivity(script.Activity)})
					}
				}
			}
		case "function_call":
			var fc struct {
				Name      string `json:"name"`
				CallID    string `json:"call_id"`
				TurnID    string `json:"turn_id"`
				Arguments string `json:"arguments"`
			}
			if err := json.Unmarshal(pb, &fc); err != nil {
				return err
			}
			if f.jsonl.offset > 0 {
				defer f.owners.bind(a, &f.jsonl, f.owner(firstNonEmpty(fc.TurnID, f.answerTurn)))
			}
			name := fc.Name
			callID := fc.CallID
			var in object
			if fc.Arguments != "" {
				_ = json.Unmarshal([]byte(fc.Arguments), &in)
			}
			if i := strings.LastIndexByte(name, '.'); i >= 0 {
				name = name[i+1:]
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
				act = c.cellWait(cell)
			}
			a.Act(act, at)
			if call, ok := c.calls[callID]; ok {
				call.Activity = act
				call.Dispatch = name == "spawn_agent" || name == "followup_task" || name == "send_message"
				c.calls[callID] = call
			}
			if name == "exec_command" || name == "shell" {
				cmd := firstNonEmpty(str(in["cmd"]), commandText(in["command"]))
				noteCommandEffect(a, callID, cmd, at)
				if cli := externalTaskCLI(cmd); cli != "" {
					c.launchCalls[callID] = taskCall{parent: id, cli: cli}
				}
				commandStarted(a, callID, cmd, at)
				if ops := ephemeralOps(cmd); len(ops) > 0 {
					c.ephemeralCalls[callID] = ephemeralCall{ops: ops, at: at}
				}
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
			var out struct {
				CallID string       `json:"call_id"`
				Output codexRawJSON `json:"output"`
			}
			if err := json.Unmarshal(pb, &out); err != nil {
				return err
			}
			lazy := codexLazyOutput{raw: out.Output}
			commandReturned(a, out.CallID, lazy.commandResult)
			if call, ok := c.launchCalls[out.CallID]; ok {
				delete(c.launchCalls, out.CallID)
				c.launches = append(c.launches, externalLaunches(lazy.str(), call.cli, call.parent, at)...)
			}
			if call, ok := c.ephemeralCalls[out.CallID]; ok {
				delete(c.ephemeralCalls, out.CallID)
				noteEphemeralEnv(a, call, lazy.combined(), false, at)
			}
			callID := out.CallID
			call := c.calls[callID]
			if call.Name == "request_user_input" && codexAskMatchesCall(a.Ask, callID, call.Time) {
				a.Ask = nil
				delete(c.answered, id)
			}
			needToolResult := call.Activity != "" && !codexRunsCommands(call.Name)
			if needToolResult || call.TaskID != "" || call.Name == "request_user_input_async" {
				result := codexCallResultObject(out.Output)
				c.applyFunctionCallResult(a, id, callID, call, result, needToolResult, at)
			}
			if callID != "" {
				if call.TaskID == "" {
					delete(c.calls, callID)
				} else if call.Input != nil {
					call.Input = nil
					c.calls[callID] = call
				}
			}
		case "message", "agent_message":
			var msg struct {
				ID        string      `json:"id"`
				TurnID    string      `json:"turn_id"`
				Role      string      `json:"role"`
				Author    string      `json:"author"`
				Recipient string      `json:"recipient"`
				Phase     string      `json:"phase"`
				Content   []TextBlock `json:"content"`
			}
			if err := json.Unmarshal(pb, &msg); err != nil {
				return err
			}
			if pt == "message" && msg.Role != "user" && msg.Role != "assistant" {
				return nil
			}
			if pt == "message" && msg.Role == "user" {
				if r := codexRulesChunks(msg.Content, at); r != nil {
					f.rules = r
				}
			}
			role := msg.Role
			if role == "" {
				role = msg.Author + " → " + msg.Recipient
			}
			if role == "user" {
				c.applyUserMessage(f, a, msg.ID, msg.TurnID, at, CodexUserChunks(msg.Content))
			} else {
				c.applyAgentMessage(f, a, model.Entry{Time: at, Role: role, Text: BlockText(msg.Content), NativeID: msg.ID}, msg.Phase, msg.TurnID, env.Type)
			}
		}
		return nil
	}

	if env.Type != "event_msg" {
		return nil
	}
	pt, err := codexPayloadType(pb)
	if err != nil {
		return err
	}
	if pt != "token_count" {
		a.Note(at)
	}
	switch pt {
	case "task_started":
		var ts struct {
			TurnID          string       `json:"turn_id"`
			TurnAttribution codexRawJSON `json:"turn_attribution"`
		}
		if err := json.Unmarshal(pb, &ts); err != nil {
			return err
		}
		var parentTurn string
		if ab, ok := codexTrimObject(ts.TurnAttribution); ok {
			var attr struct {
				ParentTurnID string `json:"parent_turn_id"`
			}
			if err := json.Unmarshal(ab, &attr); err != nil {
				return err
			}
			parentTurn = attr.ParentTurnID
		}
		c.startTurn(f, a, ts.TurnID, parentTurn, at)
	case "task_complete", "turn_aborted":
		var end struct {
			TurnID string `json:"turn_id"`
			Error  object `json:"error"`
		}
		if err := json.Unmarshal(pb, &end); err != nil {
			return err
		}
		c.endTurn(f, a, pt, end.TurnID, at, end.Error)
	case "token_count":
		var tc struct {
			Info       codexRawJSON `json:"info"`
			RateLimits codexRawJSON `json:"rate_limits"`
		}
		if err := json.Unmarshal(pb, &tc); err != nil {
			return err
		}
		var (
			window     *float64
			infoModel  codexModelFields
			totalUsage *codexUsageNumbers
			lastUsage  *codexUsageNumbers
		)
		if ib, ok := codexTrimObject(tc.Info); ok {
			var info struct {
				codexModelFields
				ModelContextWindow *float64     `json:"model_context_window"`
				TotalTokenUsage    codexRawJSON `json:"total_token_usage"`
				LastTokenUsage     codexRawJSON `json:"last_token_usage"`
			}
			if err := json.Unmarshal(ib, &info); err != nil {
				return err
			}
			window, infoModel = info.ModelContextWindow, info.codexModelFields
			if tb, ok := codexTrimObject(info.TotalTokenUsage); ok {
				var tw codexUsageNumbers
				if err := json.Unmarshal(tb, &tw); err != nil {
					return err
				}
				totalUsage = &tw
			}
			if lb, ok := codexTrimObject(info.LastTokenUsage); ok {
				var lw codexUsageNumbers
				if err := json.Unmarshal(lb, &lw); err != nil {
					return err
				}
				lastUsage = &lw
			}
		}
		var rateLimits any
		if rlb, ok := codexNonEmptyObject(tc.RateLimits); ok {
			var rlCheck struct {
				Primary   codexRawJSON `json:"primary"`
				Secondary codexRawJSON `json:"secondary"`
			}
			if err := json.Unmarshal(rlb, &rlCheck); err != nil {
				return err
			}
			_, hasPrimary := codexNonEmptyObject(rlCheck.Primary)
			_, hasSecondary := codexNonEmptyObject(rlCheck.Secondary)
			if hasPrimary || hasSecondary {
				var rlObj map[string]any
				if err := json.Unmarshal(rlb, &rlObj); err != nil {
					return err
				}
				rateLimits = rlObj
			}
		}
		if !f.spend.observe(&f.jsonl, &a.Usage, countReport(env.Ordinal, lastUsage.tokens(), totalUsage.tokens()), infoModel.name()) {
			return f.spend.err
		}
		a.Note(at)
		if lastUsage != nil && lastUsage.Total != "" {
			a.Usage.Context = int(numberCount(lastUsage.Total))
			a.Usage.At = at
			a.Usage.Source = "codex"
		}
		if window != nil {
			a.Usage.Window = int(*window)
		}
		if rateLimits != nil {
			if limits := usage.CodexLimits(rateLimits, at); len(limits) > 0 {
				a.Usage.Limits = limits
			}
		}
	case "item_completed":
		var ic struct {
			Item   codexRawJSON `json:"item"`
			TurnID string       `json:"turn_id"`
		}
		if err := json.Unmarshal(pb, &ic); err != nil {
			return err
		}
		ib, ok := codexTrimObject(ic.Item)
		if !ok {
			return nil
		}
		it, err := codexPayloadType(ib)
		if err != nil {
			return err
		}
		c.answerBoundary(f, a, it)
		switch it {
		case "FileChange":
			var fc struct {
				Status  string       `json:"status"`
				Changes codexRawJSON `json:"changes"`
			}
			if err := json.Unmarshal(ib, &fc); err != nil {
				return err
			}
			if fc.Status != "" && fc.Status != "completed" {
				return nil
			}
			cb, ok := codexNonEmptyObject(fc.Changes)
			if !ok {
				return nil
			}
			var changes map[string]struct {
				Type        string `json:"type"`
				UnifiedDiff string `json:"unified_diff"`
				Content     string `json:"content"`
				MovePath    string `json:"move_path"`
			}
			if err := json.Unmarshal(cb, &changes); err != nil {
				return err
			}
			paths := make([]string, 0, len(changes))
			for path := range changes {
				paths = append(paths, path)
			}
			sort.Strings(paths)
			for _, path := range paths {
				change := changes[path]
				edit := model.Change{Path: path, Kind: change.Type, At: at}
				switch edit.Kind {
				case "update":
					edit.Added, edit.Removed = diffCounts(change.UnifiedDiff)
				case "add":
					edit.Added = lineCount(change.Content)
				case "delete":
					edit.Removed = lineCount(change.Content)
				}
				if change.MovePath != "" {
					edit.Path = change.MovePath
					a.Changes = model.MoveChange(a.Changes, path, edit)
					continue
				}
				a.Changes = model.AddChange(a.Changes, edit)
			}
		case "CommandExecution":
			var ce struct {
				ID               string       `json:"id"`
				Command          codexRawJSON `json:"command"`
				Cwd              string       `json:"cwd"`
				Duration         codexRawJSON `json:"duration"`
				ExitCode         codexRawJSON `json:"exit_code"`
				Status           string       `json:"status"`
				AggregatedOutput codexRawJSON `json:"aggregated_output"`
			}
			if err := json.Unmarshal(ib, &ce); err != nil {
				return err
			}
			script, cmdText, err := codexDecodeCommand(ce.Command)
			if err != nil {
				return err
			}
			cwd := ce.Cwd
			if cwd != "" {
				if u, err := url.Parse(cwd); err == nil && u.Scheme == "file" {
					cwd = u.Path
				}
			}
			var dur time.Duration
			var durSecs float64
			var hasDurSecs bool
			if db, ok := codexTrimObject(ce.Duration); ok {
				var d codexDurationWire
				if err := json.Unmarshal(db, &d); err != nil {
					return err
				}
				var secs, nanos float64
				if d.Secs != nil {
					secs = *d.Secs
					durSecs = secs
					hasDurSecs = true
				}
				if d.Nanos != nil {
					nanos = *d.Nanos
				}
				dur = time.Duration(secs)*time.Second + time.Duration(nanos)
			}
			var exitCode *int
			eb := bytes.TrimSpace(ce.ExitCode)
			if len(eb) > 0 && (eb[0] == '-' || (eb[0] >= '0' && eb[0] <= '9')) {
				var n float64
				if err := json.Unmarshal(eb, &n); err != nil {
					return err
				}
				code := int(n)
				exitCode = &code
			}
			cmd := model.Command{
				ID:       ce.ID,
				Command:  script,
				Cwd:      cwd,
				Duration: dur,
				Started:  at.Add(-dur),
				At:       at,
				Done:     true,
				ExitCode: exitCode,
				Failed:   exitCode != nil && *exitCode != 0 || ce.Status == "failed",
			}
			silent := codexRawOutputSilent(ce.AggregatedOutput)
			ops := ephemeralOps(cmdText)
			var agg, codeStr string
			if len(ops) > 0 {
				if ab := bytes.TrimSpace(ce.AggregatedOutput); len(ab) > 0 && ab[0] == '"' {
					_ = json.Unmarshal(ab, &agg)
				}
				if len(eb) > 0 {
					var codeVal any
					_ = json.Unmarshal(eb, &codeVal)
					codeStr = fmt.Sprint(codeVal)
				} else {
					codeStr = "<nil>"
				}
			}
			a.Commands.Start(cmd)
			noteCheck(a, cmd)
			f.script.Commands++
			reason := "命令失败"
			if cmd.ExitCode != nil {
				reason = fmt.Sprintf("退出码 %d", *cmd.ExitCode)
			}
			a.Result(commandResult(cmd.Command, at, commandEnd{Cwd: cmd.Cwd, Code: cmd.ExitCode, Failed: cmd.Failed, Silent: silent, Reason: reason}))
			if len(ops) > 0 {
				start := at
				if hasDurSecs {
					start = at.Add(-time.Duration(durSecs) * time.Second)
				}
				noteEphemeralEnv(a, ephemeralCall{ops: ops, at: start}, agg, ce.Status == "failed" || codeStr != "0" && codeStr != "<nil>", at)
			}
		case "ContextCompaction":
			a.Usage.Compactions++
		case "SubAgentActivity":
			var sa struct {
				ID            string `json:"id"`
				Kind          string `json:"kind"`
				AgentThreadID string `json:"agent_thread_id"`
				AgentPath     string `json:"agent_path"`
			}
			if err := json.Unmarshal(ib, &sa); err != nil {
				return err
			}
			if sa.AgentThreadID == "" {
				return nil
			}
			child := c.ensure(sa.AgentThreadID, id, sa.AgentPath)
			call := c.calls[sa.ID]
			if sa.AgentPath != "" {
				c.aliases[sa.AgentPath] = sa.AgentThreadID
				child.Name = filepath.Base(sa.AgentPath)
			}
			if call.TaskID != "" {
				c.bindTask(child, call, at)
			}
			switch sa.Kind {
			case "started":
				model.SetAgentStatus(child, model.Active, at)
				if call.TaskID != "" {
					model.SetTaskStatus(c.tasks[call.TaskID], model.Active, at)
				}
			case "completed":
				model.SetAgentStatus(child, model.Complete, at)
				if strings.HasPrefix(sa.ID, "subagent-completed-") {
					c.completions = append(c.completions, codexCompletion{Child: sa.AgentThreadID, Turn: strings.TrimPrefix(sa.ID, "subagent-completed-"), At: at})
				}
			case "failed", "errored":
				model.SetAgentStatus(child, model.Failed, at)
				if call.TaskID != "" {
					model.SetTaskStatus(c.tasks[call.TaskID], model.Failed, at)
				}
			case "interrupted", "stopped", "closed", "shutdown", "cancelled", "canceled":
				model.SetAgentStatus(child, model.Stopped, at)
				if sa.Kind == "interrupted" && !at.Before(child.StatusAt) {
					child.Interrupted = true
				}
				if call.TaskID != "" {
					model.SetTaskStatus(c.tasks[call.TaskID], model.Stopped, at)
				}
			}
		case "CollabAgentToolCall":
			var col struct {
				AgentsStates codexRawJSON `json:"agents_states"`
			}
			if err := json.Unmarshal(ib, &col); err != nil {
				return err
			}
			asb, ok := codexNonEmptyObject(col.AgentsStates)
			if !ok {
				return nil
			}
			var states map[string]codexRawJSON
			if err := json.Unmarshal(asb, &states); err != nil {
				return err
			}
			decoded := make(map[string]string, len(states))
			for childID, raw := range states {
				vb := bytes.TrimSpace(raw)
				var st string
				switch {
				case len(vb) > 0 && vb[0] == '"':
					if err := json.Unmarshal(vb, &st); err != nil {
						return err
					}
				case len(vb) > 0 && vb[0] == '{':
					var s struct {
						Status string `json:"status"`
					}
					if err := json.Unmarshal(vb, &s); err != nil {
						return err
					}
					st = s.Status
				}
				decoded[childID] = st
			}
			childIDs := make([]string, 0, len(decoded))
			for childID := range decoded {
				childIDs = append(childIDs, childID)
			}
			sort.Strings(childIDs)
			for _, childID := range childIDs {
				st := decoded[childID]
				child := c.ensure(childID, id, "")
				if status := codexCollabStatus(st); status != "" {
					model.SetAgentStatus(child, status, at)
					if st == "interrupted" && !at.Before(child.StatusAt) {
						child.Interrupted = true
					}
				}
			}
		case "AgentMessage":
			if env.Metadata.CompactionOutput {
				return nil
			}
			var am struct {
				ID       string      `json:"id"`
				Delivery string      `json:"delivery"`
				Phase    string      `json:"phase"`
				Content  []TextBlock `json:"content"`
			}
			if err := json.Unmarshal(ib, &am); err != nil {
				return err
			}
			if am.Delivery == "async" {
				return nil
			}
			c.applyAgentMessage(f, a, model.Entry{Time: at, Role: "assistant", Text: BlockText(am.Content), NativeID: am.ID}, am.Phase, ic.TurnID, env.Type)
		}
	}
	return nil
}

// apply is one record of thread id's transcript. The read-only session page
// (sessions_ux S1) applies records one at a time from a window of the file.
func (c *codexCollector) apply(f *codexFile, id string, o object) {
	a := c.agents[id]
	kind := str(o["type"])
	p := obj(o["payload"])
	at := when(o["timestamp"])
	if id == c.rootID && !at.IsZero() && (c.rootAfter.IsZero() || !at.Before(c.rootAfter)) && (f.created.IsZero() || at.Before(f.created)) {
		f.created = at
	}
	ordinal, _ := o["ordinal"].(float64)
	inherited := f.startOrdinal.inherited(ordinal)
	// Model settings are metadata, not Agent activity. In particular, picking a
	// model after task_complete must leave the session's done state untouched.
	if kind == "turn_context" || kind == "event_msg" && str(p["type"]) == "thread_settings_applied" {
		if inherited {
			return
		}
		f.spend.setModel(&a.Usage, codexCurrentModel(o))
		if effort := codexCurrentEffort(o); effort != "" {
			a.Effort = effort
		}
		if kind == "turn_context" && str(p["turn_id"]) != "" {
			f.answerTurn = str(p["turn_id"])
			f.identifyTurn(f.answerTurn)
		}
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
		f.spend.setModel(&a.Usage, codexModelOf(p))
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
	if kind == "response_item" && !isCodexCompactionOutput(o) && str(p["type"]) == "message" && str(p["role"]) == "user" {
		if r := codexRules(p["content"], at); r != nil {
			f.rules = r
		}
	}
	if inherited {
		return
	}
	if id == c.rootID && !c.rootAfter.IsZero() && (at.IsZero() || at.Before(c.rootAfter)) {
		return
	}
	if kind == "token_usage_record" {
		f.spend.observe(&f.jsonl, &a.Usage, responseReport(str(p["response_id"]), codexTokensOf(p["usage"]), codexTokensOf(p["thread_token_usage"])), "")
		return
	}
	if kind != "event_msg" || str(p["type"]) != "token_count" {
		a.Note(at)
	}
	if kind == "response_item" {
		if isCodexCompactionOutput(o) {
			return
		}
		c.answerBoundary(f, a, str(p["type"]))
		if f.jsonl.offset > 0 && isCodexSearchToolCall(str(p["type"])) {
			defer f.owners.bind(a, &f.jsonl, f.owner(firstNonEmpty(str(p["turn_id"]), f.answerTurn)))
		}
		switch str(p["type"]) {
		case "custom_tool_call":
			act := codexExecActivity(str(p["input"]))
			a.Act(act, at)
			c.execActs.put(str(p["call_id"]), act)
			for i, command := range execCommandList(str(p["input"])) {
				noteCommandEffect(a, fmt.Sprintf("%s#%d", str(p["call_id"]), i), command, at)
			}
			cmds := execScriptCommands(str(p["input"]))
			commandStarted(a, str(p["call_id"]), cmds, at)
			f.script = codexScriptCall{ID: str(p["call_id"]), Activity: act, hasCommand: cmds != ""}
			if cli := externalTaskCLI(str(p["input"])); cli != "" {
				c.launchCalls[str(p["call_id"])] = taskCall{parent: id, cli: cli}
			}
		case "custom_tool_call_output":
			commandReturned(a, str(p["call_id"]), func() (bool, string) { return codexCommandOutput(p["output"]) })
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
			callID := str(p["call_id"])
			commandReturned(a, callID, func() (bool, string) { return codexCommandOutput(p["output"]) })
			if call, ok := c.launchCalls[callID]; ok {
				delete(c.launchCalls, callID)
				c.launches = append(c.launches, externalLaunches(str(p["output"]), call.cli, call.parent, at)...)
			}
			if call, ok := c.ephemeralCalls[callID]; ok {
				delete(c.ephemeralCalls, callID)
				noteEphemeralEnv(a, call, str(p["output"])+"\n"+contentText(p["output"]), false, at)
			}
			call := c.calls[callID]
			if call.Name == "request_user_input" && codexAskMatchesCall(a.Ask, callID, call.Time) {
				a.Ask = nil // the synchronous variant returns the answer itself
				delete(c.answered, id)
			}
			needToolResult := call.Activity != "" && !codexRunsCommands(call.Name)
			if needToolResult || call.TaskID != "" || call.Name == "request_user_input_async" {
				result := codexCallResultObject(p["output"])
				c.applyFunctionCallResult(a, id, callID, call, result, needToolResult, at)
			}
			if callID != "" {
				if call.TaskID == "" {
					delete(c.calls, callID)
				} else if call.Input != nil {
					call.Input = nil
					c.calls[callID] = call
				}
			}
		case "message", "agent_message":
			if str(p["type"]) == "message" && str(p["role"]) != "user" && str(p["role"]) != "assistant" {
				return
			}
			messageID := str(p["id"])
			role := str(p["role"])
			if role == "" {
				role = str(p["author"]) + " → " + str(p["recipient"])
			}
			if role == "user" {
				c.applyUserMessage(f, a, messageID, str(p["turn_id"]), at, CodexUserContent(p["content"]))
			} else {
				c.applyAgentMessage(f, a, model.Entry{Time: at, Role: role, Text: MessageText(p["content"]), NativeID: messageID}, str(p["phase"]), str(p["turn_id"]), kind)
			}
		}
	}
	if kind != "event_msg" {
		return
	}
	switch pt := str(p["type"]); pt {
	case "task_started":
		c.startTurn(f, a, str(p["turn_id"]), str(nested(p["turn_attribution"], "parent_turn_id")), at)
	case "task_complete", "turn_aborted":
		c.endTurn(f, a, pt, str(p["turn_id"]), at, obj(p["error"]))
	case "token_count":
		info := obj(p["info"])
		if !f.spend.observe(&f.jsonl, &a.Usage, countReport(ordinal, codexTokensOf(info["last_token_usage"]), codexTokensOf(info["total_token_usage"])), codexModelOf(info)) {
			return
		}
		a.Note(at)
		lastTotal, hasLastTotal := nested(info, "last_token_usage", "total_tokens").(float64)
		if hasLastTotal {
			a.Usage.Context = int(lastTotal)
			a.Usage.At = at
			a.Usage.Source = "codex"
		}
		if window, ok := info["model_context_window"].(float64); ok {
			a.Usage.Window = int(window)
		}
		// Codex reports its account windows natively, no statusLine.
		if limits := usage.CodexLimits(p["rate_limits"], at); len(limits) > 0 {
			a.Usage.Limits = limits
		}
	case "item_completed":
		item := obj(p["item"])
		c.answerBoundary(f, a, str(item["type"]))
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
			kind := str(item["kind"])
			switch kind {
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
			case "failed", "errored":
				model.SetAgentStatus(child, model.Failed, at)
				if call.TaskID != "" {
					model.SetTaskStatus(c.tasks[call.TaskID], model.Failed, at)
				}
			case "interrupted", "stopped", "closed", "shutdown", "cancelled", "canceled":
				model.SetAgentStatus(child, model.Stopped, at)
				if kind == "interrupted" && !at.Before(child.StatusAt) {
					child.Interrupted = true
				}
				if call.TaskID != "" {
					model.SetTaskStatus(c.tasks[call.TaskID], model.Stopped, at)
				}
			}
		case "CollabAgentToolCall":
			states := obj(item["agents_states"])
			childIDs := make([]string, 0, len(states))
			for childID := range states {
				childIDs = append(childIDs, childID)
			}
			sort.Strings(childIDs)
			for _, childID := range childIDs {
				v := states[childID]
				st := str(v)
				if st == "" {
					st = str(obj(v)["status"])
				}
				child := c.ensure(childID, id, "")
				if status := codexCollabStatus(st); status != "" {
					model.SetAgentStatus(child, status, at)
					if st == "interrupted" && !at.Before(child.StatusAt) {
						child.Interrupted = true
					}
				}
			}
		case "AgentMessage":
			messageID := str(item["id"])
			// An async ask echoes its question as an AgentMessage (id = the
			// call id, delivery "async", Codex 0.163); the question entry
			// already holds it.
			if isCodexCompactionOutput(o) || str(item["delivery"]) == "async" {
				return
			}
			c.applyAgentMessage(f, a, model.Entry{Time: at, Role: "assistant", Text: MessageText(item["content"]), NativeID: messageID}, str(item["phase"]), str(p["turn_id"]), kind)
		}
	}
}

const (
	codexQuestionReplyOpen  = "<send_user_message_question_reply>"
	codexQuestionReplyClose = "</send_user_message_question_reply>"
)

func (c *codexCollector) applyFunctionCallResult(a *model.Agent, id, callID string, call codexCall, result object, needToolResult bool, at time.Time) {
	rejectedAsync := call.Name == "request_user_input_async" && codexAsyncAskRejected(result)
	if rejectedAsync && codexAskMatchesCall(a.Ask, callID, call.Time) {
		a.Ask = nil
		delete(c.answered, id)
	}
	errText, hasErr := codexResultError(result)
	if needToolResult {
		// A result's own error field is the only structured failure a call
		// without an exit code has (plus rejected async asks).
		failed := hasErr
		errMsg := errText
		if !failed && rejectedAsync {
			failed = true
			errMsg = firstNonEmpty(
				strings.TrimSpace(str(result["reason"])),
				strings.TrimSpace(str(result["message"])),
				strings.TrimSpace(str(result["status"])),
				"rejected",
			)
		}
		r := model.ToolResult{Text: call.Activity, At: at, Failed: failed, Wait: waitActivity(call.Activity), Dispatch: call.Dispatch && !failed}
		if failed {
			r.Error = errMsg
		}
		a.Result(r)
	}
	if call.TaskID != "" && hasErr {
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
}

func codexAskMatchesCall(ask *model.Ask, callID string, callTime time.Time) bool {
	if ask == nil {
		return false
	}
	if ask.ID != "" && callID != "" {
		return ask.ID == callID
	}
	return !ask.At.After(callTime)
}

func isCodexAskToolName(s string) bool {
	if i := strings.LastIndexByte(s, '.'); i >= 0 {
		s = s[i+1:]
	}
	return s == "request_user_input" || s == "request_user_input_async"
}

func codexQuestionItemCallID(raw json.RawMessage) string {
	return codexQuestionItemCallIDValue(raw, true)
}

func codexQuestionItemCallIDValue(raw json.RawMessage, allowRecurse bool) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return ""
	}
	switch b[0] {
	case '"':
		var s string
		if json.Unmarshal(b, &s) != nil {
			return ""
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return ""
		}
		if s[0] == '[' || s[0] == '{' {
			if !allowRecurse {
				return ""
			}
			return codexQuestionItemCallIDValue(json.RawMessage(s), false)
		}
		return s
	case '[':
		var parts []any
		if json.Unmarshal(b, &parts) != nil || len(parts) < 2 {
			return ""
		}
		p0, ok0 := parts[0].(string)
		if !ok0 {
			return ""
		}
		p0 = strings.TrimSpace(p0)
		if p0 == "" {
			return ""
		}
		if p1, ok1 := parts[1].(string); ok1 {
			p1 = strings.TrimSpace(p1)
			if p1 == "" || p0 == "request_user_input" || strings.HasSuffix(p0, ".request_user_input") {
				return ""
			}
			return p1
		}
		if len(parts) == 2 {
			if _, ok1 := parts[1].(float64); ok1 && !isCodexAskToolName(p0) {
				return p0
			}
		}
		return ""
	case '{':
		var m object
		if json.Unmarshal(b, &m) != nil {
			return ""
		}
		return firstNonEmpty(
			strings.TrimSpace(str(m["call_id"])),
			strings.TrimSpace(str(m["callId"])),
			strings.TrimSpace(str(m["id"])),
		)
	default:
		return ""
	}
}

type codexQuestionReply struct {
	items []map[string]json.RawMessage
	plain bool
}

func (m *CodexUserMessage) addQuestionReplies(text string) bool {
	start := len(m.replies)
	for {
		body, ok := strings.CutPrefix(text, codexQuestionReplyOpen)
		if !ok {
			break
		}
		reply, tail, ok := decodeCodexQuestionReply(strings.TrimSpace(body))
		if !ok {
			break
		}
		m.replies = append(m.replies, reply)
		text = strings.TrimSpace(tail)
	}
	return len(m.replies) > start
}

func decodeCodexQuestionReply(body string) (codexQuestionReply, string, bool) {
	if body == "" {
		return codexQuestionReply{}, "", false
	}
	if body[0] != '[' && body[0] != '{' {
		answer, tail, closed := strings.Cut(body, codexQuestionReplyClose)
		return codexQuestionReply{plain: strings.TrimSpace(answer) != ""}, tail, closed
	}
	var items []map[string]json.RawMessage
	dec := json.NewDecoder(strings.NewReader(body))
	var err error
	if body[0] == '[' {
		err = dec.Decode(&items)
	} else {
		var item map[string]json.RawMessage
		err = dec.Decode(&item)
		items = []map[string]json.RawMessage{item}
	}
	if err == nil {
		// A closing tag inside a JSON answer is part of the answer text.
		body = strings.TrimSpace(body[dec.InputOffset():])
		if tail, closed := strings.CutPrefix(body, codexQuestionReplyClose); closed {
			return codexQuestionReply{items: items}, tail, true
		}
		// Older transcripts can end an unscoped answer immediately after JSON.
		if body == "" && len(items) == 1 && len(items[0]) == 1 && items[0]["answer"] != nil {
			return codexQuestionReply{items: items}, "", true
		}
	}
	// Keep a malformed envelope with a closing tag out of the user turns.
	_, tail, closed := strings.Cut(body, codexQuestionReplyClose)
	return codexQuestionReply{}, tail, closed
}

func (r codexQuestionReply) matches(ask *model.Ask, at time.Time) bool {
	if ask == nil || !ask.Async {
		return false
	}
	if r.plain {
		return at.IsZero() || ask.At.IsZero() || !at.Before(ask.At)
	}
	return codexReplyItemsMatchAsk(ask, r.items, at)
}

func codexReplyItemsMatchAsk(ask *model.Ask, items []map[string]json.RawMessage, at time.Time) bool {
	if len(items) == 0 {
		return false
	}
	hasScopedID := false
	hasAnyKeys := false
	for _, item := range items {
		if len(item) > 0 {
			hasAnyKeys = true
		}
		for _, key := range []string{"questionItemId", "question_item_id", "call_id", "callId"} {
			raw, ok := item[key]
			if !ok {
				continue
			}
			hasScopedID = true
			if id := codexQuestionItemCallID(raw); id != "" && ask.ID != "" && id == ask.ID {
				return true
			}
		}
	}
	if hasScopedID || !hasAnyKeys {
		return false
	}
	return at.IsZero() || ask.At.IsZero() || !at.Before(ask.At)
}

func codexResultError(result object) (string, bool) {
	if result == nil {
		return "", false
	}
	v, ok := result["error"]
	if !ok || v == nil {
		return "", false
	}
	switch e := v.(type) {
	case bool:
		if !e {
			return "", false
		}
		return "true", true
	case string:
		s := strings.TrimSpace(e)
		if s == "" {
			return "", false
		}
		return s, true
	case object, map[string]any:
		m := obj(v)
		if len(m) == 0 {
			return "", false
		}
		if s := firstNonEmpty(
			strings.TrimSpace(str(m["message"])),
			strings.TrimSpace(str(m["error"])),
			strings.TrimSpace(str(m["reason"])),
		); s != "" {
			return s, true
		}
		if raw, err := json.Marshal(m); err == nil {
			if s := strings.TrimSpace(string(raw)); s != "" && s != "{}" {
				return s, true
			}
		}
		return strings.TrimSpace(fmt.Sprint(m)), true
	case []any:
		if len(e) == 0 {
			return "", false
		}
		if raw, err := json.Marshal(e); err == nil {
			if s := strings.TrimSpace(string(raw)); s != "" && s != "[]" {
				return s, true
			}
		}
		return strings.TrimSpace(fmt.Sprint(e)), true
	default:
		s := strings.TrimSpace(fmt.Sprint(v))
		if s == "" {
			return "", false
		}
		return s, true
	}
}

func codexAsyncAskRejected(result object) bool {
	if result == nil {
		return false
	}
	if accepted, ok := result["accepted"].(bool); ok && !accepted {
		return true
	}
	if _, hasErr := codexResultError(result); hasErr {
		return true
	}
	if okVal, ok := result["ok"].(bool); ok && !okVal {
		return true
	}
	if rejected, ok := result["rejected"].(bool); ok && rejected {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(str(result["status"]))) {
	case "rejected", "error", "failed", "declined", "cancelled", "canceled", "closed":
		return true
	}
	return false
}

func codexCollabStatus(st string) model.Status {
	switch st {
	case "errored", "failed":
		return model.Failed
	case "completed":
		return model.Complete
	case "shutdown", "closed", "stopped", "interrupted", "cancelled", "canceled", "not_found":
		return model.Stopped
	default:
		return ""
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

var codexAgentsHeaderBytes = []byte(codexAgentsHeader)

func codexRules(content any, at time.Time) *model.CodexRules {
	if text, ok := content.(string); ok {
		return codexRuleText(text, at)
	}
	for _, chunk := range arr(content) {
		if r := codexRuleText(str(obj(chunk)["text"]), at); r != nil {
			return r
		}
	}
	return nil
}

func codexRulesChunks(chunks []TextBlock, at time.Time) *model.CodexRules {
	for _, chunk := range chunks {
		if r := codexRuleText(chunk.Text, at); r != nil {
			return r
		}
	}
	return nil
}

func codexRuleText(text string, at time.Time) *model.CodexRules {
	rest, ok := strings.CutPrefix(text, codexAgentsHeader)
	if !ok {
		return nil
	}
	dir, body, _ := strings.Cut(rest, "\n")
	body = strings.TrimSpace(body)
	body = strings.TrimSuffix(strings.TrimPrefix(body, "<INSTRUCTIONS>"), "</INSTRUCTIONS>")
	return &model.CodexRules{Dir: strings.TrimSpace(dir), Bytes: len(strings.TrimSpace(body)), Read: at}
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
