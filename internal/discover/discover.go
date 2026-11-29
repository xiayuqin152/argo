// Package discover inspects a single git checkout directory (kind, branch,
// worktree identity) from the file system and labels the roots of a Workspace.
//
// A directory is a git checkout when it holds a ".git" directory or a ".git"
// file ("gitdir: ..."). No git process is started per directory.
package discover

import "errors"

// Root kinds.
const (
	KindMain     = "main"
	KindWorktree = "worktree"
	KindRepo     = "repo"
)

// ErrNotAllowed marks a path outside the permitted area (HTTP 403).
var ErrNotAllowed = errors.New("not allowed")

// Root is one labeled workspace root.
type Root struct {
	Path     string `json:"path"`               // absolute, symlinks resolved
	Name     string `json:"name"`               // display name
	Repo     string `json:"repo"`               // primary checkout path of the repository
	Kind     string `json:"kind"`               // main | worktree | repo
	Worktree string `json:"worktree,omitempty"` // worktree (task) name for kind "worktree"
}
