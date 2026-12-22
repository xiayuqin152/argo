package ptyd

// Terminal list on disk (docs/api.md v1.22 #8: restore after the dev
// machine restarts).
//
// While it runs, ptyd keeps the list of its live terminals (ws, context,
// cwd, cwdNow, title, agent metadata) in <state>/ptyd-v1-terminals.json,
// replaced atomically (temp file, fsync, rename, directory fsync) at most
// manifestDelay after a change. The tab/split geometry is a web layout
// (localStorage, web/js/restore-model.js): POST /api/restore answers with
// old→new terminal ids so the page puts each reopened terminal back. A terminal leaves the list when it ends
// normally: its process exits or it is killed (DELETE). A shutdown of ptyd
// itself (SIGTERM at reboot, Close) freezes the list instead: those
// terminals did not end by themselves.
//
// When a new ptyd takes the daemon lock and finds a list, the previous ptyd
// died with those terminals still open (kill -9, OOM, power loss, reboot).
// It moves them to <state>/ptyd-v1-restore.json (merged with what is still
// pending there) and starts an empty list. loomd offers them to the user
// (GET/POST /api/restore); ptyd never restarts anything by itself.
//
// The restore file is only read and rewritten under an flock on
// <state>/ptyd-v1-restore.lock, by ptyd at start and by loomd.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// manifestDelay coalesces bursts of changes (title spinners, cd, output of
// several terminals starting) into one write.
var manifestDelay = 200 * time.Millisecond

// ManifestEntry is one terminal in the on-disk list.
type ManifestEntry struct {
	ID string `json:"id"`
	WS string `json:"ws"`
	// statefile:discard-safe ptyd-terminals: 旧版丢弃 wsName 仅在 herdr-app 标签里回退目录名，不影响终端恢复与身份。
	WSName  string          `json:"wsName,omitempty"`
	Context string          `json:"context,omitempty"`
	CWD     string          `json:"cwd"`
	CwdNow  string          `json:"cwdNow,omitempty"`
	Command []string        `json:"command,omitempty"`
	Title   string          `json:"title,omitempty"`
	Pinned  bool            `json:"pinned,omitempty"` // the title was set by the user
	Agent   json.RawMessage `json:"agent,omitempty"`
	// EndedAgent is display history only; Agent is empty on a released shell.
	// statefile:discard-safe ptyd-terminals: 旧版丢弃后按普通 shell 恢复，仅少显示已退出卡片，不会误恢复 CLI 或向 shell 投递。
	EndedAgent json.RawMessage `json:"endedAgent,omitempty"`
	// statefile:discard-safe ptyd-terminals: 旧版丢弃原位托管进程记录后仍按 argo.run 标签与普通终端恢复，不会误投递输入。
	AgentOwnerPID int `json:"agentOwnerPid,omitempty"`
	// statefile:discard-safe ptyd-terminals: 旧版丢弃原位托管进程启动令牌后不影响普通终端恢复。
	AgentOwnerStart string    `json:"agentOwnerStart,omitempty"`
	Created         time.Time `json:"created"`
	// statefile:discard-safe ptyd-terminals: 旧版丢弃 creator 仅少显示创建任务，不能改变终端身份、权限或清理。
	Creator *TerminalCreator `json:"creator,omitempty"`
}

// manifestFile is the content of both files.
type manifestFile struct {
	Version   int             `json:"version"`
	PID       int             `json:"pid,omitempty"`
	Saved     time.Time       `json:"saved"`
	Terminals []ManifestEntry `json:"terminals"`
}

// RestorePaths are the files next to a ptyd socket.
type RestorePaths struct {
	Manifest string // live list of the running ptyd
	Restore  string // terminals left open by a ptyd that died
	Lock     string
}

// PathsFor derives the files from the socket path (ptyd-v1.sock →
// ptyd-v1-terminals.json, ptyd-v1-restore.json, ptyd-v1-restore.lock).
func PathsFor(socket string) RestorePaths {
	base := strings.TrimSuffix(socket, filepath.Ext(socket))
	return RestorePaths{Manifest: base + "-terminals.json", Restore: base + "-restore.json", Lock: base + "-restore.lock"}
}

// persister writes the live list in the background.
type persister struct {
	paths RestorePaths
	kick  chan struct{}
	flush chan chan error
	stop  chan struct{}
	done  chan struct{}

	// Entries left unresolved at startup must survive subsequent writes by
	// this daemon, including the final flush at detach.
	unclaimed []ManifestEntry

	// Single-goroutine fields owned exclusively by persistLoop while running,
	// and by CloseDetach after stopPersist waits for p.done.
	lastEntries []byte
	written     bool
}

func (p *persister) drainKick() {
	select {
	case <-p.kick:
	default:
	}
}

// startPersist claims the list a dead ptyd left and starts writing this
// one's. Called by Listen while holding the daemon lock; a failure is
// logged, never fatal: terminals work without restore.
func (s *Server) startPersist(socket string) {
	p := &persister{paths: PathsFor(socket), kick: make(chan struct{}, 1), flush: make(chan chan error), stop: make(chan struct{}), done: make(chan struct{})}
	var (
		n   int
		err error
	)
	if s.backend != nil {
		n, err = s.backend.ClaimOrReadopt(s, socket, p.paths)
	} else {
		n, err = claimPrevious(p.paths)
	}
	if err != nil {
		log.Printf("ptyd: restore list: %v", err)
		if prev, readErr := readManifest(p.paths.Manifest); readErr == nil {
			s.mu.Lock()
			for _, entry := range prev.Terminals {
				if s.terms[entry.ID] == nil {
					p.unclaimed = append(p.unclaimed, entry)
				}
			}
			s.mu.Unlock()
		} else if !errors.Is(readErr, os.ErrNotExist) {
			log.Printf("ptyd: cannot preserve previous terminal list, persistence disabled: %v", readErr)
			return
		}
	} else if n > 0 {
		log.Printf("ptyd: %d terminal(s) of the previous ptyd were left open; offered for restore", n)
	}
	s.mu.Lock()
	s.persist = p
	hasReadopted := len(s.terms) > 0
	s.mu.Unlock()
	go s.persistLoop(p)
	if hasReadopted {
		if err := s.flushPersist(); err != nil {
			log.Printf("ptyd: flush readopted manifest: %v", err)
		}
	}
}

// changedLocked notes that the list changed; s.mu is held. Once the server
// is closing the list stays as it was (see the file comment).
func (s *Server) changedLocked() {
	if s.persist == nil || s.closed {
		return
	}
	select {
	case s.persist.kick <- struct{}{}:
	default:
	}
}

func (s *Server) changed() {
	s.mu.Lock()
	s.changedLocked()
	s.mu.Unlock()
}

// stopPersist ends the writer without a last write.
func (s *Server) stopPersist() {
	s.mu.Lock()
	p := s.persist
	s.mu.Unlock()
	if p == nil {
		return
	}
	select {
	case <-p.stop:
	default:
		close(p.stop)
	}
	<-p.done
}

func (s *Server) persistLoop(p *persister) {
	defer close(p.done)
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-p.stop:
			return
		case answer := <-p.flush:
			p.drainKick()
			answer <- s.writeManifest(p)
			continue
		case <-p.kick:
		}
		if timer == nil {
			timer = time.NewTimer(manifestDelay)
		} else {
			timer.Reset(manifestDelay)
		}
		select {
		case <-p.stop:
			return
		case answer := <-p.flush:
			timer.Stop()
			p.drainKick()
			answer <- s.writeManifest(p)
			continue
		case <-timer.C:
		}
		p.drainKick()
		if err := s.writeManifest(p); err != nil {
			log.Printf("ptyd: write terminal list: %v", err)
		}
	}
}

func (s *Server) writeManifest(p *persister) error {
	entries, ok := s.liveEntries()
	if !ok {
		return ErrUnavailable
	}
	return writeManifestEntries(p, entries)
}

func writeManifestEntries(p *persister, entries []ManifestEntry) error {
	if len(p.unclaimed) > 0 {
		entries = slices.Concat(p.unclaimed, entries)
		sortEntries(entries)
	}
	cur, err := json.Marshal(entries)
	if err != nil {
		p.written = false
		p.lastEntries = nil
		return err
	}
	if p.written && bytes.Equal(cur, p.lastEntries) {
		return nil
	}
	f := manifestFile{Version: 1, PID: os.Getpid(), Saved: time.Now().UTC(), Terminals: entries}
	if err := writeAtomic(p.paths.Manifest, f); err != nil {
		p.written = false
		p.lastEntries = nil
		return err
	}
	p.written = true
	p.lastEntries = cur
	return nil
}

// flushDetachManifest synchronously writes the frozen live terminal snapshot
// during CloseDetach after persistLoop has exited (stopPersist), bypassing
// liveEntries()'s s.closed gate while preserving p.unclaimed and dedup state.
func (s *Server) flushDetachManifest(terms []*terminal) error {
	s.mu.Lock()
	p := s.persist
	s.mu.Unlock()
	if p == nil {
		return nil
	}
	return writeManifestEntries(p, entriesFromTerminals(terms))
}

// flushPersist makes an Agent→shell transition durable before its wrapper
// execs the shell. Other metadata keeps the coalesced background write path.
func (s *Server) flushPersist() error {
	s.mu.Lock()
	p := s.persist
	s.mu.Unlock()
	if p == nil {
		return nil
	}
	answer := make(chan error, 1)
	select {
	case p.flush <- answer:
	case <-p.stop:
		return ErrUnavailable
	}
	select {
	case err := <-answer:
		return err
	case <-p.stop:
		return ErrUnavailable
	}
}

func (t *terminal) manifestEntry() (ManifestEntry, bool) {
	t.mu.Lock()
	if !t.meta.Alive || t.meta.External {
		t.mu.Unlock()
		return ManifestEntry{}, false
	}
	entry := ManifestEntry{
		ID:         t.meta.ID,
		WS:         t.meta.WS,
		WSName:     t.wsName,
		Context:    t.meta.Context,
		CWD:        t.meta.CWD,
		CwdNow:     t.meta.CWD,
		Command:    append([]string(nil), t.meta.Command...),
		Title:      t.meta.Title,
		Pinned:     t.pinned,
		Agent:           t.meta.Agent,
		EndedAgent:      t.meta.EndedAgent,
		AgentOwnerPID:   t.agentOwnerPID,
		AgentOwnerStart: t.agentOwnerStart,
		Created:         t.meta.Created,
		Creator:    t.meta.Creator,
	}
	pid := t.meta.PID
	osc := t.oscCwd
	t.mu.Unlock()

	pgrp := t.foregroundGroup()
	if osc != "" && pgrp == pid && isDirectory(osc) {
		entry.CwdNow = osc
	} else if dir := t.foregroundCwd(pgrp); dir != "" {
		entry.CwdNow = dir
	}
	return entry, true
}

func entriesFromTerminals(terms []*terminal) []ManifestEntry {
	out := make([]ManifestEntry, 0, len(terms))
	for _, t := range terms {
		if entry, ok := t.manifestEntry(); ok {
			out = append(out, entry)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// liveEntries lists the terminals still running; false once closing.
func (s *Server) liveEntries() ([]ManifestEntry, bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false
	}
	terms := make([]*terminal, 0, len(s.terms))
	for _, t := range s.terms {
		if !t.removing {
			terms = append(terms, t)
		}
	}
	s.mu.Unlock()
	return entriesFromTerminals(terms), true
}

func sortEntries(list []ManifestEntry) {
	sort.SliceStable(list, func(i, j int) bool { return list[i].Created.Before(list[j].Created) })
}

// claimPrevious moves the terminals of a dead ptyd to the restore file and
// returns how many there were.
func claimPrevious(p RestorePaths) (int, error) {
	prev, err := readManifest(p.Manifest)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		// Unreadable (torn by a crash of an older writer, edited): keep it
		// aside for inspection rather than offering garbage.
		os.Rename(p.Manifest, p.Manifest+".bad")
		return 0, err
	}
	n := len(prev.Terminals)
	err = UpdateRestorable(p, func(pending []ManifestEntry) []ManifestEntry {
		seen := map[string]bool{}
		for _, e := range pending {
			seen[e.ID] = true
		}
		for _, e := range prev.Terminals {
			if !seen[e.ID] {
				pending = append(pending, e)
			}
		}
		return pending
	})
	if err != nil {
		return 0, err
	}
	if err := os.Remove(p.Manifest); err != nil && !errors.Is(err, os.ErrNotExist) {
		return n, err
	}
	return n, nil
}

func readManifest(path string) (manifestFile, error) {
	var f manifestFile
	b, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	if f.Version != 1 {
		return f, fmt.Errorf("%s: version %d", filepath.Base(path), f.Version)
	}
	return f, nil
}

// lockRestore takes the restore lock (blocking).
func lockRestore(p RestorePaths) (func(), error) {
	f, err := os.OpenFile(p.Lock, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// Restorable lists the terminals a dead ptyd left open, oldest first.
func Restorable(p RestorePaths) ([]ManifestEntry, error) {
	unlock, err := lockRestore(p)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return readRestore(p)
}

func readRestore(p RestorePaths) ([]ManifestEntry, error) {
	f, err := readManifest(p.Restore)
	if errors.Is(err, os.ErrNotExist) {
		return []ManifestEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	sortEntries(f.Terminals)
	return f.Terminals, nil
}

// UpdateRestorable rewrites the restore list under the lock; an empty
// result removes the file.
func UpdateRestorable(p RestorePaths, fn func([]ManifestEntry) []ManifestEntry) error {
	unlock, err := lockRestore(p)
	if err != nil {
		return err
	}
	defer unlock()
	pending, err := readRestore(p)
	if err != nil {
		return err
	}
	next := fn(pending)
	if len(next) == 0 {
		if err := os.Remove(p.Restore); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	sortEntries(next)
	return writeAtomic(p.Restore, manifestFile{Version: 1, Saved: time.Now().UTC(), Terminals: next})
}

// writeAtomic replaces path with v as JSON: a private temp file in the same
// directory, fsync, rename, then fsync of the directory, so a crash leaves
// either the old or the new content.
func writeAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
