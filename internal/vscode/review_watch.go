package vscode

import (
	"errors"
	"log"
	"path/filepath"
	"strings"
)

// Review refresh (WF-06): while its 分支对比 view is visible and shows the
// working tree, a window names the repositories it compares:
//
//	extension → loomd  {type:"reviewWatch", repos:[…]}   ([] stops)
//	loomd → extension  {type:"reviewChanged", repo}       per debounced batch
//
// The subscription uses the process's one watch hub (Options.Watch), so no
// new inotify instance is opened; it lives until the next reviewWatch or the
// window disconnects. The extension debounces and re-reads only what changed.

const maxReviewWatch = 16

// reviewWatch replaces the window's review subscription.
func (h *hub) reviewWatch(w *extWindow, repos []string) {
	h.mu.Lock()
	old := w.reviewSub
	w.reviewSub = nil
	h.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if h.m.opts.Watch == nil || len(repos) == 0 {
		return
	}
	roots, err := h.reviewRepos(w, repos)
	if err != nil || len(roots) == 0 {
		if err != nil {
			log.Printf("vscode bridge: reviewWatch: %v", err)
		}
		return
	}
	sub, err := h.m.opts.Watch(roots)
	if err != nil {
		log.Printf("vscode bridge: reviewWatch: %v", err)
		return
	}
	h.mu.Lock()
	_, live := h.windows[w]
	if live && !h.closed && w.reviewSub == nil {
		w.reviewSub = sub
	} else {
		live = false
	}
	h.mu.Unlock()
	if !live {
		sub.Close()
		return
	}
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		for ev := range sub.C {
			if ev.Type == "files" || ev.Type == "git" {
				w.send(map[string]any{"type": "reviewChanged", "repo": ev.Root})
			}
		}
	}()
}

// closeReviewWatch ends the window's review subscription (disconnect).
func (h *hub) closeReviewWatch(w *extWindow) {
	h.mu.Lock()
	sub := w.reviewSub
	w.reviewSub = nil
	h.mu.Unlock()
	if sub != nil {
		sub.Close()
	}
}

// reviewRepos keeps the repositories inside the window's workspace roots
// (a repository's top level as git reports it may be the resolved path of
// a root named through a symlink); others are left out and logged.
func (h *hub) reviewRepos(w *extWindow, repos []string) ([]string, error) {
	if len(repos) > maxReviewWatch {
		return nil, errors.New("too many repositories")
	}
	roots := h.allowedRoots(w)
	if len(roots) == 0 {
		return nil, errors.New("window has no workspace roots")
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range repos {
		if !filepath.IsAbs(p) {
			continue
		}
		p = filepath.Clean(p)
		if !underAny(p, roots) {
			log.Printf("vscode bridge: reviewWatch: %s is outside the window's roots", p)
			continue
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

func underAny(p string, roots []string) bool {
	real, _ := filepath.EvalSymlinks(p)
	for _, r := range roots {
		rr, _ := filepath.EvalSymlinks(r)
		for _, pair := range [][2]string{{p, r}, {real, rr}} {
			if pair[0] == "" || pair[1] == "" {
				continue
			}
			if pair[0] == pair[1] || strings.HasPrefix(pair[0], pair[1]+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

// Thread changes (RV-05): loomd pushes every change of a review thread to the
// windows whose workspace roots hold its repository,
//
//	loomd → extension  {type:"reviewNotes", repo, id, change}
//
// so an Agent's answer (`loomd review reply`) shows up without polling.

// NoteEvent is a change of a review thread (internal/review's "notes" event).
// Change "resync" has no Repo and tells every window to re-read all threads.
type NoteEvent struct {
	WS, Repo, ID, Change string
}

// pushNotes forwards thread changes until the hub closes.
func (h *hub) pushNotes(events <-chan NoteEvent, stop func()) {
	defer h.wg.Done()
	defer stop()
	for {
		select {
		case <-h.done:
			return
		case ev := <-events:
			if ev.Change == "resync" {
				msg := map[string]any{"type": "reviewNotes", "change": "resync"}
				for _, w := range h.liveWindows() {
					w.send(msg)
				}
				continue
			}
			if !filepath.IsAbs(ev.Repo) {
				continue
			}
			msg := map[string]any{"type": "reviewNotes", "repo": ev.Repo, "id": ev.ID, "change": ev.Change}
			for _, w := range h.liveWindows() {
				if underAny(ev.Repo, h.allowedRoots(w)) {
					w.send(msg)
				}
			}
		}
	}
}

func (h *hub) liveWindows() []*extWindow {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*extWindow, 0, len(h.windows))
	for w := range h.windows {
		if w.hello {
			out = append(out, w)
		}
	}
	return out
}
