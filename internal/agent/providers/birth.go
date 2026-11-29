package providers

import "time"

// FileBirth is when the file at path was created (statx btime on Linux,
// st_birthtime on macOS); ok false where the filesystem keeps none.
func FileBirth(path string) (time.Time, bool) { return fileBirth(path) }
