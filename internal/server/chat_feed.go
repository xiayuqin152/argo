package server

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"

	"loom/internal/agent/providers"
	"loom/internal/events"
)

// The window socket only hints which visible conversations may have advanced.
// Content, cursors and identity changes still go through terminalChat.
type chatFeed struct{ s *Server }

type chatTarget struct {
	ID      string `json:"id"`
	WS      string `json:"ws"`
	Session string `json:"session"`
	Size    int64  `json:"size"`
}

type chatSub context.CancelFunc

func (c chatSub) Close()                { c() }
func (chatSub) Inbound(json.RawMessage) {}

func (f chatFeed) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	var p struct {
		Terminals []chatTarget `json:"terminals"`
	}
	if err := req.Decode(&p); err != nil {
		return nil, err
	}
	targets := make(map[string]chatTarget, len(p.Terminals))
	for _, t := range p.Terminals {
		if t.ID == "" || t.WS == "" || t.Session == "" || t.Size < 0 {
			return nil, events.Errorf(events.CodeInvalid, "会话监听参数有误")
		}
		targets[t.ID] = t
	}
	if len(targets) == 0 {
		return nil, events.Errorf(events.CodeInvalid, "请选择要监听的终端")
	}
	// Neither PTY observation nor native session discovery may block the
	// read loop used by all other feeds on the same connection.
	ctx, cancel := context.WithCancel(f.s.ctx)
	if !f.s.goBG(func() {
		defer cancel()
		f.watch(ctx, targets, sink)
	}) {
		cancel()
		return nil, events.Errorf(events.CodeUnavailable, "Argo 正在停止")
	}
	return chatSub(cancel), nil
}

func (f chatFeed) watch(ctx context.Context, targets map[string]chatTarget, sink events.Sink) {
	terms, err := f.s.PTY.ListContext(ctx)
	if err != nil {
		sink.End(events.CodeEnded, "终端列表暂时不可用")
		return
	}
	// Resolve paths from the same bindings as an ordinary chat page. A
	// client can name a conversation but cannot supply a filesystem path.
	byPath := make(map[string][]chatTarget)
	dirs := make(map[string][]string)
	var matcher *externalWorkspaceMatcher
	for _, info := range terms {
		if ctx.Err() != nil {
			return
		}
		t, ok := targets[info.ID]
		if !ok || !info.Alive {
			continue
		}
		if info.External && info.WS == "" {
			if matcher == nil {
				m := f.s.newExternalWorkspaceMatcher()
				matcher = &m
			}
			info = matcher.resolve(info, t.WS)
		}
		if t.WS != info.WS {
			continue
		}
		origin, path, lc, _, _, cleared, _, err := f.s.chatSourceFromTerminal(info, t.Session)
		if err != nil || !lc.Alive || cleared || origin.Session != t.Session || !origin.Valid() {
			continue
		}
		path = providers.SessionDir(path)
		if path == "" {
			continue
		}
		if byPath[path] == nil {
			dir := filepath.Dir(path)
			dirs[dir] = append(dirs[dir], path)
		}
		byPath[path] = append(byPath[path], t)
	}
	send := func(ids []string) {
		if len(ids) != 0 && ctx.Err() == nil {
			b, _ := json.Marshal(ids)
			sink.Send(b)
		}
	}
	changed := func(paths []string) {
		var ids []string
		for _, path := range paths {
			for _, t := range byPath[path] {
				ids = append(ids, t.ID)
			}
		}
		send(ids)
	}
	// A missing directory or exhausted watch quota must not cost the other
	// panes their updates. Every pane also has its ordinary read timer.
	var catchUp []string
	for _, paths := range dirs {
		if ctx.Err() != nil {
			return
		}
		stop, err := f.s.watches.WatchFiles(paths, changed)
		if err != nil {
			log.Printf("chat: %v", err)
			continue
		}
		defer stop()
		// Close the gap between the page's last read and the watch going live.
		for _, path := range paths {
			st, err := os.Stat(path)
			for _, t := range byPath[path] {
				if err == nil && st.Size() != t.Size || os.IsNotExist(err) && t.Size != 0 {
					catchUp = append(catchUp, t.ID)
				}
			}
		}
	}
	send(catchUp)
	<-ctx.Done()
}
