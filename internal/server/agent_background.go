package server

// 「后台 N」 opened (FT120-01): which background commands an Agent left
// running, for how long, and the last lines of their output. Claude names
// each command's output file in the call's result; the parser keeps it only
// inside this user's Claude temp directory under the run's own session
// (providers.claudeTaskOutput). Reading is read-only, from the end of the
// file, never through a symlink. There is no 「停掉」: Argo has no process id
// for these commands and does not guess one.
//
//	GET /api/agents/{run}/background                → {commands: [bgCommand]}
//	GET /api/agents/{run}/background/{id}/output    → {text, truncated}

import (
	"errors"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/model"
)

const (
	bgTailBytes = 4 << 10 // what a row's last lines are read from
	bgTailLines = 3
	bgFullBytes = 1 << 20 // what the viewer shows: the last 1 MB
)

type bgCommand struct {
	ID          string    `json:"id"`
	Description string    `json:"description"`
	Started     time.Time `json:"started"`
	Seconds     int       `json:"seconds"`
	Output      bool      `json:"output"`         // its output file can be read
	Tail        []string  `json:"tail,omitempty"` // its last non-empty lines
	Note        string    `json:"note,omitempty"` // why the output cannot be shown
}

// bgCommandList is every member's live background commands, oldest first.
func bgCommandList(agents []model.Agent, now time.Time) []bgCommand {
	out := []bgCommand{}
	for _, a := range agents {
		for id, t := range a.Background {
			c := bgCommand{ID: id, Description: t.Description, Started: t.Started, Seconds: int(now.Sub(t.Started) / time.Second)}
			if t.Output != "" {
				if text, _, err := bgCommandOutput(t.Output, bgTailBytes); err != nil {
					c.Note = "读不到输出：" + err.Error()
				} else {
					c.Output, c.Tail = true, bgLastLines(text, bgTailLines)
				}
			}
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Started.Equal(out[j].Started) {
			return out[i].Started.Before(out[j].Started)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// bgCommandOutput is the last max bytes of a regular output file, from its
// first whole line, without terminal controls; truncated when it started
// later than the file does.
func bgCommandOutput(path string, limit int64) (string, bool, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return "", false, err
	}
	if !st.Mode().IsRegular() {
		return "", false, errors.New("不是普通文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	start := max(0, st.Size()-limit)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "", false, err
	}
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return "", false, err
	}
	if start > 0 {
		// The window starts inside a line (maybe inside a character).
		if i := strings.IndexByte(string(b), '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return model.Clean(string(b)), start > 0, nil
}

// bgLastLines is the last n non-empty lines of text.
func bgLastLines(text string, n int) []string {
	var out []string
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		if l := strings.TrimRight(lines[i], " \t\r"); strings.TrimSpace(l) != "" {
			out = append([]string{l}, out...)
		}
	}
	return out
}

// bgCommandTasks is the run's live background commands by id.
func (s *Server) bgCommandTasks(run string) (map[string]model.BackgroundTask, []model.Agent, error) {
	e, err := s.agents.load(run)
	if err != nil {
		return nil, nil, err
	}
	agents := append([]model.Agent(nil), e.snap.Agents...)
	e.mu.Unlock()
	tasks := map[string]model.BackgroundTask{}
	for _, a := range agents {
		for id, t := range a.Background {
			tasks[id] = t
		}
	}
	return tasks, agents, nil
}

func (s *Server) agentBackground(w http.ResponseWriter, r *http.Request) {
	_, agents, err := s.bgCommandTasks(r.PathValue("run"))
	if err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"commands": bgCommandList(agents, time.Now())})
}

func (s *Server) agentBackgroundOutput(w http.ResponseWriter, r *http.Request) {
	tasks, _, err := s.bgCommandTasks(r.PathValue("run"))
	if err != nil {
		agentFail(w, err)
		return
	}
	t, ok := tasks[r.PathValue("id")]
	if !ok || t.Output == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "这个后台命令没有可读的输出"})
		return
	}
	text, cut, err := bgCommandOutput(t.Output, bgFullBytes)
	if err != nil {
		fail(w, invalid("读不到输出：%v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": text, "truncated": cut})
}

// bgCommandNames is what the card names of the run's background commands
// (FT120-02): the first described ones, oldest first (tie-broken by id so
// parallel same-timestamp launches keep a deterministic order and never flap
// unmanagedFingerprint). It reads no output.
func bgCommandNames(agents []model.Agent) []string {
	type item struct {
		id   string
		task model.BackgroundTask
	}
	byID := map[string]model.BackgroundTask{}
	for _, a := range agents {
		for id, t := range a.Background {
			if t.Description == "" {
				continue
			}
			if prev, ok := byID[id]; !ok || t.Started.Before(prev.Started) {
				byID[id] = t
			}
		}
	}
	tasks := make([]item, 0, len(byID))
	for id, t := range byID {
		tasks = append(tasks, item{id: id, task: t})
	}
	sort.Slice(tasks, func(i, j int) bool {
		if !tasks[i].task.Started.Equal(tasks[j].task.Started) {
			return tasks[i].task.Started.Before(tasks[j].task.Started)
		}
		return tasks[i].id < tasks[j].id
	})
	var out []string
	for _, it := range tasks[:min(len(tasks), 3)] {
		out = append(out, model.Clip(model.OneLine(it.task.Description), 80))
	}
	return out
}
