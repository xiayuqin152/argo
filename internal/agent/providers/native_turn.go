package providers

// NativeTurns observes hand-started conversations without a run or hooks.
// Bootstrap and catch-up read at most a tail window, then only appended,
// complete records. Hundreds of quiet sessions cost one stat each, not a
// full replay. The existing native collectors remain the state authority.
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/perfmode"
)

const (
	NativeTurnBytes       = 2 << 20
	nativeTurnStaleAge    = 12 * time.Hour
	ecoNativeTurnStaleAge = 30 * time.Minute
)

func effectiveNativeTurnStaleAge() time.Duration {
	return perfmode.Pick(nativeTurnStaleAge, ecoNativeTurnStaleAge)
}

var (
	ephemeral1hNeedle = []byte("ephemeral_1h_")
	nativeTurnBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 64<<10)
			return &b
		},
	}
)

type NativeTurns struct {
	mu    sync.Mutex
	tails map[string]*nativeTurn
}

type nativeTurn struct {
	mu        sync.Mutex
	stamp     TranscriptStamp
	ready     bool // the last read completed successfully for stamp
	offset    int64
	skipLine  bool // currently discarding the rest of an oversized line (>NativeTurnBytes)
	used      time.Time
	lead      model.Agent
	claude    *claudeFile
	codex     *codexCollector
	cfile     *codexFile
	bytesRead int64
}

func newNativeTurn(s ManualSession) *nativeTurn {
	t := &nativeTurn{}
	t.reset(s)
	return t
}

func (t *nativeTurn) reset(s ManualSession) {
	t.stamp = TranscriptStamp{}
	t.ready = false
	t.offset = 0
	t.skipLine = false
	t.bytesRead = 0
	t.lead = model.Agent{ID: s.ID, Kind: s.Engine, Source: s.Transcript}
	if s.Engine == "claude" {
		t.claude = newClaudeFile(s.Transcript)
		t.codex = nil
		t.cfile = nil
	} else {
		t.claude = nil
		t.codex = newCodexCollector(t.lead)
		t.cfile = &codexFile{seen: map[string]bool{}}
	}
}

// Cached returns only a previously parsed, unchanged native file. Fast live
// publication must not wait for a cold parser or read transcript contents.
func (n *NativeTurns) Cached(s ManualSession) (model.Agent, bool) {
	if !n.mu.TryLock() {
		return model.Agent{}, false
	}
	t := n.tails[s.Engine+"\x00"+s.ID+"\x00"+s.Transcript]
	n.mu.Unlock()
	if t == nil || !t.mu.TryLock() {
		return model.Agent{}, false
	}
	defer t.mu.Unlock()
	if !t.ready {
		return model.Agent{}, false
	}
	info, err := os.Stat(s.Transcript)
	if err != nil || StampTranscript(info) != t.stamp {
		return model.Agent{}, false
	}
	return t.agent(), true
}

// Snapshot never starts a background reader. A missing/unreadable transcript
// is an error, not evidence of completion. Callers decide when to observe.
func (n *NativeTurns) Snapshot(ctx context.Context, s ManualSession) (model.Agent, error) {
	if s.ID == "" || s.Transcript == "" || (s.Engine != "claude" && s.Engine != "codex") {
		return model.Agent{}, fmt.Errorf("没有已绑定的原生会话")
	}
	key := s.Engine + "\x00" + s.ID + "\x00" + s.Transcript
	n.mu.Lock()
	if n.tails == nil {
		n.tails = map[string]*nativeTurn{}
	}
	t := n.tails[key]
	if t == nil {
		t = newNativeTurn(s)
		t.used = time.Now()
		n.tails[key] = t
		// Cache lifetime follows the external list's retention window. No
		// small LRU that would replay every row on a machine with many CLIs.
		for k, old := range n.tails {
			if k == key {
				continue
			}
			if old.mu.TryLock() {
				stale := time.Since(old.used) > effectiveNativeTurnStaleAge()
				old.mu.Unlock()
				if stale {
					delete(n.tails, k)
				}
			}
		}
	}
	n.mu.Unlock()

	t.mu.Lock()
	defer t.mu.Unlock()
	t.used = time.Now()

	info, err := os.Stat(s.Transcript)
	if err != nil {
		t.ready = false
		return model.Agent{}, err
	}
	stamp := StampTranscript(info)
	// A successful poll may have stopped before a partial final line.
	// Preserve its start offset until new bytes actually arrive.
	if t.ready && stamp == t.stamp {
		return t.agent(), nil
	}
	t.ready = false
	reset := stamp.Identity != t.stamp.Identity || stamp.Size < t.offset ||
		(stamp.Size == t.stamp.Size && stamp != t.stamp) || stamp.Size-t.offset > NativeTurnBytes
	if info.Size() > 0 && (reset || info.Size() != t.offset) {
		if err := stamp.WaitStable(ctx); err != nil {
			return model.Agent{}, err
		}
	}
	if reset {
		if s.Engine == "codex" {
			meta, err := readCodexMetaWire(s.Transcript)
			if err != nil {
				return model.Agent{}, err
			}
			if meta.ID != s.ID {
				return model.Agent{}, fmt.Errorf("记录所属线程与会话不符")
			}
		}
		t.reset(s)
		t.stamp = stamp
		t.used = time.Now()
	}
	if info.Size() == t.offset {
		t.stamp, t.ready = stamp, true
		return t.agent(), nil
	}
	f, err := os.Open(s.Transcript)
	if err != nil {
		return model.Agent{}, err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil {
		return model.Agent{}, err
	}
	if !os.SameFile(current, info) {
		return model.Agent{}, fmt.Errorf("原生记录已替换，请重试")
	}
	start := t.offset
	if info.Size()-start > NativeTurnBytes {
		start = info.Size() - NativeTurnBytes
		if t.cfile != nil {
			t.cfile.turnEvents = true
		}
	}
	size := int(info.Size() - start)
	bp := nativeTurnBufPool.Get().(*[]byte)
	if cap(*bp) < size {
		*bp = make([]byte, size)
	}
	data := (*bp)[:size]
	defer func() {
		if cap(*bp) <= 256<<10 {
			*bp = (*bp)[:0]
			nativeTurnBufPool.Put(bp)
		}
	}()
	read, err := f.ReadAt(data, start)
	if err != nil && err != io.EOF {
		return model.Agent{}, err
	}
	if read != size {
		return model.Agent{}, fmt.Errorf("原生记录长度已改变，请重试")
	}
	t.bytesRead += int64(read)
	if err := ctx.Err(); err != nil {
		return model.Agent{}, err
	}
	if start > t.offset || t.skipLine {
		// A bounded bootstrap (or continuation of an oversized record) may sit
		// inside a giant record. Drop through its terminating newline, never
		// decode tail fragments or infer a turn's end from silence.
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			start += int64(i + 1)
			data = data[i+1:]
			t.offset = start
			t.skipLine = false
		} else {
			t.offset = info.Size()
			t.skipLine = true
			t.stamp, t.ready = stamp, true
			return t.agent(), nil
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return model.Agent{}, err
		}
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		line := data[:i+1]
		data = data[i+1:]
		start += int64(i + 1)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			t.offset = start
			continue
		}
		if s.Engine == "claude" {
			if !t.claude.keepRecord(line) {
				if trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
					if !json.Valid(trimmed) || (trimmed[0] != '{' && !bytes.Equal(trimmed, []byte("null"))) {
						return model.Agent{}, fmt.Errorf("原生记录格式无效：invalid json")
					}
				}
				t.offset = start
				continue
			}
			if err := t.applyClaudeLine(s.ID, trimmed); err != nil {
				return model.Agent{}, fmt.Errorf("原生记录格式无效：%w", err)
			}
		} else {
			t0, t1, t2 := codexLeadingTypes(trimmed)
			keep := codexRecordTypes(t0, t1, t2) || (string(t0) == "response_item" && string(t1) == "custom_tool_call_output" && (t.cfile.needsScriptOutput(t.codex.agents[s.ID]) || bytes.Contains(trimmed[:min(len(trimmed), 1024)], scriptRunning)))
			if !keep {
				if len(t0) == 0 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
					if !json.Valid(trimmed) || (trimmed[0] != '{' && !bytes.Equal(trimmed, []byte("null"))) {
						return model.Agent{}, fmt.Errorf("原生记录格式无效：invalid json")
					}
				}
				t.offset = start
				continue
			}
			t.cfile.jsonl.recordStart, t.cfile.jsonl.offset = t.offset, start
			if err := t.applyCodexLine(s.ID, trimmed); err != nil {
				return model.Agent{}, fmt.Errorf("原生记录格式无效：%w", err)
			}
		}
		t.offset = start
	}
	t.stamp, t.ready = stamp, true
	return t.agent(), nil
}

func (t *nativeTurn) applyClaudeLine(sessionID string, line []byte) error {
	fallback := func() error {
		var o object
		if err := json.Unmarshal(line, &o); err != nil {
			return err
		}
		// Sidechains and subagent records belong to another conversation; the
		// registry binds the root. Never treat their answers or usage as this
		// CLI's completion.
		if o["isSidechain"] != true && str(o["parent_tool_use_id"]) == "" && (str(o["sessionId"]) == "" || str(o["sessionId"]) == sessionID) {
			t.claude.applyRecord(o, &t.lead, nil, nil, time.Time{})
			t.claudeCache(o)
		}
		return nil
	}
	var w claudeWireRecord
	if err := json.Unmarshal(line, &w); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return fallback()
		}
		return err
	}
	if w.IsSidechain || w.ParentToolUseID != "" || (w.SessionID != "" && w.SessionID != sessionID) {
		return nil
	}
	needFallback, err := t.claude.applyWire(&w, &t.lead, nil, nil, time.Time{})
	if err != nil {
		return err
	}
	if needFallback {
		return fallback()
	}
	t.claudeCacheWire(&w)
	return nil
}

func (t *nativeTurn) applyCodexLine(sessionID string, line []byte) error {
	if err := t.codex.codexApplyWire(t.cfile, sessionID, line); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			trimmed := trimCodexCommand(line)
			var o object
			if err := json.Unmarshal(trimmed, &o); err != nil {
				return err
			}
			t.codex.apply(t.cfile, sessionID, o)
			return nil
		}
		return err
	}
	return nil
}

func (t *nativeTurn) claudeCacheWire(w *claudeWireRecord) {
	if w.Type != "assistant" || w.Message == nil || w.Message.Usage == nil || w.IsAPIErrorMessage || w.Message.Model == "<synthetic>" {
		return
	}
	u := &t.lead.Usage
	uw := w.Message.Usage
	u.Context = int(uw.InputTokens) + int(uw.CacheCreationInputTokens) + int(uw.CacheReadInputTokens)
	u.At = when(w.Timestamp)
	u.Cache = nil
	if u.At.IsZero() {
		return
	}
	ttl := 5 * time.Minute
	if cb := bytes.TrimSpace(uw.CacheCreation); len(cb) > 0 && cb[0] == '{' && bytes.Contains(cb, ephemeral1hNeedle) {
		var cc map[string]any
		if json.Unmarshal(cb, &cc) == nil {
			for key, value := range cc {
				if n, ok := value.(float64); ok && n > 0 && strings.HasPrefix(key, "ephemeral_1h_") {
					ttl = time.Hour
					break
				}
			}
		}
	}
	u.Cache = &model.PromptCache{ExpiresAt: u.At.Add(ttl)}
}

// Only this external-session reader infers an expiry. The timestamp is the
// latest assistant usage record, never mtime, a registry heartbeat or a tool
// result. A positive 1h write selects 1h; read-only/unspecified writes select
// 5m. Mixed TTL prefixes and server-side cache eviction remain unknown.
func (t *nativeTurn) claudeCache(o object) {
	msg := obj(o["message"])
	usage := obj(msg["usage"])
	if str(o["type"]) != "assistant" || usage == nil || o["isApiErrorMessage"] == true || str(msg["model"]) == "<synthetic>" {
		return
	}
	u := &t.lead.Usage
	u.Context, u.At = claudeContextTokens(usage), when(o["timestamp"])
	u.Cache = nil
	if u.At.IsZero() {
		return
	}
	ttl := 5 * time.Minute
	for key, value := range obj(usage["cache_creation"]) {
		if n, ok := value.(float64); ok && n > 0 && strings.HasPrefix(key, "ephemeral_1h_") {
			ttl = time.Hour
		}
	}
	u.Cache = &model.PromptCache{ExpiresAt: u.At.Add(ttl)}
}

func (t *nativeTurn) agent() model.Agent {
	if t.codex != nil {
		return t.codex.agentSnapshot(t.lead.ID, t.cfile)
	}
	a := t.lead.Clone()
	markQuota(&a, "claude")
	return a
}
