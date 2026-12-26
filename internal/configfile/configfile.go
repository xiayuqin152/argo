// Package configfile is the one read-modify-write path for
// ~/.config/loom/config.json. Every writer (server settings, agent profiles,
// ext switches and the loomd CLI) takes the same process mutex and an flock
// on a sibling lock file, then reads, mutates and atomically replaces the
// file. Independent read-modify-write paths would otherwise let one writer
// publish a stale snapshot and drop another writer's keys.
package configfile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"

	"loom/internal/paths"
	"loom/internal/statefile"
)

// mu serialises this process's writers; the flock covers other processes
// (serve and the loomd CLI).
var mu sync.Mutex

// ErrNoChange makes Update skip the write for an idempotent edit.
var ErrNoChange = errors.New("config unchanged")

// Path is ~/.config/loom/config.json.
func Path() (string, error) {
	dir, err := paths.ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// Kind is config.json (D68). A2 wrote it without a version; version 1 only
// adds the field. Each feature owns its top-level key and unknown keys are
// kept, so readers outside this package may keep reading the raw file.
// Broken bytes stay in place and every reader reports them: falling back to
// defaults would silently move the gateway to its default listen address
// and drop the proxy. Reads never rewrite the file (Lazy): the next Update
// writes version 1, after keeping the old bytes.
var Kind = statefile.Register(statefile.Kind{
	Text: statefile.NoText, EmptyOK: true, // a hand-made empty config.json means no settings
	Name: "config", Class: "config", Label: "服务端设置（config.json）",
	Root: statefile.ConfigRoot, Glob: "config.json", Current: 1, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}}, InPlace: true, Lazy: true,
})

// Read returns the top-level keys of config.json. exists is false when the
// file does not exist (or was set aside as unreadable); an empty file reads
// as an empty object. It takes no lock and creates nothing: Kind is Lazy and
// InPlace, so Load never writes, and every write is an atomic rename.
func Read() (map[string]json.RawMessage, bool, error) {
	path, err := Path()
	if err != nil {
		return nil, false, err
	}
	return readMap(path)
}

func readMap(path string) (map[string]json.RawMessage, bool, error) {
	doc, err := Kind.Load(path)
	var unreadable *statefile.UnreadableError
	if errors.As(err, &unreadable) {
		return nil, false, fmt.Errorf("%s 不是有效的 JSON 对象：%w", path, err)
	}
	if err != nil {
		return nil, false, err
	}
	cfg := map[string]json.RawMessage{}
	if doc.Data == nil {
		_, statErr := os.Stat(path)
		return cfg, statErr == nil, nil
	}
	if err := json.Unmarshal(doc.Data, &cfg); err != nil || cfg == nil {
		return nil, false, &statefile.UnreadableError{Kind: Kind, Path: path, Err: fmt.Errorf("不是 JSON 对象：%v", err)}
	}
	delete(cfg, "version") // the file's, not a feature's key
	return cfg, true, nil
}

// Update applies change to the top-level keys and atomically replaces the
// file. The read, change and write happen under one cross-process lock.
func Update(change func(map[string]json.RawMessage) error) error {
	return WithLock(func(path string) error {
		cfg, _, err := readMap(path)
		if err != nil {
			return err
		}
		if err := change(cfg); err != nil {
			if errors.Is(err, ErrNoChange) {
				return nil
			}
			return err
		}
		return writeMap(path, cfg)
	})
}

// WithLock runs fn under the config process mutex and cross-process flock.
// It passes config.json's path; sibling config files use the same lock for
// their own read/compare/write operations without rewriting config.json.
func WithLock(fn func(path string) error) error {
	mu.Lock()
	defer mu.Unlock()
	path, err := Path()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	// Pin HOME/XDG_CONFIG_HOME for both the lock and the atomic rename.
	// Keep the private directory itself subject to PrivateDir's link check.
	home := paths.Canonical(filepath.Dir(dir))
	dir = filepath.Join(home, filepath.Base(dir))
	if err := paths.PrivateDir(dir); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "config.json.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return fn(filepath.Join(dir, filepath.Base(path)))
}

// writeMap atomically replaces config.json, keeping its mode when it exists.
func writeMap(path string, cfg map[string]json.RawMessage) error {
	cfg["version"] = json.RawMessage(strconv.Itoa(Kind.Current))
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return Kind.WriteRaw(path, b)
}
