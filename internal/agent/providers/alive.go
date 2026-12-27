package providers

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// wrapperProcess is the pointer-free identity cached from a run's runtime.json.
type wrapperProcess struct {
	PID          int
	ProcessStart string
	TerminalID   string
	Exited       bool
}

func (w wrapperProcess) alive() bool {
	return !w.Exited && w.PID > 0 && w.ProcessStart != "" && ProcessStart(w.PID) == w.ProcessStart
}

const runtimeWrapperCacheCap = 4096

type runtimeWrapperEntry struct {
	stamp string
	proc  wrapperProcess
}

var wrapperProcessCache = struct {
	sync.Mutex
	byPath map[string]runtimeWrapperEntry
}{byPath: map[string]runtimeWrapperEntry{}}

// readWrapperProcessCached returns run's wrapper process identity, reusing the
// parsed value while runtime.json's stat stamp is unchanged. Missing,
// non-regular, unreadable, or corrupt files are never cached and preserve
// store.ReadWrapperProcess's error types (including *store.CorruptError).
func readWrapperProcessCached(run string) (wrapperProcess, error) {
	dir, err := store.Dir(run)
	if err != nil {
		return wrapperProcess{}, err
	}
	path := filepath.Join(dir, "runtime.json")
	info, err := os.Stat(path)
	if err != nil {
		wrapperProcessCache.Lock()
		delete(wrapperProcessCache.byPath, path)
		wrapperProcessCache.Unlock()
		if errors.Is(err, os.ErrNotExist) {
			return wrapperProcess{}, err
		}
		rt, readErr := store.ReadWrapperProcess(run)
		if readErr != nil {
			return wrapperProcess{}, readErr
		}
		return wrapperProcess{PID: rt.PID, ProcessStart: rt.ProcessStart, TerminalID: rt.TerminalID, Exited: rt.Exited != nil}, nil
	}
	if !info.Mode().IsRegular() {
		wrapperProcessCache.Lock()
		delete(wrapperProcessCache.byPath, path)
		wrapperProcessCache.Unlock()
		rt, readErr := store.ReadWrapperProcess(run)
		if readErr != nil {
			return wrapperProcess{}, readErr
		}
		return wrapperProcess{PID: rt.PID, ProcessStart: rt.ProcessStart, TerminalID: rt.TerminalID, Exited: rt.Exited != nil}, nil
	}
	stamp := taskFileStamp(info)
	wrapperProcessCache.Lock()
	if ent, ok := wrapperProcessCache.byPath[path]; ok && ent.stamp == stamp {
		proc := ent.proc
		wrapperProcessCache.Unlock()
		return proc, nil
	}
	wrapperProcessCache.Unlock()

	rt, err := store.ReadWrapperProcess(run)
	if err != nil {
		wrapperProcessCache.Lock()
		delete(wrapperProcessCache.byPath, path)
		wrapperProcessCache.Unlock()
		return wrapperProcess{}, err
	}
	proc := wrapperProcess{PID: rt.PID, ProcessStart: rt.ProcessStart, TerminalID: rt.TerminalID, Exited: rt.Exited != nil}
	wrapperProcessCache.Lock()
	if len(wrapperProcessCache.byPath) >= runtimeWrapperCacheCap {
		clear(wrapperProcessCache.byPath)
	}
	wrapperProcessCache.byPath[path] = runtimeWrapperEntry{stamp: stamp, proc: proc}
	wrapperProcessCache.Unlock()
	return proc, nil
}

// RunProcessAlive reports whether run's `loomd _agent` wrapper, and so its
// CLI, still runs, from any launch. PID plus its kernel start identity guards
// against PID reuse; a manifest's new launch never releases a living wrapper's
// session. An Exited record or missing kernel identity means no live wrapper.
func RunProcessAlive(run string) bool {
	rt, err := readWrapperProcessCached(run)
	return err == nil && rt.alive()
}

func wrapperProcessAlive(rt model.Runtime) bool {
	return rt.Exited == nil && rt.PID > 0 && rt.ProcessStart != "" && ProcessStart(rt.PID) == rt.ProcessStart
}
