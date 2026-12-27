package workspace

import (
	"fmt"
	"time"
)

// Workspace manual statuses. The empty status is a deliberate unset value:
// workspaces are not required to join the board workflow.
const (
	StatusTodo       = "todo"
	StatusInProgress = "in-progress"
	StatusInReview   = "in-review"
	StatusCompleted  = "completed"
)

// ValidStatus reports whether status is one of the user-selected values or the
// empty, unset value. Agent/MR derived states intentionally use other fields.
func ValidStatus(status string) bool {
	switch status {
	case "", StatusTodo, StatusInProgress, StatusInReview, StatusCompleted:
		return true
	}
	return false
}

// SetStatus changes only the workspace's user-owned status. No Agent event,
// checkout watcher or MR reader calls this method; completion hints in the UI
// never persist a transition by themselves.
func (s *Store) SetStatus(id, status string) (Workspace, error) {
	if !ValidStatus(status) {
		return Workspace{}, fmt.Errorf("%w：人工状态必须是 todo、in-progress、in-review、completed 或空字符串", ErrInvalid)
	}
	f, unlock, err := s.beginViewUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	for i := range f.Workspaces {
		w := &f.Workspaces[i]
		if w.ID != id {
			continue
		}
		w.Status = status
		w.Updated = time.Now().UTC()
		if err := s.write(f); err != nil {
			return Workspace{}, err
		}
		return f.workspace(*w)
	}
	return Workspace{}, ErrNotFound
}
