// Package wsdata is the contract between deleting a workspace and the
// features that keep data under its id (FT15-01: checkpoints, Agent
// downloads). Deleting moves that data into a backup directory instead of
// removing it (D68); restoring moves it back; only purging an old backup
// deletes anything.
package wsdata

import "context"

// Summary is what one owner holds for a workspace, for the confirmation.
type Summary struct {
	Count int `json:"count"`
	// Bytes is the space the items use; -1 when it was not measured in time.
	Bytes int64 `json:"bytes"`
	// Keys identify the items so the server notices a plan that changed
	// between the confirmation and the deletion. Not sent to the page.
	Keys []string `json:"-"`
}

// Owner keeps data under a workspace id. BackupData and RestoreData are
// inverses: each leaves nothing half-moved when it returns an error.
type Owner interface {
	// Kind names the data in the plan ("checkpoints", "downloads").
	Kind() string
	Summary(ctx context.Context, ws string) (Summary, error)
	// BackupData moves ws's data into dir. name is the backup's unique
	// name, for data that must stay outside dir (checkpoint refs).
	BackupData(ws, dir, name string) error
	RestoreData(ws, dir string) error
	// PurgeData deletes what a backup in dir keeps alive outside dir; the
	// caller removes dir afterwards.
	PurgeData(ws, dir string) error
}
