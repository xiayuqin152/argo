package providers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"

	"loom/internal/agent/model"
	"loom/internal/paths"
)

// ErrNativeTranscriptPending reports that the target CLI's native transcript
// (or Codex home directory) does not exist on disk yet. Callers must not
// fabricate an empty transcript; they may retry once the CLI creates it.
var ErrNativeTranscriptPending = errors.New("native transcript not yet created")

// ErrNativeTranscriptMidWrite reports that the target JSONL file lacks a
// trailing newline and was modified moments ago, indicating the CLI may be
// mid-write; refusing avoids splicing into a partial JSON line.
var ErrNativeTranscriptMidWrite = errors.New("native transcript has unterminated recent write")

// NativeTitleTarget identifies a Claude Code or Codex native session whose
// title record Argo can update directly on disk.
type NativeTitleTarget struct {
	Engine         string   // "claude" or "codex"; any other engine is a no-op returning (false, nil)
	NativeHome     string   // cleaned absolute home directory, e.g. ~/.claude or ~/.codex
	SessionID      string   // native session/thread ID
	Transcript     string   // optional explicit Claude transcript path
	CWD            string   // optional fallback for computing Claude transcript path
	PreviousTitle  string   // previous Argo manual title before rename/clear (guards clear against clobbering newer CLI titles)
	PreviousTitles []string // additional prior Argo titles in a superseded rename chain (e.g. A -> B -> "")
}

// NativeHome uses the observed record, including a wrapper writing to a
// different home than its process environment. A registry can precede it.
func (s ManualSession) NativeHome() string {
	if home := TranscriptHome(s.Engine, s.Transcript); home != "" {
		return home
	}
	if s.Engine == "claude" && s.configDir != "" {
		return s.configDir
	}
	home, _ := EffectiveHome(model.Profile{Engine: s.Engine})
	return home
}

type nativeTitleLockEntry struct {
	mu   sync.Mutex
	refs int
}

var nativeTitleLocks = struct {
	mu sync.Mutex
	m  map[string]*nativeTitleLockEntry
}{m: map[string]*nativeTitleLockEntry{}}

func lockNativeTitlePath(key string) func() {
	nativeTitleLocks.mu.Lock()
	e := nativeTitleLocks.m[key]
	if e == nil {
		e = &nativeTitleLockEntry{}
		nativeTitleLocks.m[key] = e
	}
	e.refs++
	nativeTitleLocks.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		nativeTitleLocks.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(nativeTitleLocks.m, key)
		}
		nativeTitleLocks.mu.Unlock()
	}
}

// WriteNativeTitle appends a native title record to Claude Code's transcript
// JSONL ("custom-title") or Codex's session_index.jsonl ("thread_name").
//
// Any engine other than "claude" or "codex" is a no-op returning (false, nil).
// When title is empty, it clears the native title only when the current native
// title still matches target.PreviousTitle so a newer CLI /rename is never
// clobbered.
func WriteNativeTitle(target NativeTitleTarget, title string) (written bool, err error) {
	engine := strings.ToLower(strings.TrimSpace(target.Engine))
	if engine != "claude" && engine != "codex" {
		return false, nil
	}
	title = model.TitleLine(strings.TrimSpace(title))
	if len([]rune(title)) > 200 {
		return false, fmt.Errorf("native title exceeds 200 runes")
	}
	if !validNativeSessionID(target.SessionID) {
		return false, fmt.Errorf("invalid native session id %q", target.SessionID)
	}
	if target.NativeHome == "" || !filepath.IsAbs(target.NativeHome) {
		return false, fmt.Errorf("native home must be an absolute path: %q", target.NativeHome)
	}
	if err := paths.ValidatePath(target.NativeHome); err != nil {
		return false, err
	}
	cleanHome := filepath.Clean(target.NativeHome)
	if err := paths.ValidatePath(cleanHome); err != nil {
		return false, err
	}
	canonicalHome := paths.Canonical(cleanHome)
	if canonicalHome == "" || !filepath.IsAbs(canonicalHome) {
		return false, fmt.Errorf("invalid canonical native home: %q", target.NativeHome)
	}
	if err := paths.ValidatePath(canonicalHome); err != nil {
		return false, err
	}

	switch engine {
	case "claude":
		return writeClaudeNativeTitle(cleanHome, canonicalHome, target, title)
	case "codex":
		return writeCodexNativeTitle(cleanHome, canonicalHome, target, title)
	default:
		return false, nil
	}
}

func validNativeSessionID(id string) bool {
	if id == "" || id == "." || strings.Contains(id, "..") || strings.ContainsAny(id, `/\`) {
		return false
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func writeClaudeNativeTitle(cleanHome, canonicalHome string, target NativeTitleTarget, title string) (bool, error) {
	transcriptPath := strings.TrimSpace(target.Transcript)
	if transcriptPath == "" {
		if target.CWD != "" {
			transcriptPath = ClaudeTranscriptPath(canonicalHome, target.CWD, target.SessionID)
		} else if found := claudeCandidateTranscripts(canonicalHome, target.SessionID); len(found) > 0 {
			transcriptPath = found[0]
		} else {
			return false, ErrNativeTranscriptPending
		}
	}
	if !filepath.IsAbs(transcriptPath) {
		return false, fmt.Errorf("claude transcript must be an absolute path: %q", transcriptPath)
	}
	if err := paths.ValidatePath(transcriptPath); err != nil {
		return false, err
	}
	cleanTr := filepath.Clean(transcriptPath)
	if err := paths.ValidatePath(cleanTr); err != nil {
		return false, err
	}
	base := filepath.Base(cleanTr)
	if base == "" || base == "." || base == ".." || !strings.HasSuffix(base, ".jsonl") || strings.ContainsAny(base, `/\`) {
		return false, fmt.Errorf("invalid claude transcript file name: %q", cleanTr)
	}

	projectsRoot := filepath.Join(canonicalHome, "projects")
	parentDir := filepath.Dir(cleanTr)
	canonicalParent := paths.Canonical(parentDir)
	relCanon, err := filepath.Rel(projectsRoot, canonicalParent)
	if err != nil || relCanon == "." || relCanon == ".." ||
		strings.HasPrefix(relCanon, ".."+string(filepath.Separator)) || filepath.IsAbs(relCanon) {
		return false, fmt.Errorf("claude transcript %q is outside %q", cleanTr, projectsRoot)
	}
	var candidateHomes []string
	addHomeSpelling := func(h string) {
		if h == "" || !filepath.IsAbs(h) {
			return
		}
		h = filepath.Clean(h)
		if paths.Canonical(h) != canonicalHome {
			return
		}
		for _, existing := range candidateHomes {
			if existing == h {
				return
			}
		}
		candidateHomes = append(candidateHomes, h)
	}
	addHomeSpelling(cleanHome)
	addHomeSpelling(canonicalHome)
	if dir := filepath.Dir(cleanHome); dir != cleanHome {
		addHomeSpelling(filepath.Join(paths.Canonical(dir), filepath.Base(cleanHome)))
	}
	if cfgDir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); cfgDir != "" {
		cleanCfg := filepath.Clean(cfgDir)
		addHomeSpelling(cleanCfg)
		if dir := filepath.Dir(cleanCfg); dir != cleanCfg {
			addHomeSpelling(filepath.Join(paths.Canonical(dir), filepath.Base(cleanCfg)))
		}
	}
	if userHome, uerr := os.UserHomeDir(); uerr == nil && userHome != "" && filepath.IsAbs(userHome) {
		cleanUserHome := filepath.Clean(userHome)
		addHomeSpelling(filepath.Join(cleanUserHome, ".claude"))
		if canonUserHome := paths.Canonical(cleanUserHome); canonUserHome != "" && canonUserHome != cleanUserHome {
			if rel, rerr := filepath.Rel(canonUserHome, canonicalHome); rerr == nil &&
				rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
				addHomeSpelling(filepath.Join(cleanUserHome, rel))
			}
		}
	}

	walkRel := ""
	for _, h := range candidateHomes {
		baseProjects := filepath.Join(h, "projects")
		if r, rerr := filepath.Rel(baseProjects, parentDir); rerr == nil &&
			r != "." && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) && !filepath.IsAbs(r) {
			walkRel = r
			break
		}
	}
	if walkRel == "" {
		return false, fmt.Errorf("claude transcript %q is outside %q", cleanTr, projectsRoot)
	}

	lockKey := filepath.Join(projectsRoot, relCanon, base)
	unlock := lockNativeTitlePath(lockKey)
	defer unlock()

	homeFD, err := openDirNoFollow(canonicalHome)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, ErrNativeTranscriptPending
		}
		return false, err
	}
	dirfd, err := walkSubdirsNoFollow(homeFD, append([]string{"projects"}, splitRelComponents(walkRel)...))
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, ErrNativeTranscriptPending
		}
		return false, err
	}
	defer unix.Close(dirfd)

	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, ErrNativeTranscriptPending
		}
		return false, err
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		return false, fmt.Errorf("claude transcript %q is not a regular file", cleanTr)
	}

	f, err := openRegularAt(dirfd, base, unix.O_RDWR|unix.O_APPEND, 0, cleanTr)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, ErrNativeTranscriptPending
		}
		return false, err
	}
	defer f.Close()

	curCustomTitle, err := claudeCustomTitleFromFile(f)
	if err != nil {
		return false, err
	}
	if !shouldWriteNativeTitle(curCustomTitle, title, target) {
		return false, nil
	}

	prefix, err := checkNativeAppendPrefix(f)
	if err != nil {
		return false, err
	}
	payload, err := json.Marshal(struct {
		Type        string `json:"type"`
		CustomTitle string `json:"customTitle"`
		SessionID   string `json:"sessionId"`
	}{
		Type:        "custom-title",
		CustomTitle: title,
		SessionID:   target.SessionID,
	})
	if err != nil {
		return false, err
	}
	if err := writeAtomicAppendLine(f, prefix, payload); err != nil {
		return false, err
	}
	return true, nil
}

// codexTitleOutcome distinguishes why writeCodexIndexTitle did or did not
// change session_index.jsonl. Callers must not push a clear to the Codex
// app-server when the PreviousTitle guard refused it.
type codexTitleOutcome uint8

const (
	codexTitleGuardRefused codexTitleOutcome = iota // clear refused, missing index, or nothing written
	codexTitleWritten
	codexTitleAlreadyMatched // non-empty title already equals the native title
)

func writeCodexNativeTitle(cleanHome, canonicalHome string, target NativeTitleTarget, title string) (bool, error) {
	// Serialize index write + app-server RPC per (home, sessionID) in-process so
	// concurrent renames of the same thread never reach the daemon out of order,
	// while still releasing the cross-process index flock before the RPC.
	order := lockNativeTitlePath(filepath.Join(canonicalHome, "session_index.jsonl") + "\x00app-server\x00" + target.SessionID)
	defer order()
	outcome, err := writeCodexIndexTitle(cleanHome, canonicalHome, target, title)
	if err != nil {
		return false, err
	}
	// The session_index.jsonl write is authoritative for Argo and its lock is
	// already released. Also tell a live Codex shared app-server (0.163+),
	// whose in-memory title and state_5.sqlite threads.name override
	// session_index.jsonl for Persona. Best-effort: a missing socket or a
	// failed/slow RPC never fails or delays the index update. A guard-refused
	// clear never reaches the app-server; a non-empty title already present in
	// the index still converges the daemon.
	if outcome == codexTitleWritten || (title != "" && outcome == codexTitleAlreadyMatched) {
		_ = syncCodexAppServerTitle(canonicalHome, target.SessionID, title)
	}
	return outcome == codexTitleWritten, nil
}

// writeCodexIndexTitle appends or clears the Codex session_index.jsonl record
// under its cross-process lock.
func writeCodexIndexTitle(cleanHome, canonicalHome string, target NativeTitleTarget, title string) (codexTitleOutcome, error) {
	indexPath := filepath.Join(canonicalHome, "session_index.jsonl")
	unlock := lockNativeTitlePath(indexPath)
	defer unlock()

	dirfd, err := openDirNoFollow(canonicalHome)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return codexTitleGuardRefused, ErrNativeTranscriptPending
		}
		return codexTitleGuardRefused, err
	}
	defer unix.Close(dirfd)

	var st unix.Stat_t
	if title == "" {
		if err := unix.Fstatat(dirfd, "session_index.jsonl", &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				// Never create session_index.jsonl (or its lock file) just to evaluate a clear.
				return codexTitleGuardRefused, nil
			}
			return codexTitleGuardRefused, err
		}
		if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
			return codexTitleGuardRefused, fmt.Errorf("codex session_index.jsonl is not a regular file")
		}
	}

	lockPath := filepath.Join(canonicalHome, "session_index.jsonl.lock")
	lockFile, err := openRegularAt(dirfd, "session_index.jsonl.lock", unix.O_RDWR|unix.O_CREAT, 0o600, lockPath)
	if err != nil {
		return codexTitleGuardRefused, err
	}
	defer lockFile.Close()
	for {
		err = unix.Flock(int(lockFile.Fd()), unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return codexTitleGuardRefused, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	defer func() { _ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN) }()

	if err := unix.Fstatat(dirfd, "session_index.jsonl", &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			return codexTitleGuardRefused, err
		}
		if title == "" {
			return codexTitleGuardRefused, nil
		}
	} else if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		return codexTitleGuardRefused, fmt.Errorf("codex session_index.jsonl is not a regular file")
	}

	flags := unix.O_RDWR | unix.O_APPEND
	mode := uint32(0)
	if title != "" {
		flags |= unix.O_CREAT
		mode = 0o600
	}
	f, err := openRegularAt(dirfd, "session_index.jsonl", flags, mode, indexPath)
	if err != nil {
		if title == "" && errors.Is(err, unix.ENOENT) {
			return codexTitleGuardRefused, nil
		}
		return codexTitleGuardRefused, err
	}
	defer f.Close()

	curTitle, err := codexThreadTitleFromFile(f, target.SessionID)
	if err != nil {
		return codexTitleGuardRefused, err
	}
	if !shouldWriteNativeTitle(curTitle, title, target) {
		if title == "" {
			return codexTitleGuardRefused, nil
		}
		return codexTitleAlreadyMatched, nil
	}

	if title == "" {
		if _, err := checkNativeAppendPrefix(f); err != nil {
			return codexTitleGuardRefused, err
		}
		if err := rewriteCodexIndexWithoutSession(dirfd, canonicalHome, f, target.SessionID); err != nil {
			return codexTitleGuardRefused, err
		}
		invalidateCodexTitleCache(indexPath, filepath.Join(cleanHome, "session_index.jsonl"))
		return codexTitleWritten, nil
	}

	prefix, err := checkNativeAppendPrefix(f)
	if err != nil {
		return codexTitleGuardRefused, err
	}
	payload, err := json.Marshal(struct {
		ID         string `json:"id"`
		ThreadName string `json:"thread_name"`
		UpdatedAt  string `json:"updated_at"`
	}{
		ID:         target.SessionID,
		ThreadName: title,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return codexTitleGuardRefused, err
	}
	if err := writeAtomicAppendLine(f, prefix, payload); err != nil {
		return codexTitleGuardRefused, err
	}
	invalidateCodexTitleCache(indexPath, filepath.Join(cleanHome, "session_index.jsonl"))
	return codexTitleWritten, nil
}

// codexAppServerControlTimeout bounds the best-effort Codex app-server title
// RPC so a stuck daemon never delays Argo's rename response or blocks other
// native title writes.
const codexAppServerControlTimeout = 800 * time.Millisecond

// codexAppServerControlSocket returns the dialable Unix socket behind
// <canonicalHome>/app-server-control/app-server-control.sock, resolving the
// symlink Codex 0.163+ creates into /tmp/codex-daemon-<uid>/<hash>. It
// returns "" when the socket is absent, dangling, not a socket, or not owned
// by the current user.
func codexAppServerControlSocket(canonicalHome string) string {
	alias := filepath.Join(canonicalHome, "app-server-control", "app-server-control.sock")
	st, err := os.Lstat(alias)
	if err != nil {
		return ""
	}
	path := alias
	if st.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(alias)
		if err != nil {
			return ""
		}
		path = resolved
		st, err = os.Lstat(path)
		if err != nil {
			return ""
		}
	}
	if st.Mode()&os.ModeSocket == 0 {
		return ""
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(sys.Uid) != os.Geteuid() {
		return ""
	}
	return path
}

type codexAppServerRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type codexAppServerError struct {
	Method  string
	Code    int
	Message string
}

func (e *codexAppServerError) Error() string {
	return fmt.Sprintf("codex app-server %s: %s (%d)", e.Method, e.Message, e.Code)
}

type codexAppServerResponse struct {
	ID     json.RawMessage         `json:"id"`
	Method string                  `json:"method"`
	Error  *codexAppServerRPCError `json:"error"`
}

// syncCodexAppServerTitle updates a Codex thread's title in a running
// app-server daemon so its memory and state_5.sqlite match
// session_index.jsonl. The daemon's control socket speaks WebSocket-framed
// JSON-RPC (initialize + initialized, then thread/name/set).
func syncCodexAppServerTitle(canonicalHome, sessionID, title string) error {
	socketPath := codexAppServerControlSocket(canonicalHome)
	if socketPath == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), codexAppServerControlTimeout)
	defer cancel()

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	conn, resp, err := websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	if err := codexAppServerCall(ctx, conn, 1, "initialize", map[string]any{
		"clientInfo": map[string]any{"name": "argo", "title": "Argo", "version": "1"},
	}); err != nil {
		return err
	}
	if err := codexAppServerSend(ctx, conn, map[string]any{
		"jsonrpc": "2.0",
		"method":  "initialized",
		"params":  map[string]any{},
	}); err != nil {
		return err
	}
	err = codexAppServerCall(ctx, conn, 2, "thread/name/set", map[string]any{
		"threadId": sessionID,
		"name":     title,
	})
	if title == "" && err != nil {
		// Older app-servers reject an empty string as invalid params
		// (-32602). Try the JSON null clearing shape once.
		var rpcErr *codexAppServerError
		if errors.As(err, &rpcErr) && rpcErr.Code == -32602 {
			err = codexAppServerCall(ctx, conn, 3, "thread/name/set", map[string]any{
				"threadId": sessionID,
				"name":     nil,
			})
		}
	}
	return err
}

func codexAppServerSend(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, b)
}

func codexAppServerCall(ctx context.Context, conn *websocket.Conn, id int, method string, params any) error {
	if err := codexAppServerSend(ctx, conn, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		return err
	}
	wantID := strconv.Itoa(id)
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg codexAppServerResponse
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		// Skip notifications and server requests; wait for our own reply.
		if msg.Method != "" || string(bytes.TrimSpace(msg.ID)) != wantID {
			continue
		}
		if msg.Error != nil {
			return &codexAppServerError{Method: method, Code: msg.Error.Code, Message: msg.Error.Message}
		}
		return nil
	}
}

func rewriteCodexIndexWithoutSession(dirfd int, canonicalHome string, f *os.File, sessionID string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	var tmpFile *os.File
	var tmpBase string
	for attempt := 0; attempt < 16; attempt++ {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return err
		}
		cand := fmt.Sprintf(".session_index.jsonl.tmp.%d.%s", os.Getpid(), hex.EncodeToString(rnd[:]))
		candPath := filepath.Join(canonicalHome, cand)
		tf, err := openRegularAt(dirfd, cand, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0o600, candPath)
		if err != nil {
			if errors.Is(err, unix.EEXIST) {
				continue
			}
			return err
		}
		tmpFile = tf
		tmpBase = cand
		break
	}
	if tmpFile == nil {
		return fmt.Errorf("create temp codex session_index: too many collisions")
	}
	renamed := false
	defer func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
		if !renamed {
			_ = unix.Unlinkat(dirfd, tmpBase, 0)
		}
	}()

	r := bufio.NewReaderSize(f, 32*1024)
	bw := bufio.NewWriterSize(tmpFile, 32*1024)
	var row struct {
		ID string `json:"id"`
	}
	const maxLongIndexLine = 1 << 20
	for {
		line, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			var full []byte
			full = append(full, line...)
			overflow := false
			for errors.Is(err, bufio.ErrBufferFull) {
				line, err = r.ReadSlice('\n')
				if !overflow {
					if len(full)+len(line) <= maxLongIndexLine {
						full = append(full, line...)
					} else {
						overflow = true
						if _, werr := bw.Write(full); werr != nil {
							return werr
						}
						full = nil
						if _, werr := bw.Write(line); werr != nil {
							return werr
						}
					}
				} else {
					if _, werr := bw.Write(line); werr != nil {
						return werr
					}
				}
			}
			if !overflow && len(full) > 0 {
				drop := false
				if trimmed := bytes.TrimSpace(full); len(trimmed) > 0 {
					row.ID = ""
					if json.Unmarshal(trimmed, &row) == nil && row.ID == sessionID {
						drop = true
					}
				}
				if !drop {
					if _, werr := bw.Write(full); werr != nil {
						return werr
					}
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return err
			}
			continue
		}
		if len(line) > 0 {
			drop := false
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				row.ID = ""
				if json.Unmarshal(trimmed, &row) == nil && row.ID == sessionID {
					drop = true
				}
			}
			if !drop {
				if _, werr := bw.Write(line); werr != nil {
					return werr
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		return err
	}
	if err := tmpFile.Close(); err != nil {
		tmpFile = nil
		return err
	}
	tmpFile = nil
	if err := unix.Renameat(dirfd, tmpBase, dirfd, "session_index.jsonl"); err != nil {
		return err
	}
	renamed = true
	return nil
}

func shouldWriteNativeTitle(cur, title string, target NativeTitleTarget) bool {
	if title != "" {
		return cur != title
	}
	if cur == "" {
		return false
	}
	if prev := model.TitleLine(strings.TrimSpace(target.PreviousTitle)); prev != "" && cur == prev {
		return true
	}
	for _, p := range target.PreviousTitles {
		if prev := model.TitleLine(strings.TrimSpace(p)); prev != "" && cur == prev {
			return true
		}
	}
	return false
}

func writeAtomicAppendLine(f *os.File, prefix, payload []byte) error {
	buf := make([]byte, 0, len(prefix)+len(payload)+1)
	buf = append(buf, prefix...)
	buf = append(buf, payload...)
	buf = append(buf, '\n')
	n, err := f.Write(buf)
	if err != nil {
		return err
	}
	if n != len(buf) {
		return io.ErrShortWrite
	}
	return nil
}

func checkNativeAppendPrefix(f *os.File) ([]byte, error) {
	const (
		recentWindow = 500 * time.Millisecond
		maxRetries   = 3
		retryDelay   = 50 * time.Millisecond
	)
	var last [1]byte
	for attempt := 0; ; attempt++ {
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		size := info.Size()
		if size == 0 {
			return nil, nil
		}
		n, rerr := f.ReadAt(last[:], size-1)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, rerr
		}
		if n == 0 {
			if attempt < maxRetries {
				time.Sleep(retryDelay)
				continue
			}
			return nil, ErrNativeTranscriptMidWrite
		}
		if last[0] == '\n' {
			return nil, nil
		}
		if time.Since(info.ModTime()) < recentWindow {
			if attempt < maxRetries {
				time.Sleep(retryDelay)
				continue
			}
			return nil, ErrNativeTranscriptMidWrite
		}
		return []byte{'\n'}, nil
	}
}

func openDirNoFollow(canonicalAbs string) (int, error) {
	if !filepath.IsAbs(canonicalAbs) {
		return -1, fmt.Errorf("path must be absolute: %q", canonicalAbs)
	}
	clean := filepath.Clean(canonicalAbs)
	fd, err := unix.Open(clean, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			if info, lerr := os.Lstat(clean); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
				if _, serr := os.Stat(clean); errors.Is(serr, os.ErrNotExist) {
					return -1, unix.ENOENT
				}
			}
		}
		return -1, err
	}
	return fd, nil
}

// walkSubdirsNoFollow consumes startFD (closing it on every step/error) and
// returns a pinned directory fd opened component-by-component with O_NOFOLLOW.
func walkSubdirsNoFollow(startFD int, parts []string) (int, error) {
	fd := startFD
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." || strings.ContainsAny(part, `/\`) {
			unix.Close(fd)
			return -1, fmt.Errorf("invalid directory component %q", part)
		}
		next, err := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func splitRelComponents(rel string) []string {
	if rel == "" || rel == "." {
		return nil
	}
	return strings.Split(filepath.ToSlash(rel), "/")
}

func openRegularAt(dirfd int, base string, flags int, mode uint32, displayPath string) (*os.File, error) {
	fd, err := unix.Openat(dirfd, base, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, mode)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: displayPath, Err: err}
	}
	f := os.NewFile(uintptr(fd), displayPath)
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, &os.PathError{Op: "openat", Path: displayPath, Err: paths.ErrNotRegular}
	}
	if fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0); err == nil {
		_, _ = unix.FcntlInt(uintptr(fd), unix.F_SETFL, fl&^unix.O_NONBLOCK)
	}
	return f, nil
}

var customTitleNeedle = []byte(`"custom-title"`)

func claudeCustomTitleFromFile(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	size := info.Size()
	if size == 0 {
		return "", nil
	}
	const (
		chunkSize    = 64 << 10
		maxTitleLine = 64 << 10
	)
	overlap := len(customTitleNeedle) - 1
	bufSize := int64(chunkSize + overlap)
	if bufSize > size {
		bufSize = size
	}
	chunkBuf := make([]byte, bufSize)
	var backBuf, fwdBuf, lineBuf []byte

	for cursor := size; cursor > 0; {
		readStart := cursor - chunkSize
		if readStart < 0 {
			readStart = 0
		}
		readEnd := cursor + int64(overlap)
		if readEnd > size {
			readEnd = size
		}
		n, rerr := f.ReadAt(chunkBuf[:readEnd-readStart], readStart)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return "", rerr
		}
		chunk := chunkBuf[:n]
		chunkEndOff := readStart + int64(n)
		if n > 0 && bytes.Contains(chunk, customTitleNeedle) {
			searchEnd := len(chunk)
			for searchEnd >= len(customTitleNeedle) {
				idx := bytes.LastIndex(chunk[:searchEnd], customTitleNeedle)
				if idx < 0 {
					break
				}
				matchOff := readStart + int64(idx)

				var lineStart int64
				foundStart := false
				if nl := bytes.LastIndexByte(chunk[:idx], '\n'); nl >= 0 {
					lineStart = readStart + int64(nl) + 1
					foundStart = true
				} else if readStart == 0 {
					lineStart = 0
					foundStart = true
				} else {
					backLimit := matchOff - maxTitleLine
					if backLimit < 0 {
						backLimit = 0
					}
					if backLen := readStart - backLimit; backLen > 0 {
						if cap(backBuf) < int(backLen) {
							backBuf = make([]byte, backLen)
						} else {
							backBuf = backBuf[:backLen]
						}
						bn, berr := f.ReadAt(backBuf, backLimit)
						if berr != nil && !errors.Is(berr, io.EOF) {
							return "", berr
						}
						if nl := bytes.LastIndexByte(backBuf[:bn], '\n'); nl >= 0 {
							lineStart = backLimit + int64(nl) + 1
							foundStart = true
						} else if backLimit == 0 {
							lineStart = 0
							foundStart = true
						}
					}
				}
				if !foundStart {
					break
				}

				afterMatch := idx + len(customTitleNeedle)
				maxEnd := lineStart + maxTitleLine + 1
				if maxEnd > size {
					maxEnd = size
				}
				var lineEnd int64
				foundEnd := false
				if nl := bytes.IndexByte(chunk[afterMatch:], '\n'); nl >= 0 {
					lineEnd = readStart + int64(afterMatch+nl)
					foundEnd = true
				} else if chunkEndOff >= size {
					lineEnd = size
					foundEnd = true
				} else if chunkEndOff < maxEnd {
					fwdLen := maxEnd - chunkEndOff
					if cap(fwdBuf) < int(fwdLen) {
						fwdBuf = make([]byte, fwdLen)
					} else {
						fwdBuf = fwdBuf[:fwdLen]
					}
					fn, ferr := f.ReadAt(fwdBuf, chunkEndOff)
					if ferr != nil && !errors.Is(ferr, io.EOF) {
						return "", ferr
					}
					if nl := bytes.IndexByte(fwdBuf[:fn], '\n'); nl >= 0 {
						lineEnd = chunkEndOff + int64(nl)
						foundEnd = true
					} else if chunkEndOff+int64(fn) >= size {
						lineEnd = size
						foundEnd = true
					}
				}

				if foundEnd && lineEnd >= lineStart && lineEnd-lineStart <= maxTitleLine {
					var line []byte
					if lineStart >= readStart && lineEnd <= chunkEndOff {
						line = chunk[lineStart-readStart : lineEnd-readStart]
					} else {
						lineLen := lineEnd - lineStart
						if cap(lineBuf) < int(lineLen) {
							lineBuf = make([]byte, lineLen)
						} else {
							lineBuf = lineBuf[:lineLen]
						}
						ln, lerr := f.ReadAt(lineBuf, lineStart)
						if lerr != nil && !errors.Is(lerr, io.EOF) {
							return "", lerr
						}
						line = lineBuf[:ln]
					}
					var rec struct {
						Type            string  `json:"type"`
						CustomTitle     *string `json:"customTitle"`
						IsSidechain     bool    `json:"isSidechain"`
						ParentToolUseID string  `json:"parent_tool_use_id"`
					}
					if json.Unmarshal(bytes.TrimSpace(line), &rec) == nil &&
						rec.Type == "custom-title" && !rec.IsSidechain && rec.ParentToolUseID == "" && rec.CustomTitle != nil {
						return model.TitleLine(*rec.CustomTitle), nil
					}
				}

				if lineStart <= readStart {
					break
				}
				searchEnd = int(lineStart - readStart - 1)
			}
		}
		cursor = readStart
	}
	return "", nil
}

func codexThreadTitleFromFile(f *os.File, sessionID string) (string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	r := bufio.NewReaderSize(f, 32*1024)
	var cur string
	var row struct {
		ID         string `json:"id"`
		ThreadName string `json:"thread_name"`
	}
	const maxLongIndexLine = 1 << 20
	for {
		line, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			var full []byte
			full = append(full, line...)
			keep := true
			for errors.Is(err, bufio.ErrBufferFull) {
				line, err = r.ReadSlice('\n')
				if keep {
					if len(full)+len(line) <= maxLongIndexLine {
						full = append(full, line...)
					} else {
						keep = false
						full = nil
					}
				}
			}
			if keep && len(full) > 0 {
				row.ID, row.ThreadName = "", ""
				if json.Unmarshal(bytes.TrimSpace(full), &row) == nil && row.ID == sessionID {
					cur = model.TitleLine(row.ThreadName)
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					return cur, nil
				}
				return "", err
			}
			continue
		}
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				row.ID, row.ThreadName = "", ""
				if json.Unmarshal(trimmed, &row) == nil && row.ID == sessionID {
					cur = model.TitleLine(row.ThreadName)
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return cur, nil
			}
			return "", err
		}
	}
}
