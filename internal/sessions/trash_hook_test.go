package sessions

// Keep the reviewer's original string-based probe byte-for-byte unchanged.
// This test-only adapter passes the real, pinned locations to the new syscall
// seam; it never implements or substitutes a production filesystem operation.
var trashLinkRecord func(string, string) error
var trashHookPaths map[string]recordPath

func init() {
	realRename := trashRenameRecord
	trashLinkRecord = func(source, destination string) error {
		return realRename(trashHookPaths[source], trashHookPaths[destination])
	}
	trashRenameRecord = func(source, destination recordPath) error {
		saved := trashHookPaths
		trashHookPaths = map[string]recordPath{source.path: source, destination.path: destination}
		defer func() { trashHookPaths = saved }()
		return trashLinkRecord(source.path, destination.path)
	}
}
