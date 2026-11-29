package providers

// NativeTurns observes hand-started conversations without a run or hooks.
// Bootstrap and catch-up read at most a tail window, then only appended,
// complete records. Hundreds of quiet sessions cost one stat each, not a
// full replay. The existing native collectors remain the state authority.
import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
)

const NativeTurnBytes = 2 << 20

type NativeTurns struct {
	mu      sync.Mutex
	tails   map[string]*nativeTurn
	scratch []byte
}

type nativeTurn struct {
	info      os.FileInfo
	ready     bool // the last read completed successfully for info
	offset    int64
	used      time.Time
	lead      model.Agent
	claude    *claudeFile
	codex     *codexCollector
	cfile     *codexFile
	bytesRead int64
}

func newNativeTurn(s ManualSession) *nativeTurn {
	t := &nativeTurn{lead: model.Agent{ID: s.ID, Kind: s.Engine, Source: s.Transcript}}
	if s.Engine == "claude" {
		t.claude = newClaudeFile(s.Transcript)
	} else {
		t.codex = newCodexCollector(t.lead)
		t.cfile = &codexFile{seen: map[string]bool{}}
	}
	return t
}

// Cached returns only a previously parsed, unchanged native file. Fast live
// publication must not wait for a cold parser or read transcript contents.
func (n *NativeTurns) Cached(s ManualSession) (model.Agent, bool) {
	if !n.mu.TryLock() {
		return model.Agent{}, false
	}
	defer n.mu.Unlock()
	t := n.tails[s.Engine+"\x00"+s.ID+"\x00"+s.Transcript]
	if t == nil || !t.ready {
		return model.Agent{}, false
	}
	info, err := os.Stat(s.Transcript)
	if err != nil || !os.SameFile(t.info, info) || info.Size() != t.info.Size() || !info.ModTime().Equal(t.info.ModTime()) {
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
	n.mu.Lock()
	defer n.mu.Unlock()
	info, err := os.Stat(s.Transcript)
	if err != nil {
		return model.Agent{}, err
	}
	key := s.Engine + "\x00" + s.ID + "\x00" + s.Transcript
	if n.tails == nil {
		n.tails = map[string]*nativeTurn{}
	}
	t := n.tails[key]
	if t == nil || !os.SameFile(t.info, info) || info.Size() < t.offset || (info.Size() == t.info.Size() && !info.ModTime().Equal(t.info.ModTime())) || info.Size()-t.offset > NativeTurnBytes {
		if s.Engine == "codex" {
			meta, err := readCodexMeta(s.Transcript)
			if err != nil {
				return model.Agent{}, err
			}
			if str(meta["id"]) != s.ID {
				return model.Agent{}, fmt.Errorf("记录所属线程与会话不符")
			}
		}
		t = newNativeTurn(s)
		t.info = info
		n.tails[key] = t
		// Cache lifetime follows the external list's retention window. No
		// small LRU that would replay every row on a machine with many CLIs.
		for k, old := range n.tails {
			if time.Since(old.used) > 30*time.Minute && k != key {
				delete(n.tails, k)
			}
		}
	}
	t.ready = false
	t.used = time.Now()
	if info.Size() == t.offset {
		t.info, t.ready = info, true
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
	if cap(n.scratch) < size {
		n.scratch = make([]byte, size)
	}
	data := n.scratch[:size]
	read, err := f.ReadAt(data, start)
	if err != nil && err != io.EOF {
		return model.Agent{}, err
	}
	if read != size {
		return model.Agent{}, fmt.Errorf("原生记录长度已改变，请重试")
	}
	t.bytesRead += int64(read)
	if start > t.offset {
		// A bounded bootstrap may start inside a giant record. Drop that
		// fragment, never decode it or infer a turn's end from silence.
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			start += int64(i + 1)
			data = data[i+1:]
		} else {
			t.offset = info.Size()
			t.info, t.ready = info, true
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
		line := data[:i]
		data = data[i+1:]
		start += int64(i + 1)
		var o object
		if len(bytes.TrimSpace(line)) == 0 {
			t.offset = start
			continue
		}
		if err := json.Unmarshal(line, &o); err != nil {
			return model.Agent{}, fmt.Errorf("原生记录格式无效：%w", err)
		}
		{
			if s.Engine == "claude" {
				// Sidechains belong to another conversation; the registry binds the
				// root. Never treat their answers as this CLI's completion.
				if o["isSidechain"] != true && (str(o["sessionId"]) == "" || str(o["sessionId"]) == s.ID) {
					t.claude.applyRecord(o, &t.lead, nil, map[string]string{}, time.Time{})
					t.claudeCache(o)
				}
			} else {
				t.codex.apply(t.cfile, s.ID, o)
			}
		}
		t.offset = start
	}
	t.info, t.ready = info, true
	return t.agent(), nil
}

// Only this external-session reader infers an expiry. The timestamp is the
// latest assistant usage record, never mtime, a registry heartbeat or a tool
// result. A positive 1h write selects 1h; read-only/unspecified writes select
// 5m. Mixed TTL prefixes and server-side cache eviction remain unknown.
func (t *nativeTurn) claudeCache(o object) {
	usage := obj(nested(o["message"], "usage"))
	if str(o["type"]) != "assistant" || usage == nil {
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
		return t.codex.agents[t.lead.ID].Clone()
	}
	return t.lead.Clone()
}
