package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"

	"loom/internal/apierr"
	"loom/internal/gitx"
	"loom/internal/workspace"
	"loom/internal/worktrees"
	"loom/internal/worktreesetup"
)

// worktreeProtector is implemented by the editor, review, and extension features.
// The server discovers them through its existing registrars; worktrees itself
// stays independent of those packages.
type worktreeProtector interface {
	WorktreeProtection(context.Context, []string) map[string]worktrees.Protection
}

// ProtectWorktrees is the one non-Git keep snapshot: the manager, the
// worktree.protection control method and the in-process task/race removals all
// read it (M4). Paths are keyed exactly as requested.
func (s *Server) ProtectWorktrees(ctx context.Context, paths []string) map[string]worktrees.Protection {
	out := make(map[string]worktrees.Protection, len(paths))
	for _, path := range paths {
		out[path] = worktrees.Protection{}
	}
	for _, feature := range s.extras {
		p, ok := feature.(worktreeProtector)
		if !ok {
			continue
		}
		for path, got := range p.WorktreeProtection(ctx, paths) {
			cur := out[path]
			cur.Reasons = append(cur.Reasons, got.Reasons...)
			if got.Error != "" {
				if cur.Error != "" {
					cur.Error += "；"
				}
				cur.Error += got.Error
			}
			out[path] = cur
		}
	}
	return out
}

// Worktree management (docs/api.md v1.44): list every Git worktree of a
// Project's repositories and remove the safe ones. Discovery only reads
// repositories the user added to a Project; no directory is scanned.
// scanWorktreeOccupants keeps one scanner per daemon: the activity samples
// must outlive a single listing for the idle column to mean anything.
func (s *Server) scanWorktreeOccupants(ctx context.Context, roots []string, exclude []int) (map[string][]worktrees.Occupant, error) {
	s.worktreeOccupantsOnce.Do(func() {
		if s.worktreeOccupants == nil {
			s.worktreeOccupants = worktrees.NewOccupantScanner().Scan
		}
	})
	return s.worktreeOccupants(ctx, roots, exclude)
}

func (s *Server) worktreeService() *worktrees.Service {
	return worktrees.New(worktrees.Options{
		Store:        s.WS,
		Terminals:    s.worktreeTerminals,
		Occupants:    s.scanWorktreeOccupants,
		Protect:      s.ProtectWorktrees,
		SetupBusy:    worktreesetup.Busy, // BG3-03
		ReadStatus:   worktreesetup.ReadWorkTreeStatus,
		DetachShared: worktreesetup.DetachSharedLinks,
		// v1.43: every removal path (single, forced, safe batch and prune)
		// runs the configured archive command first and keeps the checkout on
		// failure; a successful removal releases the port segment.
		BeforeRemove: func(ctx context.Context, req worktrees.BeforeRemoveRequest) error {
			return worktreesetup.BeforeRemoveContext(ctx, req.Path)
		},
		AfterRemove: func(_ context.Context, req worktrees.BeforeRemoveRequest) {
			if err := worktreesetup.Release(req.Path); err != nil {
				log.Printf("worktrees: release %s: %v", req.Path, err)
			}
			// The views stop listing it before the removal answers (D65).
			s.linked.removed(req.Path)
		},
	})
}

// annotateWorktrees adds the v1.43 port segment and initialisation state to
// the listing. Main checkouts and manually created worktrees have no
// allocation, so their fields stay empty.
func annotateWorktreeEntries(res *worktrees.ListResult) {
	cache := map[string]worktreesetup.Config{}
	for i := range res.Worktrees {
		e := &res.Worktrees[i]
		if st, ok := worktreesetup.StatusForPath(e.Path); ok {
			e.PortRange, e.SetupState, e.SetupError = st.PortRange, st.State, st.Error
		}
		cfg, ok := cache[e.Repo]
		if !ok {
			if c, _, err := worktreesetup.LoadConfig(e.Repo); err == nil {
				cfg = c
			}
			cache[e.Repo] = cfg
		}
		e.ArchiveCommand = cfg.Archive
	}
}

func (s *Server) worktreeTerminals() ([]worktrees.Terminal, error) {
	list, err := s.PTY.List()
	if err != nil {
		return nil, err
	}
	matcher := s.newExternalWorkspaceMatcher()
	out := make([]worktrees.Terminal, 0, len(list))
	for _, info := range list {
		info = matcher.resolve(info, "")
		if info.External && info.WS == "" {
			continue
		}
		t := worktrees.Terminal{ID: info.ID, WS: info.WS, Title: info.Title, CWD: info.CWD, CwdNow: info.CwdNow, Alive: info.Alive, PID: info.PID}
		if m := agentOf(info); m != nil {
			t.AgentRun, t.AgentProfile = m.Run, m.Profile
		}
		out = append(out, t)
	}
	return out, nil
}

func (s *Server) registerWorktrees(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/worktrees", s.listWorktrees)
	mux.HandleFunc("GET /api/worktrees/precheck", s.worktreePrecheck)
	mux.HandleFunc("POST /api/projects/{id}/worktrees/remove", s.removeWorktree)
	mux.HandleFunc("POST /api/projects/{id}/worktrees/remove-safe", s.removeSafeWorktrees)
	mux.HandleFunc("POST /api/projects/{id}/worktrees/prune", s.pruneWorktrees)
	mux.HandleFunc("POST /api/projects/{id}/worktrees/rescued/checkout", s.checkoutRescued)
	mux.HandleFunc("POST /api/projects/{id}/worktrees/rescued/delete", s.deleteRescued)
	// External worktrees (2026-11-10): explicitly added scan roots and the one
	// worktree the user shows, adopts or hides there.
	mux.HandleFunc("POST /api/projects/{id}/worktrees/scan-roots", s.addWorktreeScanRoot)
	mux.HandleFunc("POST /api/projects/{id}/worktrees/scan-roots/remove", s.removeWorktreeScanRoot)
	mux.HandleFunc("POST /api/projects/{id}/worktrees/external", s.setExternalWorktree)
}

// listWorktrees serves ?project=<id> or ?project=all; an absent value also
// means all Projects.
func (s *Server) listWorktrees(w http.ResponseWriter, r *http.Request) {
	res, err := s.worktreeService().List(r.Context(), r.URL.Query().Get("project"))
	if err != nil {
		failWorktree(w, err)
		return
	}
	annotateWorktreeEntries(&res)
	writeJSON(w, http.StatusOK, res)
}

// worktreePrecheck is GET /api/worktrees/precheck?project=<id|all>[&base=<ref>]
// (featscan4 #5): read-only merge prediction (git merge-tree via a temporary
// object directory; no work tree, index or ref change) and same-file warnings
// across every worktree of the selected Project's repositories.
func (s *Server) worktreePrecheck(w http.ResponseWriter, r *http.Request) {
	base := r.URL.Query().Get("base")
	if strings.HasPrefix(base, "-") {
		writeError(w, http.StatusBadRequest, errors.New("base 不合法"))
		return
	}
	res, err := s.worktreeService().Precheck(r.Context(), r.URL.Query().Get("project"), base)
	if err != nil {
		failWorktree(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) removeWorktree(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path           string `json:"path"`
		Force          bool   `json:"force"`
		DeleteBranch   bool   `json:"deleteBranch"`
		ConfirmIgnored bool   `json:"confirmIgnored"`
		// The entry's fingerprint the user confirmed (BG2-01). Required with
		// force: a forced delete must name the state it may destroy.
		Fingerprint  string `json:"fingerprint"`
		ExpectedHead string `json:"expectedHead"`
		RequireStale bool   `json:"requireStale"`
		// IgnoreOccupants confirms that the user reviewed the external
		// normal/unknown processes in the entry and accepted deleting the
		// directory under them. An Agent is always refused.
		IgnoreOccupants bool `json:"ignoreOccupants"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Force && body.Fingerprint == "" {
		fail(w, invalid("强制删除需要带上确认时看到的状态（fingerprint），请刷新列表后重新确认"))
		return
	}
	res, err := s.worktreeService().Remove(r.Context(), worktrees.RemoveRequest{
		Project: r.PathValue("id"), Path: body.Path, Force: body.Force, DeleteBranch: body.DeleteBranch,
		ConfirmIgnored: body.ConfirmIgnored, Fingerprint: body.Fingerprint, ExpectedHead: body.ExpectedHead, RequireStale: body.RequireStale,
		IgnoreOccupants: body.IgnoreOccupants,
		// force is only accepted together with the fingerprint of the entry
		// the user saw, whose keepReasons are listed in the dialog: that is
		// the API's explicit confirmation of losing non-Git work too.
		IgnoreProtection: body.Force,
	})
	if err != nil {
		failWorktree(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) removeSafeWorktrees(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeleteBranch   bool              `json:"deleteBranch"`
		IncludeIgnored bool              `json:"includeIgnored"`
		StaleOnly      bool              `json:"staleOnly"`
		Paths          []string          `json:"paths"`
		ExpectedHeads  map[string]string `json:"expectedHeads"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	res, err := s.worktreeService().RemoveSafe(r.Context(), r.PathValue("id"), worktrees.BatchOptions{
		DeleteBranch: body.DeleteBranch, IncludeIgnored: body.IncludeIgnored, StaleOnly: body.StaleOnly, Paths: body.Paths, ExpectedHeads: body.ExpectedHeads,
	})
	if err != nil {
		failWorktree(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// checkoutRescued makes a worktree from a commit the confirmed prune saved
// (FT139-01): {repo, ref, commit, branch, path?} → {path}.
func (s *Server) checkoutRescued(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo   string `json:"repo"`
		Ref    string `json:"ref"`
		Commit string `json:"commit"`
		Branch string `json:"branch"`
		Path   string `json:"path"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	path, err := s.worktreeService().CheckoutRescued(r.Context(), worktrees.CheckoutRequest{
		Project: r.PathValue("id"), Repo: body.Repo, Ref: body.Ref, Commit: body.Commit, Branch: body.Branch, Path: body.Path,
	})
	if err != nil {
		failWorktree(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path})
}

// deleteRescued drops a saved commit (FT139-01): {repo, ref, commit}.
func (s *Server) deleteRescued(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo   string `json:"repo"`
		Ref    string `json:"ref"`
		Commit string `json:"commit"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if err := s.worktreeService().DeleteRescued(r.Context(), r.PathValue("id"), body.Repo, body.Ref, body.Commit); err != nil {
		failWorktree(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) pruneWorktrees(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Paths  []string `json:"paths"`
		Rescue []string `json:"rescue"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	res, err := s.worktreeService().Prune(r.Context(), worktrees.PruneRequest{Project: r.PathValue("id"), Paths: body.Paths, Rescue: body.Rescue})
	if err != nil {
		failWorktree(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// addWorktreeScanRoot is POST /api/projects/{id}/worktrees/scan-roots
// {path}: an explicitly selected directory Argo may read for external
// worktrees. Nothing below any other directory is read.
func (s *Server) addWorktreeScanRoot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	p, err := s.worktreeService().AddScanRoot(r.PathValue("id"), body.Path)
	if err != nil {
		failWorktree(w, err)
		return
	}
	// Workspace views gain the worktrees shown under this root; tell the pages
	// to re-read them (the same frame a changing repository sends).
	s.watches.NotifyWorktrees("")
	writeJSON(w, http.StatusOK, p)
}

// removeWorktreeScanRoot forgets one scan root; already shown or adopted
// worktrees stay selected.
func (s *Server) removeWorktreeScanRoot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	p, err := s.worktreeService().RemoveScanRoot(r.PathValue("id"), body.Path)
	if err != nil {
		failWorktree(w, err)
		return
	}
	s.watches.NotifyWorktrees("")
	writeJSON(w, http.StatusOK, p)
}

// setExternalWorktree is POST /api/projects/{id}/worktrees/external
// {path, state:"shown"|"hidden"|"adopted"}: the user's choice for one
// worktree found under a scan root. hidden forgets it; shown makes it a
// view-only workspace root; adopted also protects it from every Argo delete.
func (s *Server) setExternalWorktree(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path  string `json:"path"`
		State string `json:"state"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	p, err := s.worktreeService().SetExternal(r.Context(), r.PathValue("id"), body.Path, body.State)
	if err != nil {
		failWorktree(w, err)
		return
	}
	s.linked.invalidateExternal(p.ID, body.Path)
	s.watches.NotifyWorktrees("")
	writeJSON(w, http.StatusOK, p)
}

// failWorktree maps the package's refusals to statuses. ForceRequired keeps
// the full entry in the error body so the page can list exactly what a forced
// delete would lose.
func failWorktree(w http.ResponseWriter, err error) {
	var force *worktrees.ForceRequired
	var changed *worktrees.ChangedSinceConfirm
	var detailed worktrees.DetailedError
	var git *gitx.Error
	switch {
	case errors.As(err, &force):
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: force.Error(), Code: "force_required"}, map[string]any{"entry": force.Entry})
	case errors.As(err, &changed):
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: changed.Error(), Code: "worktree_changed"}, map[string]any{
			"entry": changed.Entry, "changed": true, "headChanged": changed.ExpectedHead != "",
			"expectedHead": changed.ExpectedHead, "actualHead": changed.ActualHead,
		})
	case errors.As(err, &detailed):
		// archive: the failed command, its exit code and log tail as fields.
		apierr.WriteBody(w, http.StatusConflict, apierr.BodyOf(err), map[string]any{"archive": detailed.Detail()})
	case errors.As(err, &git) && (git.Code() == "git_worktree_dirty" || git.Code() == "git_branch_in_use"):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, workspace.ErrNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, worktrees.ErrNotWorktree), errors.Is(err, worktrees.ErrNotExternal):
		writeError(w, http.StatusForbidden, err)
	case errors.Is(err, worktrees.ErrInvalid), errors.Is(err, workspace.ErrInvalid):
		writeError(w, http.StatusBadRequest, err)
	case errors.Is(err, worktrees.ErrMainCheckout), errors.Is(err, worktrees.ErrLocked),
		errors.Is(err, worktrees.ErrRunning), errors.Is(err, worktrees.ErrTerminalsFail),
		errors.Is(err, worktrees.ErrAdopted), errors.Is(err, worktrees.ErrProtection),
		errors.Is(err, worktrees.ErrTasksFail), errors.Is(err, worktrees.ErrNotStale), errors.Is(err, worktrees.ErrInitializing), errors.Is(err, worktrees.ErrSetupUnknown),
		errors.Is(err, worktrees.ErrRescueMoved), errors.Is(err, worktrees.ErrAdopted), errors.Is(err, workspace.ErrConflict):
		writeError(w, http.StatusConflict, err)
	default:
		log.Printf("worktrees: %v", err)
		writeError(w, http.StatusInternalServerError, err)
	}
}
