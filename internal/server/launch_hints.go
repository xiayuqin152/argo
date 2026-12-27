package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/tpsmeter"
)

// GET /api/agents/launch-hints?ws=<id> is what the ＋ menu writes next to its
// rows, read once when the menu opens (no polling):
//   - checkouts (FT33-01): for each root of the workspace, the live Agents
//     and unfinished background tasks of any workspace whose working
//     directory is inside that checkout and that may write;
//   - clis (FT21-01): per profile name, how many Agents and tasks are working
//     now, how many Agents' latest failure in the last hour came from the
//     model service, and the model and end-to-end speed of the last 15
//     minutes from the transcripts this daemon can attribute to the CLI.
//
// Read only: nothing here locks a checkout or refuses a launch.
type launchHints struct {
	Checkouts map[string][]checkoutUser `json:"checkouts"`
	CLIs      map[string]*cliHint       `json:"clis"`
}

type checkoutUser struct {
	Run      string `json:"run,omitempty"`
	Task     string `json:"task,omitempty"`
	WS       string `json:"ws,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	Title    string `json:"title"`
}

type cliHint struct {
	Working  int     `json:"working"`
	Upstream int     `json:"upstream"`
	Model    string  `json:"model,omitempty"`
	Rate     float64 `json:"rate,omitempty"` // output t/s, Σ output ÷ Σ call time
	Requests int     `json:"requests,omitempty"`

	modelAt        time.Time
	output, second float64
}

const (
	hintSpeedWindow    = 15 * time.Minute
	hintUpstreamWindow = time.Hour
)

func (s *Server) launchHints(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	terms, err := s.agentTerminals()
	if err != nil {
		fail(w, err)
		return
	}
	roots := make([]string, 0, len(ws.Roots))
	for _, root := range ws.Roots {
		roots = append(roots, root.Path)
	}
	where := newCheckouts(roots)
	out := launchHints{Checkouts: map[string][]checkoutUser{}, CLIs: map[string]*cliHint{}}
	cli := func(name string) *cliHint {
		h := out.CLIs[name]
		if h == nil {
			h = &cliHint{}
			out.CLIs[name] = h
		}
		return h
	}
	// sessions maps a native session id to the profile that runs it, for
	// attributing transcripts (their file names carry the session id).
	sessions := map[string]string{}
	now := time.Now()
	wait := now.Add(firstLoadWait)
	for run, info := range terms {
		if !s.agents.ensureLoadedBy(run, wait) {
			continue
		}
		v, err := s.agents.team(run, info.ID)
		if err != nil {
			continue
		}
		live, working, upstream := cardLoad(v, now)
		if !live {
			continue
		}
		h := cli(v.Profile)
		if working {
			h.Working++
		}
		if upstream {
			h.Upstream++
		}
		m, err := store.Manifest(run)
		if err == nil {
			if id := store.CurrentSession(m); id != "" {
				sessions[id] = v.Profile
			}
		}
		// A read-only launch (FT8-03) does not write; an unreadable
		// manifest counts as one that may.
		if root := where.of(v.CWD); root != "" && (err != nil || m.Autonomy != model.AutonomyReadonly) {
			out.Checkouts[root] = append(out.Checkouts[root], checkoutUser{Run: run, WS: info.WS, Terminal: info.ID, Title: v.Title})
		}
	}
	if tasks, _, err := s.tasks.list(); err == nil {
		names := profileNames()
		for _, t := range tasks {
			if t.Ended() {
				continue
			}
			name := t.Profile
			if name == "" {
				name = names[t.CLI]
			}
			if name == "" {
				name = t.CLI
			}
			if t.Status == providers.TaskRunning || t.Status == providers.TaskStarting {
				cli(name).Working++
			}
			if t.Autonomy != providers.AutonomyReadonly {
				if root := where.of(t.Workdir); root != "" {
					out.Checkouts[root] = append(out.Checkouts[root], checkoutUser{Task: t.ID, Title: t.Name})
				}
			}
			if t.SessionID != "" {
				sessions[t.SessionID] = name
			}
		}
	}
	if s.TPS != nil && len(sessions) > 0 {
		for _, src := range s.TPS.Sources(hintSpeedWindow) {
			name := sessionProfile(src, sessions)
			if name == "" {
				continue // a transcript no Agent or task of ours wrote
			}
			h := cli(name)
			if src.Model != "" && src.ModelAt.After(h.modelAt) {
				h.Model, h.modelAt = src.Model, src.ModelAt
			}
			h.output += float64(src.Output)
			h.second += src.Seconds
			h.Requests += src.Requests
		}
	}
	for _, h := range out.CLIs {
		if h.second > 0 {
			h.Rate = float64(int(h.output/h.second*10+0.5)) / 10
		}
	}
	writeConditionalJSON(w, r, out)
}

// cardLoad: live is a run whose CLI still runs (an upstream failure leaves
// it running); working is a turn in progress; upstream is a live run whose
// latest failure, within the last hour, came from the model service.
func cardLoad(v teamView, now time.Time) (live, working, upstream bool) {
	if v.ExitCode != nil || v.EndReason != "" || v.Status == model.Complete || v.Status == model.Stopped {
		return false, false, false
	}
	return true, v.State == state.Working, v.Upstream && !v.ErrorAt.IsZero() && now.Sub(v.ErrorAt) <= hintUpstreamWindow
}

// sessionProfile is the profile whose session wrote src: Claude names a
// transcript <session>.jsonl (a sub-agent's lives under <session>/), Codex
// rollout-<time>-<session>.jsonl. Ids shorter than a UUID's first group are
// not trusted to be unique.
func sessionProfile(src tpsmeter.SourceStat, sessions map[string]string) string {
	for id, name := range sessions {
		if len(id) >= 8 && strings.Contains(src.Source, id) {
			return name
		}
	}
	return ""
}

func profileNames() map[string]string {
	names := map[string]string{}
	profiles, err := providers.CachedCatalog()
	if err != nil {
		return names
	}
	for _, p := range profiles {
		names[p.Command] = p.Name
	}
	return names
}

// checkouts finds the workspace root a directory belongs to. Both sides are
// compared after resolving symlinks (/home/u → /real/home/u), the deepest
// root wins, and a directory inside a nested checkout (a linked worktree
// under the repository that is not itself a root) belongs to none.
type checkouts struct {
	roots []checkoutRoot
}

type checkoutRoot struct{ path, real string }

func newCheckouts(paths []string) checkouts {
	var c checkouts
	for _, p := range paths {
		c.roots = append(c.roots, checkoutRoot{path: p, real: resolvedDir(p)})
	}
	return c
}

func (c checkouts) of(dir string) string {
	if dir == "" {
		return ""
	}
	real := resolvedDir(dir)
	best := -1
	for i, r := range c.roots {
		if (real == r.real || strings.HasPrefix(real, r.real+string(filepath.Separator))) && (best < 0 || len(r.real) > len(c.roots[best].real)) {
			best = i
		}
	}
	if best < 0 {
		return ""
	}
	root := c.roots[best].real
	for d := real; d != root && len(d) > len(root); d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return "" // another checkout nested in this one
		}
	}
	return c.roots[best].path
}

func resolvedDir(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}
