package server

import (
	"path/filepath"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/hostres"
	"loom/internal/ptyd"
)

// ProcOwners lists what this loomd started, for the monitor's 「资源」 tab
// (U166): workspaces, live ptyd terminals (Agent terminals carry their run)
// and running background tasks. A task's workspace is its leader run's
// terminal workspace, else the deepest workspace root holding its workdir;
// none of it is guessed from process names.
func (s *Server) ProcOwners() (hostres.ProcOwners, error) {
	var o hostres.ProcOwners
	list, err := s.WS.List()
	if err != nil {
		return o, err
	}
	projects := map[string]string{}
	liveWorkspaces := map[string]bool{}
	if ps, err := s.WS.Projects(); err == nil {
		for _, p := range ps {
			projects[p.ID] = p.Name
		}
	}
	for _, w := range list {
		liveWorkspaces[w.ID] = true
		ow := hostres.OwnerWorkspace{ID: w.ID, Name: w.Name, Project: projects[w.ProjectID]}
		for _, r := range w.Roots {
			ow.Roots = append(ow.Roots, r.Path)
		}
		o.Workspaces = append(o.Workspaces, ow)
	}
	terms, err := s.PTY.List()
	if err != nil {
		return o, err
	}
	runWS := map[string]string{}
	for _, t := range terms {
		if !t.Alive || t.External {
			continue
		}
		ot := hostres.OwnerTerminal{ID: t.ID, WS: t.WS, Title: t.Title, PID: t.PID, Orphan: terminalOrphan(t, liveWorkspaces)}
		if m := agentOf(t); m != nil {
			ot.Run = m.Run
			runWS[m.Run] = t.WS
		}
		o.Terminals = append(o.Terminals, ot)
	}
	tasks, _, err := s.tasks.list()
	if err != nil {
		return o, err
	}
	type wsRootForm struct {
		wsID string
		root string
	}
	var resolvedRoots []wsRootForm
	for _, t := range tasks {
		if t.Status != providers.TaskRunning {
			continue
		}
		ws := runWS[t.Run]
		if ws == "" && t.Workdir != "" {
			if resolvedRoots == nil {
				resolvedRoots = make([]wsRootForm, 0, len(o.Workspaces)*2)
				for _, w := range o.Workspaces {
					for _, root := range w.Roots {
						for _, r := range pathForms(root) {
							resolvedRoots = append(resolvedRoots, wsRootForm{wsID: w.ID, root: r})
						}
					}
				}
			}
			dirs := pathForms(t.Workdir)
			best, depth := "", -1
			for _, rf := range resolvedRoots {
				for _, d := range dirs {
					if (d == rf.root || strings.HasPrefix(d, rf.root+string(filepath.Separator))) && len(rf.root) > depth {
						best, depth = rf.wsID, len(rf.root)
					}
				}
			}
			ws = best
		}
		o.Tasks = append(o.Tasks, hostres.OwnerTask{ID: t.ID, Name: t.Name, WS: ws,
			PID: t.PID, Start: t.ProcessStart, RunnerPID: t.RunnerPID, RunnerStart: t.RunnerStart})
	}
	return o, nil
}

// terminalOrphan is deliberately conservative: a valid workspace owns every
// terminal it can restore, even when no window is open. Only a plain live
// terminal whose workspace is gone and which has no attached window is an
// orphan. Managed Agents always need their own named confirmation.
func terminalOrphan(t ptyd.Info, live map[string]bool) bool {
	return t.Alive && !t.External && !live[t.WS] && t.Clients == 0 && agentOf(t) == nil
}

// workspaceOfPath is the workspace with the deepest root holding dir. Both
// sides are compared with symlinks resolved too (macOS /tmp is
// /private/tmp), and by path elements, never as a glob or a name prefix.
func workspaceOfPath(list []hostres.OwnerWorkspace, dir string) string {
	if dir == "" {
		return ""
	}
	dirs := pathForms(dir)
	best, depth := "", -1
	for _, w := range list {
		for _, root := range w.Roots {
			for _, r := range pathForms(root) {
				for _, d := range dirs {
					if (d == r || strings.HasPrefix(d, r+string(filepath.Separator))) && len(r) > depth {
						best, depth = w.ID, len(r)
					}
				}
			}
		}
	}
	return best
}

// pathForms is p cleaned and, when it exists, with its symlinks resolved.
func pathForms(p string) []string {
	clean := filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(clean); err == nil && real != clean {
		return []string{clean, real}
	}
	return []string{clean}
}
