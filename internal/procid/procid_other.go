//go:build !linux && !darwin

package procid

import (
	"context"
	"errors"
	"time"
)

// Supported reports that this platform can observe processes. Loom has
// implementations for Linux and Darwin; a build on another platform must not
// silently pretend process identity exists.
func Supported() bool { return false }

func Start(int) string                   { return "" }
func readEnvironment(int) ([]byte, bool) { return nil, false }
func Args(int) []string                  { return nil }
func UID(int) (uint32, bool)               { return 0, false }
func StatMeta(int) (Info, bool)            { return Info{}, false }
func Stat(int) (Info, bool)                { return Info{}, false }
func TakeTreeSnapshot() TreeSnapshot       { return TreeSnapshot{} }
func Tree(int) []int                       { return nil }
func StartedAt(int) (time.Time, bool)      { return time.Time{}, false }
func StartedAtToken(string) (time.Time, bool) { return time.Time{}, false }
func Started(string) (time.Time, bool)     { return time.Time{}, false }
func Cwd(int) string                                                { return "" }
func FDs(int) []string                                              { return nil }
func Observe(int) (string, string, []string, bool)                  { return "", "", nil, false }
func ObserveFDs(int) (string, string, []string, bool, bool)         { return "", "", nil, false, false }
func Zombie(int) bool                                               { return false }

type Listing struct {
	PIDs []int
	Step int64
}

func PIDs() (Listing, bool)                     { return Listing{}, false }
func PIDsBetween(int, int, int64) ([]int, bool) { return nil, false }
func Exists(int) bool                           { return false }
func LastPID() (int, bool)                      { return 0, false }
func Read(int, func(Info) bool) (Info, bool)    { return Info{}, false }

// SnapshotProcesses reports that this platform cannot observe processes.
func SnapshotProcesses(context.Context) (Snapshot, error) {
	return Snapshot{}, errors.New("这个平台不能读取本地进程")
}
