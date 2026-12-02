package server

import (
	"encoding/json"
	"log"

	"loom/internal/events"
	"loom/internal/watch"
)

// watchQueue bounds the events waiting for one page. The snapshot alone is
// one message per root of the context.
const watchQueue = 256

// watchFeed is the "watch" feed of the window socket: git changes and
// watch-coverage notifications for the roots of the context the page shows,
// and {type:"worktrees", root:<common dir>} when what the workspace's Project
// shows of a repository's linked worktrees changed (D65): the page re-reads
// its workspaces.
//
// Subscribing compares every file's stat, including changes made outside the
// recursive watch coverage or while the context was closed, and then tells the
// page to read git status for each root. Subscribing again for another
// context opens the new scope before the old one is closed, so roots both
// share keep their watch (the hub counts references per root) and only the
// roots that left are released.
type watchFeed struct{ s *Server }

func (f watchFeed) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	s := f.s
	var p struct {
		Roots []string `json:"roots"`
	}
	if err := req.Decode(&p); err != nil {
		return nil, err
	}
	ws, err := s.workspaceOf(req.WS)
	if err != nil {
		return nil, feedError(err)
	}
	roots, err := scope(ws, p.Roots)
	if err != nil {
		return nil, feedError(err)
	}
	// Track which roots are already continuously watched so we only invalidate
	// git status cache entries for cold roots that may have missed edits.
	wasWatching := make([]bool, len(roots))
	for i, root := range roots {
		wasWatching[i] = s.watches.Watching(root)
	}
	sub, err := s.watches.SubscribeContext(roots)
	if err != nil {
		log.Printf("watch: %v", err)
		return nil, events.Errorf(events.CodeUnavailable, "文件监听不可用")
	}
	var cold []string
	for i, root := range roots {
		if !wasWatching[i] || !s.watches.Watching(root) {
			cold = append(cold, root)
		}
	}
	// Edits made while no client watched a root produced no event. Drop cached
	// git status only for newly watched roots so unrelated continuously watched
	// repositories keep their cached status and parsed config upstreams.
	s.gitCache.invalidateRoots(cold)
	for _, root := range roots {
		s.index.Refresh(root)
	}
	// The subscription is now the one that decides what is watched; tell the
	// page to read git status for these roots. It arrives after the cache was
	// dropped, so the page's own first refresh can no longer race a stale
	// answer, and it is sent per root in subscription order.
	for _, root := range roots {
		b, _ := json.Marshal(watch.Event{Type: "git", Root: root})
		sink.Send(b)
	}
	seenFull := s.linked.snapshotFullSeq()
	if !s.goBG(func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case ev, ok := <-sub.C:
				if !ok {
					sink.End(events.CodeEnded, "文件监听已停止")
					return
				}
				if ev.Type == "worktrees" {
					if !s.linked.inProject(ev.Root, ws.ProjectID) {
						continue
					}
					if ev.Root != "" {
						cur := s.linked.fullSignalSeq(ev.Root)
						if cur == seenFull[ev.Root] {
							b, _ := json.Marshal(struct {
								Type  string `json:"type"`
								Root  string `json:"root"`
								Scope string `json:"scope"`
							}{Type: ev.Type, Root: ev.Root, Scope: "files"})
							if !sink.Send(b) {
								return
							}
							continue
						}
						seenFull[ev.Root] = cur
					}
				}
				b, _ := json.Marshal(ev)
				if !sink.Send(b) {
					return
				}
			}
		}
	}) {
		sub.Close()
		return nil, events.Errorf(events.CodeUnavailable, "Argo 正在停止")
	}
	return watchSub{sub}, nil
}

type watchSub struct{ sub *watch.Sub }

func (w watchSub) Close() { w.sub.Close() }

// Inbound: the page sends nothing on this feed.
func (watchSub) Inbound(json.RawMessage) {}

// WatchFiles subscribes roots to file and git changes on the server's watch
// hub (the review view's refresh, WF-06); the caller closes the Sub.
func (s *Server) WatchFiles(roots []string) (*watch.Sub, error) {
	return s.watches.SubscribeFiles(roots)
}

// WatchPaths subscribes roots on the server's watch hub and reports the
// changed paths (the live output rate's transcript tail, U162); the caller
// closes the Sub.
func (s *Server) WatchPaths(roots []string, fn func(root string, paths []string)) (*watch.Sub, error) {
	return s.watches.SubscribePaths(roots, fn)
}
