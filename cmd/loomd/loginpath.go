package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"loom/internal/hostenv"
	"loom/internal/loginenv"
)

// loginPathEvery is how often the watcher looks for changed startup files. The
// check is loginenv.Snapshot.Changed, a stat of the rc files, not a shell run:
// an unchanged rc costs nothing however long serve runs.
const loginPathEvery = 30 * time.Second

const loginPathCacheVersion = 1

type loginPathCache struct {
	Version int    `json:"version"`
	Stamp   string `json:"stamp"`
	Path    string `json:"path"`
}

func loginPathCachePath() (string, error) {
	if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
		if !filepath.IsAbs(xdg) {
			return "", errors.New("XDG_CACHE_HOME must be absolute")
		}
		return filepath.Join(xdg, "loom", "loginpath.json"), nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "loom", "loginpath.json"), nil
}

func readLoginPathCache(path string) (loginPathCache, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return loginPathCache{}, false
	}
	var c loginPathCache
	if err := json.Unmarshal(b, &c); err != nil {
		return loginPathCache{}, false
	}
	if c.Version != loginPathCacheVersion || c.Stamp == "" || c.Path == "" {
		return loginPathCache{}, false
	}
	return c, true
}

func writeLoginPathCache(path string, c loginPathCache) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	c.Version = loginPathCacheVersion
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".loginpath-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// loginPath gives this process the user's login-shell PATH: the login shell's
// entries first, then the PATH the process started with, each directory once,
// with hostenv's tool directories still the fallback (U175). serve starts it in
// the background, so a slow or hanging rc file never delays the daemon, and a
// later snapshot refresh rewrites the process PATH without a restart.
// Everything that reads os.Getenv("PATH") or resolves through exec.LookPath
// afterwards sees it: the CLI detection (CLIDirs), checks, and the children
// the process starts.
type loginPath struct {
	snap      *loginenv.Snapshot
	own       string // PATH before any merge, after hostenv.EnsureToolPath
	every     time.Duration
	cachePath string
	ready     chan struct{} // nil when the disk cache seeded PATH synchronously

	mu          sync.Mutex
	cur         string
	cachedStamp string
	cachedPath  string
	stop        chan struct{}
	done        chan struct{}
}

// startLoginPath starts the watcher with the normal refresh interval.
func startLoginPath(snap *loginenv.Snapshot) *loginPath {
	return startLoginPathEvery(snap, loginPathEvery)
}

// startLoginPathEvery is startLoginPath with a shorter interval for tests.
func startLoginPathEvery(snap *loginenv.Snapshot, every time.Duration) *loginPath {
	own := os.Getenv("PATH")
	cachePath, _ := loginPathCachePath()
	l := &loginPath{
		snap:      snap,
		own:       own,
		every:     every,
		cachePath: cachePath,
		cur:       own,
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	if cachePath != "" {
		if cached, ok := readLoginPathCache(cachePath); ok && cached.Stamp == snap.Stamp() {
			l.cachedStamp = cached.Stamp
			l.cachedPath = cached.Path
			l.applyPath(cached.Path)
		}
	}
	if l.cachedPath == "" {
		l.ready = make(chan struct{})
	}
	// A capture someone else needed anyway (an Agent launch through
	// s.LoginEnv, a stale fetch.ShellEnv) updates the process PATH too, so
	// the watcher never starts a shell just to keep PATH fresh.
	snap.OnEnv = func(env []string) { l.apply(env) }
	go func() {
		defer close(l.done)
		l.watch()
	}()
	return l
}

// watch asks the snapshot's cheap Changed first and runs the login shell only
// when a startup file changed or no capture ran yet; MaxAge alone never
// starts one, nor does a failed capture with an unchanged rc. Get blocks at most loginenv's timeout (3 s by
// default) and caches a failure, so the watcher itself never holds up the
// daemon.
func (l *loginPath) watch() {
	l.check()
	if l.ready != nil {
		close(l.ready) // keep the original PATH on capture failure
	}
	timer := time.NewTimer(l.every)
	defer timer.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-timer.C:
		}
		l.check()
		timer.Reset(l.every)
	}
}

// check is one period of the watcher.
func (l *loginPath) check() {
	if l.snap.Changed() {
		if env, err := l.snap.Get(); err == nil {
			l.apply(env)
		}
	}
}

func (l *loginPath) applyPath(login string) bool {
	if login == "" {
		return false
	}
	merged := hostenv.LoginPath(login, l.own)
	l.mu.Lock()
	defer l.mu.Unlock()
	if merged == l.cur {
		return false
	}
	l.cur = merged
	os.Setenv("PATH", merged)
	return true
}

// apply merges env's PATH into this process's PATH; false when the environment
// has no PATH, in which case the process keeps its own.
func (l *loginPath) apply(env []string) bool {
	login, ok := envPath(env)
	if !ok {
		return false
	}
	changed := l.applyPath(login)
	if l.cachePath != "" && login != "" {
		stamp := l.snap.Stamp()
		if stamp != "" {
			l.mu.Lock()
			if stamp != l.cachedStamp || login != l.cachedPath {
				if writeLoginPathCache(l.cachePath, loginPathCache{
					Version: loginPathCacheVersion,
					Stamp:   stamp,
					Path:    login,
				}) == nil {
					l.cachedStamp = stamp
					l.cachedPath = login
				}
			}
			l.mu.Unlock()
		}
	}
	return changed
}

// close stops the watcher and waits for a running capture to end.
func (l *loginPath) close() {
	close(l.stop)
	<-l.done
}

// envPath is the PATH entry of env, the last one as exec would use.
func envPath(env []string) (string, bool) {
	path, ok := "", false
	for _, e := range env {
		if v, found := strings.CutPrefix(e, "PATH="); found {
			path, ok = v, true
		}
	}
	return path, ok
}
