package server

import (
	"context"
	"encoding/json"
	"log"
	"path/filepath"

	"loom/internal/events"
	"loom/internal/watch"
)

// watchQueue bounds the events waiting for one page, independently of the
// number of roots in the initial snapshot.
const watchQueue = 256

func (s *Server) initWatches() {
	s.gitCache = newGitStatusCache()
	s.headCache = newGitHeadCache()
	s.watches = watch.NewHub()
	s.watches.OnGit = s.gitChanged
	s.watches.OnFiles = s.filesChanged
	s.watches.IncludeIgnored = s.index.IncludesGeneratedDir
	s.linked = newLinkedWorktrees(s.WS, s.watches)
	s.linked.onRefresh = s.headCache.invalidateAll
	s.watches.OnWorktrees = s.linked.refresh
}

// watchFeed is the "watch" feed of the window socket: git changes and
// watch-coverage notifications for the roots of the context the page shows,
// and {type:"worktrees", root:<common dir>} when what the workspace's Project
// shows of a repository's linked worktrees changed (D65): the page re-reads
// its workspaces.
//
// Subscribing catches up the index after gaps in recursive coverage and
// tells the page to read git status for each root. Subscribing again for another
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
	// A full refresh queued during subscription or the initial git frames
	// must advance the sequence seen by this feed.
	seen := s.linked.projectSignals(ws.ProjectID)
	sub, err := s.watches.SubscribeContext(roots)
	if err != nil {
		log.Printf("watch: %v", err)
		return nil, events.Errorf(events.CodeUnavailable, "文件监听不可用")
	}
	// A slow checkout must not delay the catch-up of an unrelated root.
	// Retained contexts still need this work after the window closes.
	var cold []string
	for _, root := range roots {
		if !sub.ContinuouslyCovered(root) {
			cold = append(cold, root)
		}
		s.goBG(func() {
			if sub.CatchUp(s.ctx, root, func() { s.index.Refresh(root) }) {
				s.index.Ensure(root)
			}
		})
	}
	s.gitCache.invalidateRoots(cold)

	// One sender keeps the initial git frames ahead of live events. Activation
	// can also produce one watch frame per root, exceeding the live queue.
	ctx, cancel := context.WithCancel(s.ctx)
	snapshot := events.SnapshotSender(ctx, sink)
	if !s.goBG(func() {
		defer cancel()
		defer sink.End(events.CodeEnded, "文件监听已停止")
		for _, root := range roots {
			b, _ := json.Marshal(watch.Event{Type: "git", Root: root})
			if !snapshot(b) {
				return
			}
		}
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-sub.C:
				if !ok {
					return
				}
				send := sink.Send
				scope := ""
				switch ev.Type {
				case "watch":
					send = snapshot
				case "worktrees":
					current, ok := s.linked.projectSignal(ws.ProjectID, ev.Root)
					if !ok {
						continue
					}
					if ev.Root != "" && current == seen[ev.Root] {
						scope = "files"
					}
					seen[ev.Root] = current
				}
				b, _ := json.Marshal(struct {
					watch.Event
					Scope string `json:"scope,omitempty"`
				}{ev, scope})
				if !send(b) {
					return
				}
			}
		}
	}) {
		cancel()
		sub.Close()
		return nil, events.Errorf(events.CodeUnavailable, "Argo 正在停止")
	}
	return watchSub{sub, cancel}, nil
}

type watchSub struct {
	sub    *watch.Sub
	cancel context.CancelFunc
}

func (w watchSub) Close() {
	w.cancel()
	w.sub.Close()
}

// Inbound: the page sends nothing on this feed.
func (watchSub) Inbound(json.RawMessage) {}

func (s *Server) gitChanged(root string) {
	s.gitCache.invalidate(root)
	s.headCache.invalidate(root)
	s.index.Invalidate(root)
	s.linked.touch(root)
}

// One debounced batch per root, shared by active and retained contexts.
// File-only subscriptions (e.g. transcript tails) must not start an index.
func (s *Server) filesChanged(root string, paths []string) {
	s.gitCache.invalidate(root)
	s.linked.filesChanged(root)
	s.index.Invalidate(root, paths...)
}

// WatchFiles subscribes roots to file and git changes on the server's watch
// hub (the review view's refresh, WF-06); the caller closes the Sub.
func (s *Server) WatchFiles(roots []string) (*watch.Sub, error) {
	return s.WatchPaths(roots, nil)
}

// WatchPaths subscribes roots on the server's watch hub and reports the
// changed paths (the live output rate's transcript tail, U162); the caller
// closes the Sub.
func (s *Server) WatchPaths(roots []string, fn func(root string, paths []string)) (*watch.Sub, error) {
	// An unstaged edit across a gap can leave all Git stamps unchanged.
	var cold []string
	for _, root := range roots {
		if !s.watches.CoversGitStatus(root) {
			cold = append(cold, filepath.Clean(root))
		}
	}
	s.gitCache.invalidateRoots(cold)
	return s.watches.SubscribePaths(roots, fn)
}
