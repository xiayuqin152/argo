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
	"sync"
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
	// statefile:discard-safe ptyd-terminals: 旧版丢弃 shellEnv 仅在释放登录 shell 时回退默认环境，不改变终端身份、权限或恢复。
	ShellEnv []string `json:"shellEnv,omitempty"`
}

// manifestFile is the content of both files.
type manifestFile struct {
	Version int       `json:"version"`
	PID     int       `json:"pid,omitempty"`
	Saved   time.Time `json:"saved"`
	// statefile:discard-safe ptyd-terminals: 旧版丢弃 hcSocket 后回退当前环境解析 herdr-core 套接字，不影响终端恢复与身份。
	HCSocket  string          `json:"hcSocket,omitempty"`
	Terminals []ManifestEntry `json:"terminals"`
}

// RestorePaths are the files next to a ptyd socket.
type RestorePaths struct {
	Manifest string // live list of the running ptyd
	Restore  string // terminals left open by a ptyd that died
	Lock     string
	Handoff  string // short-lived marker written before intentional lossless detach
}

// PathsFor derives the files from the socket path (ptyd-v1.sock →
// ptyd-v1-terminals.json, ptyd-v1-restore.json, ptyd-v1-restore.lock).
func PathsFor(socket string) RestorePaths {
	base := strings.TrimSuffix(socket, filepath.Ext(socket))
	return RestorePaths{
		Manifest: base + "-terminals.json",
		Restore:  base + "-restore.json",
		Lock:     base + "-restore.lock",
		Handoff:  base + "-handoff.json",
	}
}

type handoffMarker struct {
	OldPID int       `json:"oldPid"`
	At     time.Time `json:"at"`
	Token  string    `json:"token,omitempty"`
}

func recordLosslessHandoff(socket string, oldPID int) string {
	if socket == "" || oldPID <= 0 {
		return ""
	}
	token := newStreamEpoch()
	if err := writeAtomic(PathsFor(socket).Handoff, handoffMarker{
		OldPID: oldPID,
		At:     time.Now().UTC(),
		Token:  token,
	}); err != nil {
		return ""
	}
	return token
}

func clearLosslessHandoff(socket string, oldPID int, token string) {
	if socket == "" || oldPID <= 0 || token == "" {
		return
	}
	path := PathsFor(socket).Handoff
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var m handoffMarker
	if err := json.Unmarshal(data, &m); err != nil {
		return
	}
	if m.OldPID == oldPID && m.Token == token {
		_ = os.Remove(path)
	}
}

// RecordLosslessHandoff records an intentional lossless detach-shutdown of
// oldPID next to socket so supervise.watchPTYD recognizes the planned PID
// replacement without firing a false crash alert.
func RecordLosslessHandoff(socket string, oldPID int) {
	_ = recordLosslessHandoff(socket, oldPID)
}

// ConsumeLosslessHandoff reports whether oldPID recorded an intentional
// lossless handoff within maxAge, removing an expired or matched marker.
func ConsumeLosslessHandoff(socket string, oldPID int, maxAge time.Duration) bool {
	if socket == "" || oldPID <= 0 {
		return false
	}
	path := PathsFor(socket).Handoff
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var m handoffMarker
	if err := json.Unmarshal(data, &m); err != nil {
		_ = os.Remove(path)
		return false
	}
	if !m.At.IsZero() && time.Since(m.At) > maxAge {
		_ = os.Remove(path)
		return false
	}
	if m.OldPID != oldPID {
		return false
	}
	_ = os.Remove(path)
	return true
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
	unclaimedMu       sync.Mutex
	unclaimed         []ManifestEntry
	unclaimedHCSocket string
	noSocketSince     time.Time
	lastRetryAt       time.Time
	retryingUnclmd    bool
	hcSocket          string

	// Single-goroutine fields owned exclusively by persistLoop while running,
	// and by CloseDetach after stopPersist waits for p.done.
	lastEntries  []byte
	lastHCSocket string
	written      bool
}

func (p *persister) getHCSocket() string {
	if p == nil {
		return ""
	}
	p.unclaimedMu.Lock()
	s := p.hcSocket
	p.unclaimedMu.Unlock()
	return s
}

func (p *persister) setHCSocket(sock string) {
	if p == nil {
		return
	}
	p.unclaimedMu.Lock()
	p.hcSocket = sock
	p.unclaimedMu.Unlock()
}

func (p *persister) setHCSocketIfEmpty(sock string) string {
	if p == nil {
		return ""
	}
	p.unclaimedMu.Lock()
	if p.hcSocket == "" && sock != "" {
		p.hcSocket = sock
	}
	out := p.hcSocket
	p.unclaimedMu.Unlock()
	return out
}

func (p *persister) unclaimedCount() int {
	if p == nil {
		return 0
	}
	p.unclaimedMu.Lock()
	n := len(p.unclaimed)
	p.unclaimedMu.Unlock()
	return n
}

func (p *persister) isUnclaimed(id string) bool {
	if p == nil || id == "" {
		return false
	}
	p.unclaimedMu.Lock()
	defer p.unclaimedMu.Unlock()
	for _, e := range p.unclaimed {
		if e.ID == id {
			return true
		}
	}
	return false
}

func (p *persister) unclaimedSnapshot() []ManifestEntry {
	if p == nil {
		return nil
	}
	p.unclaimedMu.Lock()
	out := slices.Clone(p.unclaimed)
	p.unclaimedMu.Unlock()
	return out
}

func (p *persister) unclaimedIDSet() map[string]bool {
	if p == nil {
		return nil
	}
	p.unclaimedMu.Lock()
	defer p.unclaimedMu.Unlock()
	if len(p.unclaimed) == 0 {
		return nil
	}
	out := make(map[string]bool, len(p.unclaimed))
	for _, e := range p.unclaimed {
		out[e.ID] = true
	}
	return out
}

func (p *persister) removeUnclaimedIDs(done map[string]bool) {
	if p == nil || len(done) == 0 {
		return
	}
	p.unclaimedMu.Lock()
	kept := p.unclaimed[:0]
	for _, e := range p.unclaimed {
		if !done[e.ID] {
			kept = append(kept, e)
		}
	}
	clear(p.unclaimed[len(kept):])
	p.unclaimed = kept
	p.unclaimedMu.Unlock()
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
			if prev.HCSocket != "" {
				p.setHCSocket(prev.HCSocket)
			} else if hcb, ok := s.backend.(*hcBackend); ok {
				p.setHCSocket(hcb.resolvedSocketCanonical())
			}
			s.mu.Lock()
			p.unclaimedMu.Lock()
			p.unclaimedHCSocket = prev.HCSocket
			seen := make(map[string]bool, len(prev.Terminals))
			for _, entry := range prev.Terminals {
				if seen[entry.ID] {
					continue
				}
				seen[entry.ID] = true
				if s.terms[entry.ID] == nil {
					p.unclaimed = append(p.unclaimed, entry)
				}
			}
			p.unclaimedMu.Unlock()
			s.mu.Unlock()
		} else if !errors.Is(readErr, os.ErrNotExist) {
			log.Printf("ptyd: cannot preserve previous terminal list, persistence disabled: %v", readErr)
			return
		} else if hcb, ok := s.backend.(*hcBackend); ok {
			p.setHCSocket(hcb.resolvedSocketCanonical())
		}
	} else {
		if hcb, ok := s.backend.(*hcBackend); ok {
			p.setHCSocket(hcb.resolvedSocketCanonical())
		}
		if n > 0 {
			log.Printf("ptyd: %d terminal(s) of the previous ptyd were left open; offered for restore", n)
		}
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
	return s.writeManifestEntries(p, entries)
}

func (s *Server) writeManifestEntries(p *persister, entries []ManifestEntry) error {
	if unclaimed := p.unclaimedSnapshot(); len(unclaimed) > 0 {
		seen := make(map[string]bool, len(entries)+len(unclaimed))
		for _, e := range entries {
			seen[e.ID] = true
		}
		merged := make([]ManifestEntry, 0, len(entries)+len(unclaimed))
		for _, e := range unclaimed {
			if seen[e.ID] {
				continue
			}
			seen[e.ID] = true
			merged = append(merged, e)
		}
		entries = append(merged, entries...)
		sortEntries(entries)
	}
	hcSocket := p.getHCSocket()
	if hcSocket == "" {
		s.mu.Lock()
		backend := s.backend
		s.mu.Unlock()
		if hcb, ok := backend.(*hcBackend); ok {
			if resolved := hcb.resolvedSocketCanonical(); resolved != "" {
				hcSocket = p.setHCSocketIfEmpty(resolved)
			}
		}
	}
	cur, err := json.Marshal(entries)
	if err != nil {
		p.written = false
		p.lastEntries = nil
		p.lastHCSocket = ""
		return err
	}
	if p.written && hcSocket == p.lastHCSocket && bytes.Equal(cur, p.lastEntries) {
		return nil
	}
	f := manifestFile{Version: 1, PID: os.Getpid(), Saved: time.Now().UTC(), HCSocket: hcSocket, Terminals: entries}
	if err := writeAtomic(p.paths.Manifest, f); err != nil {
		p.written = false
		p.lastEntries = nil
		p.lastHCSocket = ""
		return err
	}
	p.written = true
	p.lastEntries = cur
	p.lastHCSocket = hcSocket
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
	return s.writeManifestEntries(p, entriesFromTerminals(terms))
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
		Creator:         t.meta.Creator,
		ShellEnv:        sanitizeManifestShellEnv(t.shellEnv),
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

func sanitizeManifestShellEnv(env []string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || key == "" {
			continue
		}
		upper := strings.ToUpper(key)
		if strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") ||
			strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "PASSWD") ||
			strings.Contains(upper, "COOKIE") || strings.Contains(upper, "CREDENTIAL") ||
			strings.HasSuffix(upper, "_KEY") || upper == "API_KEY" {
			continue
		}
		out = append(out, kv)
	}
	if len(out) == 0 {
		return nil
	}
	return out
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
	if s.closed && !s.detaching {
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
