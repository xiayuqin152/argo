package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// jobCommandsView is GET /api/agents/job-commands?ws=&job= (FT40-03): the
// instance commands every Agent of the workspace ran on one diagnosis job,
// merged by time. Each run's lead transcript is read the way FT40-01 reads
// one (providers.ClaudeInstanceCommands), when the list is opened; texts are
// masked in loomd the same way.
type jobCommandsView struct {
	Job      string       `json:"job"`
	Commands []jobCommand `json:"commands"`
	// Runs is how many runs were read; Cut how many older ones were not
	// (over maxJobRuns); Unsupported how many are of an engine whose
	// transcript is not read.
	Runs        int      `json:"runs"`
	Cut         int      `json:"cut"`
	Unsupported int      `json:"unsupported"`
	Masked      int      `json:"masked"`
	Omitted     int      `json:"omitted"`
	Warnings    []string `json:"warnings,omitempty"`
}

type jobCommand struct {
	providers.InstanceCommand
	Run   string `json:"run"`
	Agent string `json:"agent"`
	Live  bool   `json:"live,omitempty"`
}

// A run counts while its terminal is alive and for jobWindow after its
// launch ended; the newest maxJobRuns of them are read.
const jobWindow = 24 * time.Hour

var maxJobRuns = 50

var jobID = regexp.MustCompile(`^[0-9]{1,20}$`)

type jobRun struct {
	m    model.Manifest
	live bool
	at   time.Time // now for a live run, else when its launch ended
}

// jobRuns are the workspace's runs that count, newest first. live holds the
// runs with an alive terminal in ws.
func jobRuns(ws string, live map[string]bool, now time.Time) ([]jobRun, error) {
	runs, err := store.List()
	if err != nil {
		return nil, err
	}
	var out []jobRun
	var ended []model.Manifest
	for _, m := range runs {
		switch {
		case live[m.ID]:
			out = append(out, jobRun{m: m, live: true, at: now})
		case m.WorkspaceID == ws:
			ended = append(ended, m)
		}
	}
	for i, rt := range store.ReadLaunchRuntimes(ended) {
		// A launch without a recorded end is either running elsewhere or was
		// never recorded; neither is "ended within the window".
		if end := rt.EndTime(); !end.IsZero() && now.Sub(end) <= jobWindow {
			out = append(out, jobRun{m: ended[i], at: end})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].at.Equal(out[j].at) {
			return out[i].at.After(out[j].at)
		}
		return out[i].m.Created.After(out[j].m.Created)
	})
	return out, nil
}

func (s *Server) jobCommands(ws, job string) (jobCommandsView, error) {
	terms, err := s.agentTerminals()
	if err != nil {
		return jobCommandsView{}, err
	}
	live := map[string]bool{}
	for run, info := range terms {
		if info.WS == ws && info.Alive {
			live[run] = true
		}
	}
	runs, err := jobRuns(ws, live, time.Now())
	if err != nil {
		return jobCommandsView{}, err
	}
	v := jobCommandsView{Job: job, Commands: []jobCommand{}}
	var claude []jobRun
	for _, r := range runs {
		if r.m.Profile.Engine != "claude" {
			v.Unsupported++
			continue
		}
		claude = append(claude, r)
	}
	if len(claude) > maxJobRuns {
		v.Cut = len(claude) - maxJobRuns
		claude = claude[:maxJobRuns]
	}
	v.Runs = len(claude)
	results := make([]jobFound, len(claude))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(len(claude), 8) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				results[i] = s.agents.jobCommandsOf(claude[i], job)
			}
		}()
	}
	for i := range claude {
		next <- i
	}
	close(next)
	wg.Wait()
	for _, r := range results {
		v.Commands = append(v.Commands, r.cmds...)
		if r.warning != "" {
			v.Warnings = append(v.Warnings, r.warning)
		}
	}
	sort.SliceStable(v.Commands, func(i, j int) bool { return v.Commands[i].At.Before(v.Commands[j].At) })
	cmds := make([]*providers.InstanceCommand, len(v.Commands))
	for i := range v.Commands {
		cmds[i] = &v.Commands[i].InstanceCommand
	}
	v.Masked, v.Omitted = maskCommands(cmds)
	return v, nil
}

type jobFound struct {
	cmds    []jobCommand
	warning string
}

// jobCommandsOf reads one run's calls on job, each named after the run.
func (h *agentHub) jobCommandsOf(r jobRun, job string) (out jobFound) {
	path := providers.ClaudeRunTranscript(r.m)
	if path == "" {
		return out
	}
	list, warning, err := providers.ClaudeInstanceCommands(path)
	if errors.Is(err, os.ErrNotExist) { // no first message yet
		return out
	}
	name := h.jobAgentName(r, path)
	if err != nil {
		out.warning = fmt.Sprintf("%s：%v", name, err)
		return out
	}
	if warning != "" {
		out.warning = fmt.Sprintf("%s：%s", name, warning)
	}
	for _, c := range list {
		if c.JobID == job {
			out.cmds = append(out.cmds, jobCommand{InstanceCommand: c, Run: r.m.ID, Agent: name, Live: r.live})
		}
	}
	return out
}

// jobAgentName is the title a live run shows; an ended run is no longer in
// the hub, so its manual title, else the session title in its transcript.
func (h *agentHub) jobAgentName(r jobRun, path string) string {
	if r.live {
		return h.titleOf(r.m.ID)
	}
	for _, t := range []string{model.OneLine(r.m.Title), providers.ClaudeTailTitle(path), r.m.Profile.Name} {
		if t != "" {
			return t
		}
	}
	return r.m.ID
}

func (s *Server) agentJobCommands(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	job := q.Get("job")
	if !jobID.MatchString(job) {
		fail(w, invalid("job 需要是诊断任务的数字编号"))
		return
	}
	v, err := s.jobCommands(ws.ID, job)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
