package providers

// Claude Code's Workflow tool (FT99-01). A run keeps, below the session
// directory,
//
//	subagents/workflows/<run>/agent-<id>.jsonl   each agent's transcript
//	subagents/workflows/<run>/agent-<id>.meta.json {description: label, workflowPhase}
//	subagents/workflows/<run>/journal.jsonl      launched / started{agentId,label,phase} / result / failed
//	workflows/<run>.json                         the run summary, written when it ends
//
// and the main transcript has the Workflow call (its script's meta literal
// names the run and its phases) and a tool result carrying "Run ID: <run>".
// Everything here is read only.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
)

type claudeWorkflowCall struct {
	Name       string
	Phases     []string
	At         time.Time
	TaskID     string
	Summary    string
	ScriptPath string
}

type claudeWorkflowState struct {
	Status string
	At     time.Time
}

type claudeWorkflowRun struct {
	id                string
	journal           jsonlFile
	agents            map[string]*workflowAgent
	order             []string // agent ids, first seen first
	meta              map[string]bool
	stamp             string // the summary file's size and mtime when read
	summary           *workflowSummary
	firstSaw          time.Time
	lastMod           time.Time
	dirMod            time.Time       // cached mtime of subagents/workflows/<id>
	have              map[string]bool // cached agent-*.jsonl ids in dir (nil until first scan)
	settled           bool            // true after terminal summary + final journal/agent pass
	callAt            time.Time       // call.At seen when this run was last read
	staleSummaryStamp string          // prior-attempt summary stamp invalidated by a warm resume
	postExit          bool            // true when discovered after exitCutoff (UX-09)
	maxTs             time.Time       // max record timestamp seen across journal/summary/subs
}

type workflowAgent struct {
	label, phase string
	state        string // journal started/result/failed/..., or the summary's done/error/progress/start
	result       string // the journal's result, indented JSON: what it handed back
}

type workflowSummary struct {
	Name      string                   `json:"workflowName"`
	Status    string                   `json:"status"`
	Start     int64                    `json:"startTime"`
	TaskID    string                   `json:"taskId"`
	Timestamp json.RawMessage          `json:"timestamp"`
	Phases    []struct{ Title string } `json:"phases"`
	Progress  []struct {
		Type       string `json:"type"`
		Label      string `json:"label"`
		PhaseTitle string `json:"phaseTitle"`
		AgentID    string `json:"agentId"`
		State      string `json:"state"`
	} `json:"workflowProgress"`
}

func isWorkflowAgentTerminal(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "result", "done", "failed", "error", "aborted", "cancelled", "canceled", "killed", "stopped", "skipped":
		return true
	}
	return false
}

func (s *workflowSummary) endedAt() time.Time {
	if s == nil {
		return time.Time{}
	}
	if b := bytes.TrimSpace(s.Timestamp); len(b) > 0 && !bytes.Equal(b, []byte("null")) {
		if b[0] == '"' {
			var strVal string
			if json.Unmarshal(b, &strVal) == nil {
				if t, err := time.Parse(time.RFC3339Nano, strVal); err == nil {
					return t
				}
			}
		} else {
			var ms int64
			if json.Unmarshal(b, &ms) == nil && ms > 0 {
				return time.UnixMilli(ms).UTC()
			}
		}
	}
	if s.Start > 0 {
		return time.UnixMilli(s.Start).UTC()
	}
	return time.Time{}
}

func (r *claudeWorkflowRun) summaryStale(call claudeWorkflowCall) bool {
	if r == nil || r.summary == nil {
		return false
	}
	if r.staleSummaryStamp != "" && r.stamp == r.staleSummaryStamp {
		return true
	}
	if call.TaskID != "" && r.summary.TaskID != "" && r.summary.TaskID != call.TaskID {
		return true
	}
	if !call.At.IsZero() {
		if ended := r.summary.endedAt(); !ended.IsZero() && ended.Before(call.At) {
			return true
		}
	}
	return false
}

func (r *claudeWorkflowRun) journalChanged() bool {
	if r == nil || r.journal.path == "" {
		return false
	}
	info, err := os.Stat(r.journal.path)
	if err != nil {
		if os.IsNotExist(err) {
			return r.journal.identity != nil
		}
		return true
	}
	if r.journal.identity == nil {
		return true
	}
	return info.Size() != r.journal.identity.Size() || !os.SameFile(r.journal.identity, info)
}

// quoted is a JS string literal in any quote; RE2 has no back references,
// so each quote is its own group (quotedText picks the one that matched).
const quoted = `(?:'((?:[^'\\]|\\.)*)'|"((?:[^"\\]|\\.)*)"|` + "`([^`]*)`)"

var (
	metaName   = regexp.MustCompile(`\bname\s*:\s*` + quoted)
	metaPhases = regexp.MustCompile(`\bphases\s*:\s*\[`)
	metaTitle  = regexp.MustCompile(`\btitle\s*:\s*` + quoted)
	runIDText  = regexp.MustCompile(`Run ID:\s*(wf_[A-Za-z0-9_-]+)`)
	taskIDText = regexp.MustCompile(`Task ID:\s*([A-Za-z0-9_-]+)`)
)

func quotedText(m []string) string { return firstNonEmpty(m[1:]...) }

// workflowMeta reads the name and phase titles of a script's `export const
// meta = {…}` literal ("" and nil without one).
func workflowMeta(script string) (string, []string) {
	i := strings.Index(script, "export const meta")
	if i < 0 {
		return "", nil
	}
	meta := script[i:]
	name := ""
	phasesAt := len(meta)
	if loc := metaPhases.FindStringIndex(meta); loc != nil {
		phasesAt = loc[0]
		end := strings.Index(meta[loc[1]:], "]")
		if end >= 0 {
			var phases []string
			for _, m := range metaTitle.FindAllStringSubmatch(meta[loc[1]:loc[1]+end], -1) {
				phases = append(phases, quotedText(m))
			}
			if m := metaName.FindStringSubmatch(meta[:phasesAt]); m != nil {
				name = quotedText(m)
			}
			return name, phases
		}
	}
	if m := metaName.FindStringSubmatch(meta[:phasesAt]); m != nil {
		name = quotedText(m)
	}
	return name, nil
}

// workflowScript is the call's script, or the file its scriptPath names.
func workflowScript(in object) string {
	if s := str(in["script"]); s != "" {
		return s
	}
	path := str(in["scriptPath"])
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b := make([]byte, 64<<10) // the meta literal opens the script
	n, _ := f.Read(b)
	return string(b[:n])
}

// workflowActivity is the lead's activity while it starts a run: 「工作流
// <meta.name>」, else the first 20 characters of its description.
func workflowActivity(in object) string {
	name, _ := workflowMeta(workflowScript(in))
	if name == "" {
		name = strings.TrimSpace(model.OneLine(str(in["description"])))
		if utf8.RuneCountInString(name) > 20 {
			name = string([]rune(name)[:20])
		}
	}
	if name == "" {
		return "工作流"
	}
	return "工作流 " + name
}

func (f *claudeFile) workflowCall(id string, in object, at time.Time) {
	if f.workflowCalls == nil {
		f.workflowCalls = map[string]claudeWorkflowCall{}
	}
	name, phases := workflowMeta(workflowScript(in))
	f.workflowCalls[id] = claudeWorkflowCall{Name: name, Phases: phases, At: at, ScriptPath: str(in["scriptPath"])}
}

func claudeContentHasRunIDHint(v any) bool {
	switch c := v.(type) {
	case string:
		return strings.Contains(c, "Run ID:")
	case *claudeLazyContent:
		return c.hasRunIDHint()
	case []any:
		for _, chunk := range c {
			blk := obj(chunk)
			switch str(blk["type"]) {
			case "input_text", "output_text", "text", "Text":
				if strings.Contains(str(blk["text"]), "Run ID:") {
					return true
				}
			}
		}
	}
	return false
}

// workflowStarted binds a Workflow call to the run and task ID its structured
// toolUseResult or text output names.
func (f *claudeFile) workflowStarted(callID string, failed bool, result object, content any, at time.Time) {
	f.workflowStartedFields(
		callID, failed,
		firstNonEmpty(str(result["runId"]), str(result["run_id"])),
		firstNonEmpty(str(result["taskId"]), str(result["task_id"])),
		firstNonEmpty(str(result["scriptPath"]), str(result["script_path"])),
		firstNonEmpty(str(result["workflowName"]), str(result["workflow_name"])),
		str(result["summary"]),
		content, at,
	)
}

func (f *claudeFile) workflowStartedWire(callID string, failed bool, tur *claudeToolUseResultWire, content *claudeLazyContent, at time.Time) {
	var runID, taskID, scriptPath, wfName, summary string
	if tur != nil {
		runID = firstNonEmpty(tur.RunID, tur.RunIDSnake)
		taskID = firstNonEmpty(tur.TaskID, tur.TaskIDSnake)
		scriptPath = firstNonEmpty(tur.ScriptPath, tur.ScriptPathSnake)
		wfName = firstNonEmpty(tur.WorkflowName, tur.WorkflowNameSnake)
		summary = tur.Summary
	}
	var contentArg any
	if content != nil {
		contentArg = content
	}
	f.workflowStartedFields(callID, failed, runID, taskID, scriptPath, wfName, summary, contentArg, at)
}

func (f *claudeFile) workflowStartedFields(callID string, failed bool, runID, taskID, scriptPath, wfName, summary string, content any, at time.Time) {
	call, hadCall := f.workflowCalls[callID]
	if hadCall {
		delete(f.workflowCalls, callID)
	}
	if failed {
		return
	}
	var text string
	textLoaded := false
	loadText := func() string {
		if !textLoaded {
			text = claudeToolResultText(content)
			textLoaded = true
		}
		return text
	}
	if runID == "" && hadCall && claudeContentHasRunIDHint(content) {
		if t := loadText(); strings.Contains(t, "Run ID:") {
			if m := runIDText.FindStringSubmatch(t); m != nil {
				runID = m[1]
			}
		}
	}
	if runID == "" {
		return
	}
	if taskID == "" {
		if lazy, ok := content.(*claudeLazyContent); !ok || bytes.Contains(lazy.raw, claudeTaskIDNeedle) {
			if t := loadText(); strings.Contains(t, "Task ID:") {
				if m := taskIDText.FindStringSubmatch(t); m != nil {
					taskID = m[1]
				}
			}
		}
	}
	if scriptPath != "" {
		call.ScriptPath = scriptPath
		if call.Name == "" || len(call.Phases) == 0 {
			name, phases := workflowMeta(workflowScript(object{"scriptPath": scriptPath}))
			if call.Name == "" {
				call.Name = name
			}
			if len(call.Phases) == 0 {
				call.Phases = phases
			}
		}
	}
	if call.Name == "" && wfName != "" {
		call.Name = wfName
	}
	if summary != "" {
		call.Summary = summary
	}
	if prev, existed := f.workflowRuns[runID]; existed {
		if call.Name == "" {
			call.Name = prev.Name
		}
		if len(call.Phases) == 0 {
			call.Phases = prev.Phases
		}
		if call.ScriptPath == "" {
			call.ScriptPath = prev.ScriptPath
		}
		if call.Summary == "" {
			call.Summary = prev.Summary
		}
		if prev.TaskID != "" && prev.TaskID != taskID {
			delete(f.workflowTasks, prev.TaskID)
		}
	}
	if taskID != "" {
		call.TaskID = taskID
		if f.workflowTasks == nil {
			f.workflowTasks = map[string]string{}
		}
		f.workflowTasks[taskID] = runID
	}
	if call.At.IsZero() {
		call.At = at
	}
	if f.workflowRuns == nil {
		f.workflowRuns = map[string]claudeWorkflowCall{}
	}
	f.workflowRuns[runID] = call
	stateAt := at
	if call.At.After(stateAt) {
		stateAt = call.At
	}
	f.noteWorkflowState(runID, model.WorkflowRunning, stateAt)
}

func (f *claudeFile) noteWorkflowState(runID, status string, at time.Time) {
	if runID == "" || status == "" {
		return
	}
	if f.workflowStates == nil {
		f.workflowStates = map[string]claudeWorkflowState{}
	}
	cur := f.workflowStates[runID]
	if !at.Before(cur.At) {
		f.workflowStates[runID] = claudeWorkflowState{Status: status, At: at}
	}
}

func (f *claudeFile) settleWorkflowNotification(n claudeNotification, stamp time.Time) bool {
	if n.TaskID == "" {
		return false
	}
	runID := f.workflowTasks[n.TaskID]
	if runID == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(n.Status)) {
	case "completed":
		f.noteWorkflowState(runID, model.WorkflowCompleted, stamp)
	case "killed":
		f.noteWorkflowState(runID, model.WorkflowKilled, stamp)
	case "stopped", "failed", "error", "aborted", "cancelled", "canceled":
		f.noteWorkflowState(runID, model.WorkflowStopped, stamp)
	}
	return true
}

func (r *claudeWorkflowRun) noteMod(at time.Time) {
	if at.After(r.lastMod) {
		r.lastMod = at
	}
}

func (r *claudeWorkflowRun) noteTs(at time.Time) {
	if at.After(r.maxTs) {
		r.maxTs = at
	}
}

func (r *claudeWorkflowRun) see(id string) *workflowAgent {
	a := r.agents[id]
	if a == nil {
		a = &workflowAgent{}
		r.agents[id] = a
		r.order = append(r.order, id)
	}
	return a
}

func (r *claudeWorkflowRun) readJournal() error {
	visit := func(o object) {
		r.noteTs(when(o["timestamp"]))
		id := str(o["agentId"])
		if id == "" {
			return
		}
		a := r.see(id)
		typ := strings.ToLower(strings.TrimSpace(str(o["type"])))
		switch typ {
		case "started":
			a.label, a.phase = firstNonEmpty(str(o["label"]), a.label), firstNonEmpty(str(o["phase"]), a.phase)
			if a.state == "" {
				a.state = "started"
			}
		case "result", "failed", "error", "aborted", "cancelled", "canceled", "killed", "stopped", "skipped":
			a.state = typ
			if res, ok := o["result"]; ok && res != nil {
				if b, err := json.MarshalIndent(res, "", "  "); err == nil {
					a.result = string(b)
				}
			}
		}
	}
	err := r.journal.read(nil, visit)
	if errors.Is(err, errTruncated) {
		r.journal = jsonlFile{path: r.journal.path}
		for _, a := range r.agents {
			a.state = ""
		}
		err = r.journal.read(nil, visit)
	}
	if r.journal.identity != nil {
		r.noteMod(r.journal.identity.ModTime())
	}
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (r *claudeWorkflowRun) readSummary(path string, call claudeWorkflowCall) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			changed := r.stamp != "" || r.summary != nil
			r.stamp, r.summary = "", nil
			return changed, nil
		}
		return false, err
	}
	r.noteMod(info.ModTime())
	stamp := fmt.Sprintf("%d/%d", info.Size(), info.ModTime().UnixNano())
	if stamp == r.stamp {
		return false, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	var sum workflowSummary
	if err := json.Unmarshal(b, &sum); err != nil {
		return false, nil // still being written: read again once it changes
	}
	sum.Status = strings.ToLower(strings.TrimSpace(sum.Status))
	r.stamp, r.summary = stamp, &sum
	r.noteTs(sum.endedAt())
	if !r.summaryStale(call) {
		for _, p := range sum.Progress {
			if p.Type != "workflow_agent" || p.AgentID == "" {
				continue
			}
			a := r.see(p.AgentID)
			a.label, a.phase = firstNonEmpty(a.label, p.Label), firstNonEmpty(a.phase, p.PhaseTitle)
			if !isWorkflowAgentTerminal(a.state) {
				a.state = strings.ToLower(strings.TrimSpace(p.State))
			}
		}
	}
	return true, nil
}

// readMeta fills an agent the journal has not named yet from its meta.json.
func (r *claudeWorkflowRun) readMeta(dir, id string) {
	a := r.see(id)
	if a.label != "" || r.meta[id] {
		return
	}
	r.meta[id] = true
	var meta struct {
		Description string `json:"description"`
		Phase       string `json:"workflowPhase"`
	}
	if b, err := os.ReadFile(filepath.Join(dir, "agent-"+id+".meta.json")); err == nil && json.Unmarshal(b, &meta) == nil {
		a.label, a.phase = meta.Description, firstNonEmpty(a.phase, meta.Phase)
	}
}

func (r *claudeWorkflowRun) applyWorkflowAgentMeta(s *model.Snapshot, id, agent string) {
	r.applyWorkflowAgentMetaIndexed(s, nil, id, agent)
}

func (r *claudeWorkflowRun) applyWorkflowAgentMetaIndexed(s *model.Snapshot, agentIdx map[string]int, id, agent string) {
	var a *model.Agent
	if agentIdx != nil {
		if i, ok := agentIdx[agent]; ok {
			a = &s.Agents[i]
		}
	} else {
		a = agentByID(s, agent)
	}
	w := r.agents[agent]
	if a == nil || w == nil {
		return
	}
	a.Workflow, a.Phase = id, w.phase
	if w.label != "" {
		a.Name, a.Task = w.label, w.label
	}
	// An agent that returns structured output writes no closing
	// text; its journal result is what it handed back (FT70-03).
	if a.Reply == "" && w.result != "" {
		a.Reply, a.ReplyAt = w.result, a.Seen
	}
}

// readWorkflows reads every Workflow run of the session and adds the agents
// with a transcript as members of the lead.
func (c *claudeSession) readWorkflows(s *model.Snapshot, session string) {
	c.readWorkflowsIndexed(s, claudeBuildAgentIndex(s.Agents), session)
}

func (c *claudeSession) readWorkflowsIndexed(s *model.Snapshot, agentIdx map[string]int, session string) {
	root := filepath.Join(session, "subagents", "workflows")
	rootInfo, err := os.Stat(root)
	switch {
	case err == nil && rootInfo.IsDir():
		if !rootInfo.ModTime().Equal(c.wfRootMod) || c.wfRunIDs == nil {
			entries, readErr := os.ReadDir(root)
			if readErr != nil {
				if !os.IsNotExist(readErr) {
					s.Warnings = append(s.Warnings, "工作流记录："+readErr.Error())
				}
			} else {
				ids := make([]string, 0, len(entries))
				for _, e := range entries {
					if e.IsDir() && strings.HasPrefix(e.Name(), "wf_") {
						ids = append(ids, e.Name())
					}
				}
				c.wfRunIDs = ids
				c.wfRootMod = rootInfo.ModTime()
			}
		}
	case err == nil:
		c.wfRootMod, c.wfRunIDs = time.Time{}, nil
	case os.IsNotExist(err):
		c.wfRootMod, c.wfRunIDs = time.Time{}, nil
	default:
		s.Warnings = append(s.Warnings, "工作流记录："+err.Error())
	}
	seenID := make(map[string]bool, len(c.wfRunIDs)+len(c.main.workflowRuns))
	ids := make([]string, 0, len(c.wfRunIDs)+len(c.main.workflowRuns))
	for _, id := range c.wfRunIDs {
		if !seenID[id] {
			seenID[id] = true
			ids = append(ids, id)
		}
	}
	for id := range c.main.workflowRuns {
		if !seenID[id] {
			seenID[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	sort.Strings(ids)
	if agentIdx == nil {
		agentIdx = claudeBuildAgentIndex(s.Agents)
	}
	if c.runs == nil {
		c.runs = map[string]*claudeWorkflowRun{}
	}
	for _, id := range ids {
		if c.readContext != nil && c.readContext.Err() != nil {
			return
		}
		dir := filepath.Join(root, id)
		dirInfo, dirErr := os.Stat(dir)
		hasDir := dirErr == nil && dirInfo.IsDir()
		summaryPath := filepath.Join(session, "workflows", id+".json")
		r := c.runs[id]
		if r == nil {
			if !hasDir {
				if _, sumStatErr := os.Stat(summaryPath); sumStatErr != nil {
					continue
				}
			}
			r = &claudeWorkflowRun{id: id, journal: jsonlFile{path: filepath.Join(dir, "journal.jsonl")}, agents: map[string]*workflowAgent{}, meta: map[string]bool{}, firstSaw: time.Now()}
			if hasDir {
				r.noteMod(dirInfo.ModTime())
			}
			c.runs[id] = r
		}
		call, inMain := c.main.workflowRuns[id]
		if !call.At.IsZero() {
			if !r.callAt.IsZero() && call.At.After(r.callAt) {
				r.settled = false
				if r.stamp != "" {
					r.staleSummaryStamp = r.stamp
				}
			}
			r.callAt = call.At
		}
		summaryChanged, sumErr := r.readSummary(summaryPath, call)
		if sumErr != nil {
			s.Warnings = append(s.Warnings, "工作流 "+id+"："+sumErr.Error())
		}
		dirChanged := hasDir && (r.have == nil || !dirInfo.ModTime().Equal(r.dirMod))
		terminalSummary := r.summary != nil && !r.summaryStale(call) && r.summary.Status != "" && r.summary.Status != model.WorkflowRunning
		if r.settled && terminalSummary && !summaryChanged && !dirChanged && !r.journalChanged() {
			if !r.postExit {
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
			continue
		}
		r.settled = false
		if hasDir {
			r.noteMod(dirInfo.ModTime())
			if err := r.readJournal(); err != nil {
				s.Warnings = append(s.Warnings, "工作流 "+id+"："+err.Error())
			}
			if dirChanged {
				files, _ := os.ReadDir(dir)
				have := make(map[string]bool, len(files))
				for _, f := range files {
					if name := f.Name(); !f.IsDir() && strings.HasPrefix(name, "agent-") && strings.HasSuffix(name, ".jsonl") {
						have[strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), ".jsonl")] = true
						if info, infoErr := f.Info(); infoErr == nil {
							r.noteMod(info.ModTime())
						}
					}
				}
				r.have = have
				r.dirMod = dirInfo.ModTime()
				for agent := range have {
					r.readMeta(dir, agent)
				}
			}
			// Members in the run's own order, so they group by phase.
			for _, agent := range r.order {
				if !r.have[agent] {
					continue
				}
				if c.readContext != nil && c.readContext.Err() != nil {
					return
				}
				c.readSubIndexed(s, agentIdx, agent, filepath.Join(dir, "agent-"+agent+".jsonl"), r.dirMod)
				if c.readContext != nil && c.readContext.Err() != nil {
					return
				}
				if sub := c.subs[agent]; sub != nil {
					if sub.file.jsonl.identity != nil {
						r.noteMod(sub.file.jsonl.identity.ModTime())
					}
					r.noteTs(sub.file.maxTime)
					if !(sub.file.pastCutoff && !sub.file.seenAny) {
						r.applyWorkflowAgentMetaIndexed(s, agentIdx, id, agent)
					}
				}
			}
		}
		r.postExit = false
		if !c.before.IsZero() && !inMain {
			summaryAfter := r.summary != nil && r.summary.Start > 0 && time.UnixMilli(r.summary.Start).UTC().After(c.before)
			maxTsAfter := !r.maxTs.IsZero() && r.maxTs.After(c.before)
			allSubsUnseen := len(r.have) > 0
			for agent := range r.have {
				if sub := c.subs[agent]; sub != nil && sub.file.seenAny {
					allSubsUnseen = false
					break
				}
			}
			noEvidenceAfter := len(r.have) == 0 && (r.summary == nil || r.summary.Start == 0) && r.lastMod.After(c.before)
			if summaryAfter || maxTsAfter || allSubsUnseen || noEvidenceAfter {
				r.postExit = true
			}
		}
		r.settled = terminalSummary
	}
}

func isWorkflowHookTask(task HookBackgroundTask) bool {
	switch strings.ToLower(strings.TrimSpace(task.Type)) {
	case "workflow", "local_workflow":
		return true
	}
	return false
}

func workflowHookTerminalStatus(status string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed":
		return model.WorkflowCompleted, true
	case "killed":
		return model.WorkflowKilled, true
	case "stopped", "failed", "error", "aborted", "cancelled", "canceled":
		return model.WorkflowStopped, true
	}
	return "", false
}

// settleWorkflows runs after the hooks: the journal, transcript settlements,
// Stop hook background_tasks snapshots, and the summary decide how a run and
// its agents ended, and each run gets its phase, progress, and latest activity
// timestamp.
func (c *claudeSession) settleWorkflows(s *model.Snapshot, events []HookEvent) {
	var latestStop *HookEvent
	var latestEnd time.Time
	for i := range events {
		e := &events[i]
		if e.Event == "Stop" && e.AgentID == "" && e.Background != nil {
			if latestStop == nil || !e.Received.Before(latestStop.Received) {
				latestStop = e
			}
		}
		if (e.Event == "SessionEnd" || e.Event == interruptedEvent) && e.Received.After(latestEnd) {
			latestEnd = e.Received
		}
	}
	c.settleWorkflowsWithHookSummary(s, latestStop, latestEnd)
}

func (c *claudeSession) settleWorkflowsWithHookSummary(s *model.Snapshot, latestStop *HookEvent, latestEnd time.Time) {
	s.Workflows = nil
	var stopTasks map[string]HookBackgroundTask
	stopHasRunningWorkflow := false
	if latestStop != nil {
		stopTasks = make(map[string]HookBackgroundTask, len(*latestStop.Background))
		for _, task := range *latestStop.Background {
			if task.ID != "" {
				stopTasks[task.ID] = task
			}
			if isWorkflowHookTask(task) {
				if _, terminal := workflowHookTerminalStatus(task.Status); !terminal {
					stopHasRunningWorkflow = true
				}
			}
		}
	}

	seen := map[string]bool{}
	ids := make([]string, 0, len(c.runs)+len(c.main.workflowRuns))
	for id := range c.runs {
		seen[id] = true
		ids = append(ids, id)
	}
	for id := range c.main.workflowRuns {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		r := c.runs[id]
		if r != nil && r.postExit {
			continue
		}
		call := c.main.workflowRuns[id]
		w := model.Workflow{ID: id, Name: firstNonEmpty(call.Name, id), Status: model.WorkflowRunning, Phases: call.Phases, Started: call.At, Updated: call.At}
		if st, ok := c.main.workflowStates[id]; ok && st.Status != "" && !st.At.Before(w.Started) {
			w.Status = st.Status
			if st.At.After(w.Updated) {
				w.Updated = st.At
			}
		}
		if r != nil {
			if sum := r.summary; sum != nil && !r.summaryStale(call) {
				w.Name = firstNonEmpty(sum.Name, w.Name)
				w.Status = firstNonEmpty(sum.Status, w.Status)
				if len(sum.Phases) > 0 {
					w.Phases = nil
					for _, p := range sum.Phases {
						w.Phases = append(w.Phases, p.Title)
					}
				}
				if w.Started.IsZero() && sum.Start > 0 {
					w.Started = time.UnixMilli(sum.Start).UTC()
				}
			}
			if w.Started.IsZero() {
				if !r.lastMod.IsZero() {
					w.Started = r.lastMod
				} else {
					w.Started = r.firstSaw
				}
			}
			if r.lastMod.After(w.Updated) {
				w.Updated = r.lastMod
			}
			for _, agent := range r.order {
				a := r.agents[agent]
				w.Agents++
				switch a.state {
				case "result", "done":
					w.Done++
				case "failed", "error":
					w.Failed++
				}
				for i, title := range w.Phases {
					if title == a.phase && i+1 > w.Phase {
						w.Phase = i + 1
					}
				}
			}
		}
		// Reconcile running workflows against post-start Stop hook
		// background_tasks snapshots and session-end/interrupt hooks so
		// crashed workflows that never wrote a summary or task-notification
		// do not remain stuck Working indefinitely.
		if w.Status == model.WorkflowRunning && latestStop != nil && !w.Started.IsZero() && latestStop.Received.After(w.Started) {
			var task HookBackgroundTask
			var found bool
			if call.TaskID != "" {
				task, found = stopTasks[call.TaskID]
			}
			if !found {
				task, found = stopTasks[id]
			}
			if found {
				if terminal, ok := workflowHookTerminalStatus(task.Status); ok {
					w.Status = terminal
					if latestStop.Received.After(w.Updated) {
						w.Updated = latestStop.Received
					}
				}
			} else if call.TaskID != "" || !stopHasRunningWorkflow {
				w.Status = model.WorkflowStopped
				if latestStop.Received.After(w.Updated) {
					w.Updated = latestStop.Received
				}
			}
		}
		if w.Status == model.WorkflowRunning && !latestEnd.IsZero() && !w.Started.IsZero() && latestEnd.After(w.Started) {
			w.Status = model.WorkflowStopped
			if latestEnd.After(w.Updated) {
				w.Updated = latestEnd
			}
		}
		if w.Started.After(w.Updated) {
			w.Updated = w.Started
		}
		for i := range s.Agents {
			m := &s.Agents[i]
			if m.Workflow != id {
				continue
			}
			at := m.StatusAt
			for _, ts := range []time.Time{m.Seen, m.ActivityAt, m.HookAt} {
				if ts.After(at) {
					at = ts
				}
			}
			if at.After(w.Updated) {
				w.Updated = at
			}
			var agentState string
			if r != nil && r.agents[m.ID] != nil {
				agentState = r.agents[m.ID].state
			}
			switch strings.ToLower(strings.TrimSpace(agentState)) {
			case "result", "done":
				model.SetAgentStatus(m, model.Complete, at)
			case "failed", "error":
				model.SetAgentStatus(m, model.Failed, at)
			case "aborted", "cancelled", "canceled", "killed", "stopped", "skipped":
				model.SetAgentStatus(m, model.Stopped, at)
			default:
				// A completed run finishes its unfinished agents; any other
				// non-running terminal workflow status (killed, stopped,
				// failed, error, aborted, etc.) stops them so no active member
				// lingers after termination. While the workflow still runs and
				// the journal says "started", keep the member active even if
				// its subagent JSONL hit an intermediate end_turn.
				if w.Status == model.WorkflowCompleted && !m.Status.Ended() {
					model.SetAgentStatus(m, model.Complete, at)
				} else if w.Status != "" && w.Status != model.WorkflowRunning && !m.Status.Ended() {
					model.SetAgentStatus(m, model.Stopped, at)
				} else if w.Status == model.WorkflowRunning && agentState == "started" && !m.Interrupted && !m.Status.Ended() {
					model.SetAgentStatus(m, model.Active, at)
				}
			}
		}
		s.Workflows = append(s.Workflows, w)
	}
	sort.SliceStable(s.Workflows, func(i, j int) bool {
		if !s.Workflows[i].Started.Equal(s.Workflows[j].Started) {
			return s.Workflows[i].Started.Before(s.Workflows[j].Started)
		}
		return s.Workflows[i].ID < s.Workflows[j].ID
	})
}

// workflowRevision fingerprints the runs' journals, summaries and transcript settlements.
func (c *claudeSession) workflowRevision(b *strings.Builder) {
	ids := make([]string, 0, len(c.runs)+len(c.main.workflowStates))
	seen := map[string]bool{}
	for id, r := range c.runs {
		if r != nil && r.postExit {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	for id := range c.main.workflowStates {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		var off int64
		var stamp string
		if r := c.runs[id]; r != nil {
			off, stamp = r.journal.offset, r.stamp
		}
		st := c.main.workflowStates[id]
		fmt.Fprintf(b, "%s:%d/%s/%s;", id, off, stamp, st.Status)
	}
}
