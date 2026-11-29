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
	Name   string
	Phases []string
	At     time.Time
}

type claudeWorkflowRun struct {
	id       string
	journal  jsonlFile
	agents   map[string]*workflowAgent
	order    []string // agent ids, first seen first
	meta     map[string]bool
	stamp    string // the summary file's size and mtime when read
	summary  *workflowSummary
	firstSaw time.Time
}

type workflowAgent struct {
	label, phase string
	state        string // journal started/result/failed, or the summary's done/error/progress/start
	result       string // the journal's result, indented JSON: what it handed back
}

type workflowSummary struct {
	Name     string                   `json:"workflowName"`
	Status   string                   `json:"status"`
	Start    int64                    `json:"startTime"`
	Phases   []struct{ Title string } `json:"phases"`
	Progress []struct {
		Type       string `json:"type"`
		Label      string `json:"label"`
		PhaseTitle string `json:"phaseTitle"`
		AgentID    string `json:"agentId"`
		State      string `json:"state"`
	} `json:"workflowProgress"`
}

// quoted is a JS string literal in any quote; RE2 has no back references,
// so each quote is its own group (quotedText picks the one that matched).
const quoted = `(?:'((?:[^'\\]|\\.)*)'|"((?:[^"\\]|\\.)*)"|` + "`([^`]*)`)"

var (
	metaName   = regexp.MustCompile(`\bname\s*:\s*` + quoted)
	metaPhases = regexp.MustCompile(`\bphases\s*:\s*\[`)
	metaTitle  = regexp.MustCompile(`\btitle\s*:\s*` + quoted)
	runIDText  = regexp.MustCompile(`Run ID: (wf_[A-Za-z0-9_-]+)`)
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
	f.workflowCalls[id] = claudeWorkflowCall{Name: name, Phases: phases, At: at}
}

// workflowStarted binds a Workflow call to the run its result names.
func (f *claudeFile) workflowStarted(callID, result string) {
	call, ok := f.workflowCalls[callID]
	if !ok {
		return
	}
	if m := runIDText.FindStringSubmatch(result); m != nil {
		if f.workflowRuns == nil {
			f.workflowRuns = map[string]claudeWorkflowCall{}
		}
		f.workflowRuns[m[1]] = call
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
		id := str(o["agentId"])
		if id == "" {
			return
		}
		a := r.see(id)
		switch str(o["type"]) {
		case "started":
			a.label, a.phase = firstNonEmpty(str(o["label"]), a.label), firstNonEmpty(str(o["phase"]), a.phase)
			if a.state == "" {
				a.state = "started"
			}
		case "result", "failed":
			a.state = str(o["type"])
			if r, ok := o["result"]; ok && r != nil {
				if b, err := json.MarshalIndent(r, "", "  "); err == nil {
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
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (r *claudeWorkflowRun) readSummary(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			r.stamp, r.summary = "", nil
			return nil
		}
		return err
	}
	stamp := fmt.Sprintf("%d/%d", info.Size(), info.ModTime().UnixNano())
	if stamp == r.stamp {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var sum workflowSummary
	if err := json.Unmarshal(b, &sum); err != nil {
		return nil // still being written: read again once it changes
	}
	r.stamp, r.summary = stamp, &sum
	for _, p := range sum.Progress {
		if p.Type != "workflow_agent" || p.AgentID == "" {
			continue
		}
		a := r.see(p.AgentID)
		a.label, a.phase = firstNonEmpty(a.label, p.Label), firstNonEmpty(a.phase, p.PhaseTitle)
		if a.state != "result" && a.state != "failed" {
			a.state = p.State
		}
	}
	return nil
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

// readWorkflows reads every Workflow run of the session and adds the agents
// with a transcript as members of the lead.
func (c *claudeSession) readWorkflows(s *model.Snapshot, session string) {
	root := filepath.Join(session, "subagents", "workflows")
	entries, err := os.ReadDir(root)
	if err != nil {
		if !os.IsNotExist(err) {
			s.Warnings = append(s.Warnings, "工作流记录："+err.Error())
		}
		return
	}
	if c.runs == nil {
		c.runs = map[string]*claudeWorkflowRun{}
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "wf_") {
			continue
		}
		id := e.Name()
		dir := filepath.Join(root, id)
		r := c.runs[id]
		if r == nil {
			r = &claudeWorkflowRun{id: id, journal: jsonlFile{path: filepath.Join(dir, "journal.jsonl")}, agents: map[string]*workflowAgent{}, meta: map[string]bool{}, firstSaw: time.Now()}
			c.runs[id] = r
		}
		if err := r.readJournal(); err != nil {
			s.Warnings = append(s.Warnings, "工作流 "+id+"："+err.Error())
		}
		if err := r.readSummary(filepath.Join(session, "workflows", id+".json")); err != nil {
			s.Warnings = append(s.Warnings, "工作流 "+id+"："+err.Error())
		}
		files, _ := os.ReadDir(dir)
		have := map[string]bool{}
		for _, f := range files {
			if name := f.Name(); !f.IsDir() && strings.HasPrefix(name, "agent-") && strings.HasSuffix(name, ".jsonl") {
				have[strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), ".jsonl")] = true
			}
		}
		for agent := range have {
			r.readMeta(dir, agent)
		}
		// Members in the run's own order, so they group by phase.
		for _, agent := range r.order {
			if !have[agent] {
				continue
			}
			c.readSub(s, agent, filepath.Join(dir, "agent-"+agent+".jsonl"))
			if a := agentByID(s, agent); a != nil {
				w := r.agents[agent]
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
		}
	}
}

// settleWorkflows runs after the hooks: the journal and the summary decide
// how a run's agents ended, and each run gets its phase and progress.
func (c *claudeSession) settleWorkflows(s *model.Snapshot) {
	s.Workflows = nil
	for id, r := range c.runs {
		call := c.main.workflowRuns[id]
		w := model.Workflow{ID: id, Name: firstNonEmpty(call.Name, id), Status: model.WorkflowRunning, Phases: call.Phases, Started: call.At}
		if sum := r.summary; sum != nil {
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
			w.Started = r.firstSaw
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
		for i := range s.Agents {
			m := &s.Agents[i]
			if m.Workflow != id {
				continue
			}
			at := m.StatusAt
			if m.Seen.After(at) {
				at = m.Seen
			}
			switch r.agents[m.ID].state {
			case "result", "done":
				model.SetAgentStatus(m, model.Complete, at)
			case "failed", "error":
				model.SetAgentStatus(m, model.Failed, at)
			default:
				// A killed run is stopped, not failed (FT99-01 ③).
				if w.Status == model.WorkflowKilled && !m.Status.Ended() {
					model.SetAgentStatus(m, model.Stopped, at)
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

// workflowRevision fingerprints the runs' journals and summaries.
func (c *claudeSession) workflowRevision(b *strings.Builder) {
	ids := make([]string, 0, len(c.runs))
	for id := range c.runs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		fmt.Fprintf(b, "%s:%d/%s;", id, c.runs[id].journal.offset, c.runs[id].stamp)
	}
}
