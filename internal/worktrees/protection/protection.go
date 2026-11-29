// Package protection is the read-only, non-Git keep state of a worktree. It
// lives apart from package worktrees so the task providers, which worktrees
// itself imports, can carry the same snapshot without an import cycle: the
// task and race removal paths must read exactly the state the manager reads
// (M4).
package protection

import (
	"context"
	"strings"
)

// KeepItem is one concrete piece of non-Git work a removal would abandon.
// Stamp identifies its version for the existing removal fingerprint; it is not
// duplicated in the JSON shown by the page.
type KeepItem struct {
	Label string `json:"label"`
	Stamp string `json:"-"`
}

// KeepReason groups non-Git work by kind: editor, review, link or context.
type KeepReason struct {
	Kind  string     `json:"kind"`
	Label string     `json:"label"`
	Items []KeepItem `json:"items,omitempty"`
	Stamp string     `json:"-"`
}

// Protection is the on-demand, read-only snapshot for one worktree. Error is
// fail-closed: an editor or notes store whose state cannot be read never turns
// into permission to delete.
type Protection struct {
	Reasons []KeepReason `json:"reasons,omitempty"`
	Error   string       `json:"error,omitempty"`
}

// ProtectionReader collects only the requested paths. Implementations must not
// scan directories or refresh external platforms; they read existing bridge,
// notes, binding and layout state on demand.
type ProtectionReader func(context.Context, []string) map[string]Protection

// maxListedItems bounds the concrete items named per reason; the label already
// carries the total.
const maxListedItems = 10

// Lines describes each reason and the concrete items it covers, for a refusal
// that must list what a forced removal would lose.
func (p Protection) Lines() []string {
	out := make([]string, 0, len(p.Reasons))
	for _, r := range p.Reasons {
		line := r.Label
		if len(r.Items) > 0 {
			labels := make([]string, 0, len(r.Items))
			for _, it := range r.Items {
				labels = append(labels, it.Label)
				if len(labels) == maxListedItems {
					break
				}
			}
			line += "（" + strings.Join(labels, "、")
			if len(r.Items) > len(labels) {
				line += "…"
			}
			line += "）"
		}
		out = append(out, line)
	}
	return out
}
