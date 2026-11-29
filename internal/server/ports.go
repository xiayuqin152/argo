package server

import (
	"errors"
	"net/http"
	"path/filepath"

	"loom/internal/ports"
	"loom/internal/worktreesetup"
)

type workspacePortsView struct {
	Ports []workspacePort `json:"ports"`
	// Ephemeral is the kernel :0 range (BG228-01): the page keeps random
	// test listeners in it out of the 「起了服务」 toast. Absent when unknown.
	Ephemeral *ports.Range `json:"ephemeral,omitempty"`
	// Unowned (FT57-03) are the user's listeners no terminal could be found
	// for (?unowned=1, at most ports.MaxUnowned of UnownedTotal), present only
	// where this host has no systemd user scopes (ports.Result).
	Unowned      []ports.Unowned `json:"unowned,omitempty"`
	UnownedTotal int             `json:"unownedTotal,omitempty"`
}

// workspacePort is a listening port plus the Argo worktree whose segment it
// falls in (v1.43). Ports outside every segment carry neither field.
type workspacePort struct {
	ports.Port
	Worktree     string `json:"worktree,omitempty"`
	WorktreeName string `json:"worktreeName,omitempty"`
	PortRange    string `json:"portRange,omitempty"`
}

func annotateWorktrees(found []ports.Port) []workspacePort {
	allocs, _ := worktreesetup.ListAllocations()
	out := make([]workspacePort, len(found))
	for i, p := range found {
		v := workspacePort{Port: p}
		for _, a := range allocs {
			if a.Port > 0 && p.Port >= a.Port && p.Port < a.Port+worktreesetup.SegmentSize {
				v.Worktree, v.WorktreeName, v.PortRange = a.Worktree, filepath.Base(a.Worktree), a.PortRange
				break
			}
		}
		out[i] = v
	}
	return out
}

// workspacePorts lists the TCP ports listening in this workspace's
// terminals. It scans on demand; nothing here changes a process. The scan
// covers every live terminal, so a listener of another workspace's terminal
// is never counted as nobody's.
func (s *Server) workspacePorts(w http.ResponseWriter, r *http.Request) {
	wsID := r.PathValue("id")
	if _, err := s.workspaceOf(wsID); err != nil {
		fail(w, err)
		return
	}
	list, err := s.PTY.List()
	if err != nil {
		fail(w, err)
		return
	}
	matcher := s.newExternalWorkspaceMatcher()
	terminals := make([]ports.Terminal, 0, len(list))
	mine := map[string]bool{}
	for _, info := range list {
		if info.Alive && info.PID > 0 {
			info = matcher.resolve(info, wsID)
			if info.External && info.WS == "" {
				continue
			}
			terminals = append(terminals, ports.Terminal{ID: info.ID, WS: info.WS, Title: info.Title, PID: info.PID})
			mine[info.ID] = info.WS == wsID
		}
	}
	res, err := s.portScanner.Scan(terminals, r.URL.Query().Get("unowned") == "1")
	if err != nil {
		if errors.Is(err, ports.ErrUnsupported) {
			writeError(w, http.StatusNotImplemented, err)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	found := []ports.Port{}
	for _, p := range res.Ports {
		if mine[p.Terminal] {
			found = append(found, p)
		}
	}
	view := workspacePortsView{Ports: annotateWorktrees(found), Unowned: res.Unowned, UnownedTotal: res.UnownedTotal}
	if r, ok := ports.EphemeralRange(); ok {
		view.Ephemeral = &r
	}
	writeJSON(w, http.StatusOK, view)
}
