// Session export (FT17-02 「导出会话…」): one native conversation as turns,
// read from the whole transcript and masked with redact.Text (D79) before
// it leaves loomd, for the page to build its Markdown. The page previews
// it and saves it
// through 「下载到 Mac」, which fetches a file loomd writes with the
// previewed text (POST /api/exports, session_export_file.go). No sharing
// link: the file is the only copy that leaves the host.
package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/redact"
	"loom/internal/sessions"
)

const (
	// exportReadTimeout bounds reading one transcript from its start.
	exportReadTimeout = 20 * time.Second
	// exportMaxText bounds the text of the turns returned; older turns past
	// it are left out and counted in Earlier.
	exportMaxText = 8 << 20
)

var errExportSlow = errors.New("会话太长，20 秒内没有读完；请改用「最近 N 轮」或在终端里查看")

// beforeSessionExport lets a test change the transcript between lookup and read.
var beforeSessionExport = func(sessions.Session) {}

type exportView struct {
	Engine string `json:"engine"`
	ID     string `json:"id,omitempty"`
	Title  string `json:"title,omitempty"`
	CWD    string `json:"cwd,omitempty"`
	// Run is the Argo run of the session (its newest one), whose FT17-01
	// summary leads the export; empty for a session Argo never ran.
	Run   string       `json:"run,omitempty"`
	Turns []exportTurn `json:"turns"`
	// Earlier counts the oldest turns left out by the size bound; Skipped
	// the records too large to read.
	Earlier int `json:"earlier"`
	Skipped int `json:"skipped"`
	// Masked says redact.Text changed some text.
	Masked bool `json:"masked"`

	// titleMasked records whether an explicit title was already redacted before
	// writeExport. autoTitle defers automatic title formatting until writeExport
	// has read the unmasked turns so credentials are masked before truncation.
	titleMasked bool
	autoTitle   *exportAutoTitle
}

type exportAutoTitle struct {
	session     bool
	firstPrompt string
	legacyTitle string
	created     time.Time
	project     string
	prefix      string
}

func (a *exportAutoTitle) resolve(turns []exportTurn) (title string, masked bool) {
	if a.session {
		raw := firstExportPrompt(turns)
		if raw == "" && strings.TrimSpace(a.firstPrompt) != "" {
			raw = a.firstPrompt
		}
		var theme string
		if raw != "" {
			m := redact.Text(raw)
			masked = m != raw
			theme = model.Clip(sessions.PromptTheme(m), 40)
		} else if a.legacyTitle != "" {
			m := redact.Text(a.legacyTitle)
			masked = m != a.legacyTitle
			theme = m
		}
		title = model.FormatAutoTitle(theme, a.created, a.project, time.Local)
		if a.prefix != "" {
			title = a.prefix + " · " + title
		}
		return title, masked
	}
	var raw string
	for _, t := range turns {
		if strings.TrimSpace(t.Prompt) == "" {
			continue
		}
		m := redact.Text(t.Prompt)
		if candidate := providers.LatestPromptTitle(m, nil); candidate != "" {
			masked = m != t.Prompt
			raw = candidate
			break
		}
	}
	if raw == "" && a.firstPrompt != "" {
		m := redact.Text(a.firstPrompt)
		masked = m != a.firstPrompt
		raw = m
	}
	return model.FormatAutoTitle(raw, a.created, a.project, time.Local), masked
}

func firstExportPrompt(turns []exportTurn) string {
	for _, t := range turns {
		if strings.TrimSpace(t.Prompt) != "" {
			return t.Prompt
		}
	}
	return ""
}

func setSessionExportTitle(v *exportView, sess sessions.Session, run model.Manifest, hasRun bool, worker sessionWorker, project string) {
	if title := strings.TrimSpace(run.Title); hasRun && title != "" {
		masked := redact.Text(title)
		v.Title, v.titleMasked = masked, masked != title
		return
	}
	if sess.CustomTitle != "" {
		masked := redact.Text(sess.CustomTitle)
		v.Title, v.titleMasked = masked, masked != sess.CustomTitle
		return
	}
	if sess.NativeTitle != "" {
		masked := redact.Text(sess.NativeTitle)
		v.Title, v.titleMasked = masked, masked != sess.NativeTitle
		return
	}
	var prefix string
	if sess.Kind == sessions.KindHeadless && sess.NativeTitle == "" {
		prefix = programTitlePrefix(sess.CWD, worker.worktree)
	}
	v.autoTitle = &exportAutoTitle{
		session:     true,
		firstPrompt: sess.FirstPrompt,
		legacyTitle: sess.Title,
		created:     sess.Created,
		project:     project,
		prefix:      prefix,
	}
}

func setAgentExportTitle(v *exportView, m model.Manifest, snap model.Snapshot, lead model.Agent, project string) {
	if model.OneLine(m.Title) != "" {
		masked := redact.Text(m.Title)
		v.Title, v.titleMasked = model.OneLine(masked), masked != m.Title
		return
	}
	if model.TitleLine(snap.Title) != "" {
		masked := redact.Text(snap.Title)
		v.Title, v.titleMasked = model.TitleLine(masked), masked != snap.Title
		return
	}
	v.autoTitle = &exportAutoTitle{
		firstPrompt: lead.Task,
		created:     titleCreated(m, snap),
		project:     project,
	}
	v.Title, v.titleMasked = v.autoTitle.resolve(nil)
}

// exportTurn is one user prompt and what followed it until the next one.
// A conversation's records before its first prompt form a turn without one.
type exportTurn struct {
	Offset int64        `json:"offset"` // the prompt record, for 「从这条起」
	At     time.Time    `json:"at,omitzero"`
	Prompt string       `json:"prompt"`
	By     string       `json:"by,omitempty"` // "argo": Argo typed it (FT50-01)
	Reason string       `json:"reason,omitempty"`
	Error  string       `json:"error,omitempty"`
	Items  []exportItem `json:"items"`
}

// exportItem is a message (Role and its text) or a tool call (Tool: the
// call as the activity line names it, with its result when the CLI
// recorded one).
type exportItem struct {
	Role string `json:"role,omitempty"`
	Text string `json:"text"`
	Tool bool   `json:"tool,omitempty"`
	// Command is the shell command of a tool call whose text describes it
	// (「跑测试 ./...」); empty when the text is the command itself.
	Command string `json:"command,omitempty"`
	Ended   bool   `json:"ended,omitempty"`
	Failed  bool   `json:"failed,omitempty"`
}

// sessionExport is GET /api/sessions/{id}/export?ws=&engine= (历史会话).
func (s *Server) sessionExport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	engine := q.Get("engine")
	if engine != "" && engine != "claude" && engine != "codex" {
		writeError(w, http.StatusBadRequest, errors.New("engine 只能是 claude 或 codex"))
		return
	}
	sess, ok, err := s.lookupSession(r.Context(), engine, r.PathValue("id"), q.Get("profile"), q.Get("source"))
	if err != nil {
		fail(w, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("没有这个会话"))
		return
	}
	if newSessionScope(ws).context(sess.CWD) == "" {
		writeError(w, http.StatusNotFound, errors.New("这个会话的工作目录不在当前工作区"))
		return
	}
	newest, err := newestRunsBySession()
	if err != nil {
		fail(w, err)
		return
	}
	key := sessionHomeKey(sess.Engine, sess.ID, sess.Home)
	run, hasRun := newest[key]
	var worker sessionWorker
	if sessionTitleNeedsWorker(sess, run, hasRun) {
		worker = sessionWorkers()[key]
	}
	v := exportView{Engine: sess.Engine, ID: sess.ID, CWD: sess.CWD}
	setSessionExportTitle(&v, sess, run, hasRun, worker, s.projectNameForWorkspace(ws))
	if hasRun {
		v.Run = run.ID
	}
	beforeSessionExport(sess)
	s.writeExport(w, r, v, sess)
}

// agentExport is GET /api/agents/{run}/export (the Agent's session pane):
// the transcript the run reads now.
func (s *Server) agentExport(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := s.agentViewTerminal(run); err != nil {
		agentFail(w, err)
		return
	}
	v, source, err := s.agents.exportSource(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	if source == "" {
		writeError(w, http.StatusNotFound, errors.New("这个 Agent 还没有原生会话记录"))
		return
	}
	s.writeExport(w, r, v, sessions.Session{Engine: v.Engine, Transcript: source})
}

// A released run can keep its last snapshot while a new binding is on disk.
// Always take the session ID and the file from the same observed lead.
func (h *agentHub) exportSource(run string) (exportView, string, error) {
	e, err := h.load(run)
	if err != nil {
		return exportView{}, "", err
	}
	defer e.mu.Unlock()
	if len(e.snap.Agents) == 0 {
		return exportView{}, "", nil
	}
	m, lead := e.manifest, e.snap.Agents[0]
	var project string
	if h.s != nil {
		project = h.s.projectName(m.WorkspaceID)
	}
	v := exportView{Engine: m.Profile.Engine, ID: lead.ID, CWD: m.CWD, Run: m.ID}
	setAgentExportTitle(&v, m, e.snap, lead, project)
	return v, lead.Source, nil
}

func (s *Server) writeExport(w http.ResponseWriter, r *http.Request, v exportView, sess sessions.Session) {
	ctx, cancel := context.WithTimeout(r.Context(), exportReadTimeout)
	defer cancel()
	records, skipped, err := sess.ReadAll(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		writeError(w, http.StatusRequestEntityTooLarge, errExportSlow)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	v.Skipped = skipped
	v.Turns = exportTurns(records)
	if v.Run != "" {
		markAutoTurns(v.Run, v.Turns)
	}
	titleMasked := v.titleMasked
	if v.autoTitle != nil {
		v.Title, titleMasked = v.autoTitle.resolve(v.Turns)
	}
	if m := redact.Text(v.Title); m != v.Title {
		v.Title, titleMasked = m, true
	}
	v.Masked = maskTurns(v.Turns) || titleMasked
	v.Turns, v.Earlier = boundTurns(v.Turns, exportMaxText)
	writeJSON(w, http.StatusOK, v)
}

// maskTurns masks every prompt and item in place; the raw text never
// reaches the page.
func maskTurns(turns []exportTurn) bool {
	masked := false
	mask := func(s *string) {
		if m := redact.Text(*s); m != *s {
			*s, masked = m, true
		}
	}
	for i := range turns {
		mask(&turns[i].Prompt)
		mask(&turns[i].Error)
		for j := range turns[i].Items {
			mask(&turns[i].Items[j].Text)
			mask(&turns[i].Items[j].Command)
		}
	}
	return masked
}

// exportTurns splits the records at each user prompt. A message the CLI
// recorded twice under one native id is kept once. A result can arrive
// several turns later, even after the same tool ID and label were reused.
func exportTurns(records []sessions.ExportRecord) []exportTurn {
	turns := []exportTurn{}
	seen := map[string]bool{}
	results := make(map[*model.ToolCall]bool)
	for _, rec := range records {
		for _, result := range rec.Results {
			if result.Call != nil {
				results[result.Call] = result.Failed
			}
		}
	}
	cur := func() *exportTurn {
		if len(turns) == 0 {
			turns = append(turns, exportTurn{Items: []exportItem{}})
		}
		return &turns[len(turns)-1]
	}
	for _, rec := range records {
		for _, e := range rec.Entries {
			if e.NativeID != "" {
				key := e.Role + "\x00" + e.NativeID + "\x00" + e.Text
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			if e.Role == "user" {
				turns = append(turns, exportTurn{Offset: rec.Offset, At: e.Time, Prompt: model.Clean(e.Text), Items: []exportItem{}})
				continue
			}
			t := cur()
			t.Items = append(t.Items, exportItem{Role: e.Role, Text: model.Clean(e.Text)})
		}
		for i, st := range rec.Steps {
			t := cur()
			it := exportItem{Tool: true, Text: st.Text}
			it.Failed, it.Ended = results[st.Call]
			if c := rec.Commands[i]; c != "" && "$ "+model.OneLine(c) != st.Text {
				it.Command = c
			}
			t.Items = append(t.Items, it)
		}
	}
	return turns
}

// markAutoTurns labels the prompts Argo typed itself into run (FT50-01).
func markAutoTurns(run string, turns []exportTurn) {
	inputs, err := store.ReadAutoInputs(run)
	if err != nil || len(inputs) == 0 {
		if err != nil {
			log.Printf("session export auto inputs %s: %v", run, err)
		}
		return
	}
	entries := make([]model.Entry, len(turns))
	for i, t := range turns {
		entries[i] = model.Entry{Time: t.At, Text: t.Prompt}
	}
	for i, e := range model.MarkAutoTurns(entries, inputs) {
		if e.Auto != nil {
			turns[i].By, turns[i].Reason, turns[i].Error = "argo", e.Auto.Reason, e.Auto.Error
		}
	}
}

// boundTurns keeps the newest turns whose text fits in max bytes; earlier
// is the number left out. The newest turn is always kept.
func boundTurns(turns []exportTurn, max int) (kept []exportTurn, earlier int) {
	size := 0
	for i := len(turns) - 1; i >= 0; i-- {
		n := len(turns[i].Prompt)
		for _, it := range turns[i].Items {
			n += len(it.Text)
		}
		if size+n > max && i < len(turns)-1 {
			return turns[i+1:], i + 1
		}
		size += n
	}
	return turns, 0
}
