package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Browser session limits. A session that is not used for sessionIdle ends;
// use is recorded at most every sessionTouch, so a busy page does not
// rewrite the file on every request. At most maxSessions are kept; the
// least recently used one makes room for a new one.
const (
	sessionIdle  = 30 * 24 * time.Hour
	sessionTouch = time.Hour
	maxSessions  = 64
)

// sweepEvery is how soon a WebSocket of an ended session is closed.
var sweepEvery = time.Second

// SessionsFile is where the browser sessions of the token at tokenFile are
// kept: beside it, in the same private directory.
func SessionsFile(tokenFile string) string {
	return filepath.Join(filepath.Dir(tokenFile), "web-sessions.json")
}

// Sessions are the browser session credentials behind the loom_<port>
// cookie (security audit M2). The cookie used to hold the main API token,
// and cookies are sent to every port of 127.0.0.1, so any other local
// service the browser visited could read it. A session id is random, means
// nothing outside the cookie check of this guard (never a Bearer, never
// ?t=), and can be revoked.
//
// Only HMAC(token, id) is stored, so the file does not hold usable cookies,
// and a new token ends every session. The file survives a restart of serve:
// the Mac shell keeps its page (and cookie) when loomd restarts with the
// same version, and must not be logged out by it. Another process may
// rewrite the file (loomd token --revoke-sessions); it is read again
// whenever it changed, and every read-modify-write holds an flock on
// <file>.lock so neither process writes back a table the other changed.
//
// The cookie alone is replayable by any local service the browser sent it
// to (BG10-01). API reads, changes, and WebSockets also need the page key
// (PageKey) — or the narrower MediaKey on allowed browser subresources —
// which reaches the page only through the fragment of the ?t= redirect (or
// POST /api/auth/media-key). A WebSocket a session opened is closed once
// the session ends (BG10-02).
type Sessions struct {
	path string // "" keeps the sessions in memory only
	key  []byte
	uid  int
	now  func() time.Time

	mu    sync.RWMutex
	used  map[string]int64       // stored key → last use, unix seconds
	cache map[string]sessionKeys // session id → derived keys for live sessions
	stamp fileStamp              // of the file as last read or written
	bad   error                  // the file cannot be trusted: no session is valid

	beforeSave func() // tests: runs between reading the table and writing it

	conns    map[string]map[net.Conn]struct{} // stored key → WebSockets it opened
	sweeping bool
}

type sessionKeys struct {
	stored      string
	page        string
	pageBytes   []byte
	editor      string
	editorBytes []byte
	media       string
	mediaBytes  []byte
}

type fileStamp struct {
	exists bool
	ino    uint64
	size   int64
	mtime  int64
}

type sessionFile struct {
	Sessions map[string]int64 `json:"sessions"`
}

// MemorySessions keeps the sessions of token in memory (tests, and guards
// that never outlive their process).
func MemorySessions(token string) *Sessions {
	return &Sessions{
		key:   []byte(token),
		uid:   os.Getuid(),
		now:   time.Now,
		used:  map[string]int64{},
		cache: map[string]sessionKeys{},
	}
}

// OpenSessions reads the sessions file at path for token. A missing file is
// an empty one. Like the token file, one other users can read or one owned
// by someone else is refused.
func OpenSessions(path, token string) (*Sessions, error) {
	s := &Sessions{
		path:  path,
		key:   []byte(token),
		uid:   os.Getuid(),
		now:   time.Now,
		used:  map[string]int64{},
		cache: map[string]sessionKeys{},
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reload()
	if s.bad != nil {
		return nil, s.bad
	}
	return s, nil
}

func (s *Sessions) computeStoredKey(id string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte("loom web session\x00"))
	m.Write([]byte(id))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *Sessions) computePageKey(id string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte("loom page key\x00"))
	m.Write([]byte(id))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *Sessions) computeEditorKey(id string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte("loom editor key\x00"))
	m.Write([]byte(id))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *Sessions) computeMediaKey(id string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte("loom media key\x00"))
	m.Write([]byte(id))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *Sessions) deriveKeys(id string) sessionKeys {
	stored := s.computeStoredKey(id)
	page := s.computePageKey(id)
	editor := s.computeEditorKey(id)
	media := s.computeMediaKey(id)
	return sessionKeys{
		stored:      stored,
		page:        page,
		pageBytes:   []byte(page),
		editor:      editor,
		editorBytes: []byte(editor),
		media:       media,
		mediaBytes:  []byte(media),
	}
}

func (s *Sessions) cachedKeys(id string) (sessionKeys, bool) {
	s.mu.RLock()
	c, ok := s.cache[id]
	s.mu.RUnlock()
	return c, ok
}

// pruneCache drops cached ids whose stored key is no longer in s.used; s.mu is
// held.
func (s *Sessions) pruneCache() {
	for id, c := range s.cache {
		if _, ok := s.used[c.stored]; !ok {
			delete(s.cache, id)
		}
	}
}

// putCacheLocked stores derived keys for id when its stored key is live in
// s.used, enforcing len(s.cache) <= maxSessions; s.mu is held.
func (s *Sessions) putCacheLocked(id string, keys sessionKeys) {
	if _, ok := s.used[keys.stored]; !ok {
		return
	}
	if s.cache == nil {
		s.cache = map[string]sessionKeys{}
	}
	if _, exists := s.cache[id]; !exists && len(s.cache) >= maxSessions {
		s.pruneCache()
		for k := range s.cache {
			if len(s.cache) < maxSessions {
				break
			}
			delete(s.cache, k)
		}
	}
	s.cache[id] = keys
}

func (s *Sessions) statValid(info os.FileInfo) bool {
	if info.Mode().Perm()&0077 != 0 {
		return false
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != s.uid {
		return false
	}
	return true
}

// Issue returns a new session id.
func (s *Sessions) Issue() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw)
	keys := s.deriveKeys(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.update(func() bool {
		now := s.now().Unix()
		s.expire(now)
		for len(s.used) >= maxSessions {
			oldest, at := "", int64(0)
			for k, t := range s.used {
				if oldest == "" || t < at || (t == at && k < oldest) {
					oldest, at = k, t
				}
			}
			delete(s.used, oldest)
		}
		s.used[keys.stored] = now
		return true
	})
	if err != nil {
		delete(s.used, keys.stored)
		delete(s.cache, id)
		return "", err
	}
	s.pruneCache()
	s.putCacheLocked(id, keys)
	return id, nil
}

// Valid reports whether id is a live session, and records its use.
func (s *Sessions) Valid(id string) bool {
	if !ValidToken(id) {
		return false
	}
	var st fileStamp
	statOK := true
	if s.path != "" {
		info, err := os.Stat(s.path)
		if errors.Is(err, os.ErrNotExist) {
			st = fileStamp{}
		} else if err != nil || !s.statValid(info) {
			statOK = false
		} else {
			st = stampOf(info)
		}
	}

	if statOK {
		s.mu.RLock()
		if s.bad == nil && (s.path == "" || st == s.stamp) {
			if c, ok := s.cache[id]; ok {
				if last, live := s.used[c.stored]; live {
					now := s.now().Unix()
					if now-last < int64(sessionTouch/time.Second) {
						s.mu.RUnlock()
						return true
					}
					stored := c.stored
					s.mu.RUnlock()
					return s.validSlow(id, stored)
				}
			}
			s.mu.RUnlock()
			k := s.computeStoredKey(id)
			s.mu.RLock()
			if s.bad == nil && (s.path == "" || st == s.stamp) {
				if _, live := s.used[k]; !live {
					s.mu.RUnlock()
					return false
				}
			}
			s.mu.RUnlock()
			return s.validSlow(id, k)
		}
		s.mu.RUnlock()
	}

	return s.validSlow(id, "")
}

func (s *Sessions) validSlow(id, k string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reload()
	if s.bad != nil {
		return false
	}
	if k == "" {
		if c, ok := s.cache[id]; ok {
			k = c.stored
		} else {
			k = s.computeStoredKey(id)
		}
	}
	last, ok := s.used[k]
	if !ok {
		delete(s.cache, id)
		return false
	}
	now := s.now().Unix()
	if now-last > int64(sessionIdle/time.Second) {
		if err := s.update(func() bool { s.expire(now); return true }); err != nil {
			log.Printf("auth: saving expired browser sessions: %v", err)
		}
		delete(s.cache, id)
		return false
	}
	if now-last >= int64(sessionTouch/time.Second) {
		if err := s.update(func() bool { return s.touch(k, now) }); err != nil {
			log.Printf("auth: recording browser session use: %v", err)
		}
	}
	if s.bad != nil {
		return false
	}
	if _, live := s.used[k]; !live {
		delete(s.cache, id)
		return false
	}
	if _, cached := s.cache[id]; !cached {
		page := s.computePageKey(id)
		editor := s.computeEditorKey(id)
		media := s.computeMediaKey(id)
		s.putCacheLocked(id, sessionKeys{
			stored:      k,
			page:        page,
			pageBytes:   []byte(page),
			editor:      editor,
			editorBytes: []byte(editor),
			media:       media,
			mediaBytes:  []byte(media),
		})
	}
	return true
}

// touch records a use of stored key k when it is still a session; s.mu is
// held.
func (s *Sessions) touch(k string, now int64) bool {
	if _, ok := s.used[k]; !ok {
		return false
	}
	s.used[k] = now
	return true
}

// RevokeAll ends every session; browsers open the page with ?t= again.
func (s *Sessions) RevokeAll() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.update(func() bool {
		s.used = map[string]int64{}
		clear(s.cache)
		return true
	})
	s.closeEnded()
	return err
}

// PageKey is the page key of session id: HMAC(token, id), so it survives a
// restart of serve like the session, and cannot be derived from the cookie.
func (s *Sessions) PageKey(id string) string {
	if c, ok := s.cachedKeys(id); ok {
		return c.page
	}
	return s.computePageKey(id)
}

// EditorKey is the key the embedded editor's path carries (/vscode/~<editor
// key>/…). It is not the page key: the workbench, and every web extension
// in it, can read its own URL, and that must not open the API's changes and
// WebSockets (SEC-L5). HMAC(token, id) like the page key.
func (s *Sessions) EditorKey(id string) string {
	if c, ok := s.cachedKeys(id); ok {
		return c.editor
	}
	return s.computeEditorKey(id)
}

// MediaKey is the narrow subresource key of session id for browser-native
// GET/HEAD subresources (<img>, <iframe>, EventSource) that cannot attach
// X-Loom-Session headers. Derived independently from PageKey and EditorKey so
// a subresource URL carrying ?mk= never opens JSON APIs, downloads, mutations,
// WebSockets, or /vscode/. HMAC(token, id) like PageKey and EditorKey.
func (s *Sessions) MediaKey(id string) string {
	if c, ok := s.cachedKeys(id); ok {
		return c.media
	}
	return s.computeMediaKey(id)
}

// editorKeyOK reports whether key is the editor key of session id.
func (s *Sessions) editorKeyOK(id, key string) bool {
	if key == "" {
		return false
	}
	if c, ok := s.cachedKeys(id); ok {
		return subtle.ConstantTimeCompare([]byte(key), c.editorBytes) == 1
	}
	return subtle.ConstantTimeCompare([]byte(key), []byte(s.computeEditorKey(id))) == 1
}

// mediaKeyOK reports whether candidate is the media key of live session id.
func (s *Sessions) mediaKeyOK(id, candidate string) bool {
	if !ValidToken(id) || candidate == "" {
		return false
	}
	s.mu.RLock()
	if s.bad != nil {
		s.mu.RUnlock()
		return false
	}
	if c, ok := s.cache[id]; ok {
		_, live := s.used[c.stored]
		mediaBytes := c.mediaBytes
		s.mu.RUnlock()
		if !live {
			return false
		}
		return subtle.ConstantTimeCompare([]byte(candidate), mediaBytes) == 1
	}
	s.mu.RUnlock()
	stored := s.computeStoredKey(id)
	s.mu.RLock()
	live := s.bad == nil
	if live {
		_, live = s.used[stored]
	}
	s.mu.RUnlock()
	if !live {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.computeMediaKey(id))) == 1
}

// pageKeyOK reports whether key is the page key of session id.
func (s *Sessions) pageKeyOK(id, key string) bool {
	if key == "" {
		return false
	}
	if c, ok := s.cachedKeys(id); ok {
		return subtle.ConstantTimeCompare([]byte(key), c.pageBytes) == 1
	}
	return subtle.ConstantTimeCompare([]byte(key), []byte(s.computePageKey(id))) == 1
}

// update runs change on the table under the cross-process file lock, after
// reading the file again, and saves it when change reports a change; s.mu
// is held.
func (s *Sessions) update(change func() bool) error {
	if s.path == "" {
		change()
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(s.path+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer lock.Close() // closing the file releases the flock
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	s.reload()
	if s.bad != nil {
		return s.bad
	}
	if !change() {
		return nil
	}
	return s.save()
}

// track records that the WebSocket conn was opened by session id, and
// returns conn wrapped so that its end forgets it. A session that ends
// (revoked here or by another process, expired, evicted) has its
// WebSockets closed within sweepEvery; while one is open it counts as a use
// of the session.
func (s *Sessions) track(id string, conn net.Conn) net.Conn {
	var k string
	if c, ok := s.cachedKeys(id); ok {
		k = c.stored
	} else {
		k = s.computeStoredKey(id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns == nil {
		s.conns = map[string]map[net.Conn]struct{}{}
	}
	if s.conns[k] == nil {
		s.conns[k] = map[net.Conn]struct{}{}
	}
	t := &trackedConn{Conn: conn}
	t.forget = func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.conns[k], t)
		if len(s.conns[k]) == 0 {
			delete(s.conns, k)
		}
	}
	s.conns[k][t] = struct{}{}
	if !s.sweeping {
		s.sweeping = true
		go s.sweep()
	}
	return t
}

// sweep closes the WebSockets of ended sessions until none is tracked.
func (s *Sessions) sweep() {
	for {
		time.Sleep(sweepEvery)
		if s.sweepSteady() {
			continue
		}
		s.mu.Lock()
		if len(s.conns) == 0 {
			s.sweeping = false
			s.mu.Unlock()
			return
		}
		s.reload()
		now := s.now().Unix()
		for k := range s.conns {
			if last, ok := s.used[k]; ok && now-last >= int64(sessionTouch/time.Second) {
				if err := s.update(func() bool { return s.touch(k, now) }); err != nil {
					log.Printf("auth: recording browser session use: %v", err)
				}
			}
		}
		s.closeEnded()
		s.mu.Unlock()
	}
}

func (s *Sessions) sweepSteady() bool {
	var st fileStamp
	if s.path != "" {
		info, err := os.Stat(s.path)
		if errors.Is(err, os.ErrNotExist) {
			st = fileStamp{}
		} else if err != nil || !s.statValid(info) {
			return false
		} else {
			st = stampOf(info)
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.conns) == 0 || s.bad != nil {
		return false
	}
	if s.path != "" && st != s.stamp {
		return false
	}
	now := s.now().Unix()
	for k := range s.conns {
		last, ok := s.used[k]
		if !ok || now-last >= int64(sessionTouch/time.Second) {
			return false
		}
	}
	return true
}

// closeEnded closes every tracked WebSocket whose session is gone; s.mu is
// held.
func (s *Sessions) closeEnded() {
	for k, set := range s.conns {
		if _, ok := s.used[k]; ok && s.bad == nil {
			continue
		}
		for c := range set {
			c.(*trackedConn).Conn.Close()
		}
	}
}

type trackedConn struct {
	net.Conn
	once   sync.Once
	forget func()
}

func (c *trackedConn) Close() error {
	c.once.Do(c.forget)
	return c.Conn.Close()
}

// Len is the number of stored sessions.
func (s *Sessions) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reload()
	return len(s.used)
}

// expire drops idle sessions; s.mu is held.
func (s *Sessions) expire(now int64) {
	dropped := false
	for k, t := range s.used {
		if now-t > int64(sessionIdle/time.Second) {
			delete(s.used, k)
			dropped = true
		}
	}
	if dropped {
		s.pruneCache()
	}
}

func stampOf(info os.FileInfo) fileStamp {
	st := fileStamp{exists: true, size: info.Size(), mtime: info.ModTime().UnixNano()}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		st.ino = uint64(sys.Ino)
	}
	return st
}

// reload reads the file again when it changed since s last saw it; s.mu is
// held. A file with unsafe permissions sets s.bad (fail closed); one that is
// not valid JSON is logged and treated as empty, which only means browsers
// open the page with ?t= again.
func (s *Sessions) reload() {
	if s.path == "" {
		return
	}
	info, err := os.Stat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.used, s.stamp, s.bad = map[string]int64{}, fileStamp{}, nil
		clear(s.cache)
		return
	}
	if err != nil {
		s.bad = err
		clear(s.cache)
		return
	}
	// chmod/chown do not change the stamp: check them on every look.
	if info.Mode().Perm()&0077 != 0 {
		s.bad = fmt.Errorf("会话文件 %s 对其他用户可读（权限 %v）；请执行 chmod 600", s.path, info.Mode().Perm())
		clear(s.cache)
		return
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != s.uid {
		s.bad = fmt.Errorf("会话文件 %s 属于其他用户", s.path)
		clear(s.cache)
		return
	}
	if st := stampOf(info); st == s.stamp && s.bad == nil {
		return
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		s.bad = err
		clear(s.cache)
		return
	}
	var f sessionFile
	if err := json.Unmarshal(b, &f); err != nil {
		log.Printf("auth: browser sessions file %s is not valid (%v); starting with no sessions", s.path, err)
		f.Sessions = nil
	}
	s.used = map[string]int64{}
	for k, t := range f.Sessions {
		if len(k) == sha256.Size*2 {
			s.used[k] = t
		}
	}
	s.pruneCache()
	s.stamp, s.bad = stampOf(info), nil
}

// save writes the sessions atomically (0600); s.mu is held.
func (s *Sessions) save() error {
	if s.path == "" {
		return nil
	}
	if s.beforeSave != nil {
		s.beforeSave()
	}
	b, err := json.Marshal(sessionFile{Sessions: s.used})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0600); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		os.Remove(tmp)
		return err
	}
	info, err := os.Stat(s.path)
	if err != nil {
		return err
	}
	s.stamp = stampOf(info)
	return nil
}
