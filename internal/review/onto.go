package review

import (
	"context"
	"errors"
	"os"

	"loom/internal/workspace"
)

// Onto is where a thread written on an older commit sits in a newer one
// (RV-09): after the branch or the MR moved on, a comment on the previous
// head is shown on the current head when its code is still there. It is
// for display only and never stored; the thread keeps its own version
// (publishing to an MR still requires the MR's version, RV-14).
type Onto struct {
	Ref       string `json:"ref"`
	StartLine int    `json:"startLine"`
	EndLine   int    `json:"endLine"`
	Outdated  bool   `json:"outdated"` // the code is no longer in onto
}

// listedNote is a thread as GET /api/review/notes?onto= lists it.
type listedNote struct {
	Note
	Onto *Onto `json:"onto,omitempty"`
}

// notesOnto maps the new-side threads written on an ancestor commit of
// onto (a full commit id) onto that commit's content.
func notesOnto(ctx context.Context, ws workspace.Workspace, repo, onto string, list []Note) ([]listedNote, error) {
	if !fullSha.MatchString(onto) || !hasCommit(ctx, repo, onto) {
		return nil, invalid("onto 必须是本地存在的完整提交 id")
	}
	ancestor := map[string]bool{}
	files := map[string][]string{}
	out := make([]listedNote, len(list))
	for i, n := range list {
		out[i].Note = n
		if n.Side != SideNew || n.Ref == onto || !fullSha.MatchString(n.Ref) {
			continue
		}
		up, ok := ancestor[n.Ref]
		if !ok {
			_, err := git(ctx, repo, "merge-base", "--is-ancestor", n.Ref, onto)
			up = err == nil
			ancestor[n.Ref] = up
		}
		if !up {
			continue
		}
		lines, ok := files[n.Path]
		if !ok {
			var err error
			if lines, err = fileLines(ctx, ws, repo, onto, n.Path); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					files[n.Path] = nil
					continue
				}
				lines = []string{} // deleted in onto: outdated
			}
			files[n.Path] = lines
		}
		if lines == nil {
			continue
		}
		start, end, found := Relocate(lines, n)
		out[i].Onto = &Onto{Ref: onto, StartLine: start, EndLine: end, Outdated: !found}
	}
	return out, nil
}
