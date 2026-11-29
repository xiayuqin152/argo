package worktrees

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"sort"

	"loom/internal/paths"
	"loom/internal/worktrees/protection"
)

// The non-Git snapshot lives in a leaf package so the task providers can read
// the same state as the manager (M4); these aliases keep the manager's API.
type (
	KeepItem         = protection.KeepItem
	KeepReason       = protection.KeepReason
	Protection       = protection.Protection
	ProtectionReader = protection.ProtectionReader
)

// PathKey is the same canonical comparison key used for Git worktree and task
// associations, including symlinked parents of stale records.
func PathKey(path string) string { return paths.Canonical(path) }

// protectionKey is how a ProtectionReader names a path: exactly the string it
// was asked about. Request and lookup must use the same spelling — reading the
// answer back under the canonical path silently dropped the keep reasons of a
// checkout recorded through a symlink.
func protectionKey(path string) string { return filepath.Clean(path) }

// protectionRevision makes non-Git state part of Entry.Fingerprint. A comment
// written, an editor made dirty, or a newly visible tab after confirmation then
// has exactly the same delete-nothing behaviour as a new commit or file write.
func protectionRevision(p Protection) string {
	type item struct{ Label, Stamp string }
	type reason struct {
		Kind, Label, Stamp string
		Items              []item
	}
	rows := make([]reason, 0, len(p.Reasons))
	for _, r := range p.Reasons {
		rrow := reason{Kind: r.Kind, Label: r.Label, Stamp: r.Stamp}
		for _, it := range r.Items {
			rrow.Items = append(rrow.Items, item{it.Label, it.Stamp})
		}
		sort.Slice(rrow.Items, func(i, j int) bool {
			if rrow.Items[i].Label != rrow.Items[j].Label {
				return rrow.Items[i].Label < rrow.Items[j].Label
			}
			return rrow.Items[i].Stamp < rrow.Items[j].Stamp
		})
		rows = append(rows, rrow)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Kind != rows[j].Kind {
			return rows[i].Kind < rows[j].Kind
		}
		if rows[i].Label != rows[j].Label {
			return rows[i].Label < rows[j].Label
		}
		return rows[i].Stamp < rows[j].Stamp
	})
	b, _ := json.Marshal(struct {
		Reasons []reason `json:"reasons"`
		Error   string   `json:"error"`
	}{rows, p.Error})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
