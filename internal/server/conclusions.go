package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/statefile"
)

// 「记为结论」 (FT93-01): answers the user marked as conclusions, kept in the
// run's own state directory (never in the CLI session or the repository), so
// they go with the run. A resumed session carries them into its new run.

const (
	conclusionsFile = "conclusions.json"
	maxConclusions  = 200
)

var (
	errConclusionMissing = errors.New("这条结论已经不在了")
	errConclusionExists  = errors.New("这条结论已经在列表里了")
)

// conclusion is one marked answer. Prompt is the user turn's native id, Turn
// its position when it was marked; Text is the answer's Markdown, or only the
// part the user selected (Part).
type conclusion struct {
	ID       string    `json:"id"`
	Turn     int       `json:"turn"`
	Prompt   string    `json:"prompt"`
	At       time.Time `json:"at,omitzero"`
	Question string    `json:"question"`
	Text     string    `json:"text"`
	Part     bool      `json:"part,omitempty"`
	Saved    time.Time `json:"saved"`
}

type conclusionList struct {
	Version int          `json:"version"`
	Next    int          `json:"next"`
	Items   []conclusion `json:"items"`
	// ReadOnly: a newer build wrote the file; it is shown, never replaced.
	ReadOnly bool `json:"-"`
}

// conclusionsKind is sessions/<run>/conclusions.json (D68). The first format
// had no version. A broken file is set aside with a restore hint and the run
// starts a new list, so marking conclusions never stops working.
var conclusionsKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText, // answers and selected parts of them
	Name: "run-conclusions", Class: "runs", Label: "Agent 结论",
	Root: statefile.StateRoot, Glob: "sessions/*/" + conclusionsFile, Current: 1, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}},
})

// The purge of internal data rewrites the file under the run's lock, like
// every change here (BG212-02); path is sessions/<run>/conclusions.json.
var _ = statefile.LockText(conclusionsKind.Name, func(path string, fn func() error) error {
	return store.WithRunLock(filepath.Base(filepath.Dir(path)), fn)
})

func conclusionsPath(run string) (string, error) {
	dir, err := store.Dir(run)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, conclusionsFile), nil
}

// loadConclusions reads a run's list; a run without one has none. notice
// tells the user about a file that was set aside or is read-only; err is an
// I/O failure that left nothing safe to do.
func loadConclusions(run string) (l conclusionList, notice string, err error) {
	l.Items = []conclusion{}
	path, err := conclusionsPath(run)
	if err != nil {
		return l, "", err
	}
	doc, err := conclusionsKind.Load(path)
	if err != nil {
		return l, "", err
	}
	if doc.Warning != nil {
		notice = doc.Warning.Message
	}
	switch {
	case doc.Data != nil:
		if err := json.Unmarshal(doc.Data, &l); err != nil {
			w, err := conclusionsKind.Reject(path, doc, err)
			if err != nil {
				return conclusionList{Items: []conclusion{}}, "", err
			}
			l = conclusionList{Items: []conclusion{}}
			notice = w.Message
		}
	case notice == "" && statefile.SetAside(path):
		// Set aside by an earlier read; nothing has replaced it yet.
		notice = "之前的 Agent 结论文件无法读取，已原样隔离在 " + filepath.Dir(path) + "；" + conclusionsKind.RestoreHint(path)
	}
	l.ReadOnly = doc.ReadOnly
	if l.Items == nil {
		l.Items = []conclusion{}
	}
	return l, notice, nil
}

type cachedConclusion struct {
	absent   bool
	dirStamp fileStamp
	stamp    fileStamp
	list     conclusionList
	notice   string
}

var conclusionsCache = struct {
	sync.Mutex
	byPath map[string]cachedConclusion
}{byPath: map[string]cachedConclusion{}}

func putCachedConclusion(path string, ent cachedConclusion) {
	conclusionsCache.Lock()
	if len(conclusionsCache.byPath) >= 512 {
		clear(conclusionsCache.byPath)
	}
	conclusionsCache.byPath[path] = ent
	conclusionsCache.Unlock()
}

func deleteCachedConclusion(path string) {
	conclusionsCache.Lock()
	delete(conclusionsCache.byPath, path)
	conclusionsCache.Unlock()
}

// conclusionDirSettled reports whether dir's mtime is old enough that a later
// create or quarantine rename in dir will advance it even on coarse-clock
// filesystems.
func conclusionDirSettled(st fileStamp, now time.Time) bool {
	return st.ok && now.Sub(time.Unix(0, st.mod)) >= 50*time.Millisecond
}

// viewConclusions is loadConclusions for a reader outside a change. Reading
// can upgrade or set the file aside, so it takes the run's lock like a
// change: otherwise it could write the old list back over a new one.
// When the file does not exist (and no quarantined copy sits beside it) or its
// full fileStamp matches our cached copy, skip acquiring the OS flock.
func viewConclusions(run string) (l conclusionList, notice string, err error) {
	path, pathErr := conclusionsPath(run)
	if pathErr == nil {
		info, statErr := os.Stat(path)
		if errors.Is(statErr, os.ErrNotExist) {
			dir := filepath.Dir(path)
			dirInfo, dirErr := os.Stat(dir)
			if errors.Is(dirErr, os.ErrNotExist) {
				deleteCachedConclusion(path)
				return conclusionList{Items: []conclusion{}}, "", nil
			}
			if dirErr == nil {
				preDir := stampAnyFromInfo(dirInfo)
				settled := conclusionDirSettled(preDir, time.Now())
				if settled {
					conclusionsCache.Lock()
					ent, ok := conclusionsCache.byPath[path]
					conclusionsCache.Unlock()
					if ok && ent.absent && ent.dirStamp == preDir {
						return conclusionList{Items: []conclusion{}}, "", nil
					}
				}
				if preDir.ok && !statefile.SetAside(path) && statAnyStamp(dir) == preDir {
					if settled {
						putCachedConclusion(path, cachedConclusion{absent: true, dirStamp: preDir})
					}
					return conclusionList{Items: []conclusion{}}, "", nil
				}
			}
		} else if statErr == nil {
			if st := stampFromInfo(info); st.ok {
				conclusionsCache.Lock()
				ent, ok := conclusionsCache.byPath[path]
				conclusionsCache.Unlock()
				if ok && !ent.absent && ent.stamp == st {
					out := ent.list
					out.Items = slices.Clone(out.Items)
					return out, ent.notice, nil
				}
			}
		}
	}
	lockErr := store.WithRunLock(run, func() error {
		l, notice, err = loadConclusions(run)
		if err != nil || pathErr != nil {
			return nil
		}
		info, statErr := os.Stat(path)
		if statErr == nil {
			if st := stampFromInfo(info); st.ok {
				stored := l
				stored.Items = slices.Clone(l.Items)
				putCachedConclusion(path, cachedConclusion{stamp: st, list: stored, notice: notice})
			} else {
				deleteCachedConclusion(path)
			}
			return nil
		}
		if errors.Is(statErr, os.ErrNotExist) {
			if notice == "" {
				if ds := statAnyStamp(filepath.Dir(path)); conclusionDirSettled(ds, time.Now()) {
					putCachedConclusion(path, cachedConclusion{absent: true, dirStamp: ds})
				} else {
					deleteCachedConclusion(path)
				}
			} else {
				// File was just quarantined or is still set aside; keep surfacing
				// loadConclusions's statefile.SetAside notice until replaced/restored.
				deleteCachedConclusion(path)
			}
			return nil
		}
		deleteCachedConclusion(path)
		return nil
	})
	if lockErr != nil {
		return conclusionList{Items: []conclusion{}}, "", lockErr
	}
	return l, notice, err
}

// changeConclusions applies change under the run's lock and saves the list.
func changeConclusions(run string, change func(*conclusionList) error) (conclusionList, error) {
	var out conclusionList
	path, err := conclusionsPath(run)
	if err != nil {
		return out, err
	}
	err = store.WithRunLock(run, func() error {
		defer deleteCachedConclusion(path)
		l, _, err := loadConclusions(run)
		if err != nil {
			return err
		}
		if err := change(&l); err != nil {
			return err
		}
		l.Version = conclusionsKind.Current
		out = l
		return conclusionsKind.Write(path, l) // refuses a newer build's file
	})
	return out, err
}

// carryConclusions starts run to's list as a copy of run from's when to has
// none yet (a session resumed in a new run keeps what was marked in it). A
// newer build's list stays where it is: copying it at this build's version
// would drop what this build does not know.
func carryConclusions(from, to string) error {
	prev, _, err := viewConclusions(from)
	if err != nil || len(prev.Items) == 0 || prev.ReadOnly || from == to {
		return err
	}
	_, err = changeConclusions(to, func(l *conclusionList) error {
		if len(l.Items) == 0 {
			*l = prev
		}
		return nil
	})
	return err
}

func (s *Server) addConclusion(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := store.Manifest(run); err != nil {
		writeError(w, http.StatusNotFound, errNoAgent)
		return
	}
	var body struct {
		// ID and Saved put a deleted conclusion back as it was (撤销).
		ID       string    `json:"id"`
		Saved    time.Time `json:"saved"`
		Turn     int       `json:"turn"`
		Prompt   string    `json:"prompt"`
		At       time.Time `json:"at"`
		Question string    `json:"question"`
		Text     string    `json:"text"`
		Part     bool      `json:"part"`
	}
	if err := decodeStrict(r, maxAnswerBytes+1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	text := strings.TrimSpace(body.Text)
	switch {
	case body.Turn < 1 || strings.TrimSpace(body.Prompt) == "" || len(body.Prompt) > 200:
		fail(w, invalid("结论需要回合序号和用户消息 id"))
		return
	case text == "":
		fail(w, invalid("结论内容为空"))
		return
	case len(text) > maxAnswerBytes:
		fail(w, invalid("结论超过 1 MiB"))
		return
	case body.ID != "" && body.Saved.IsZero():
		fail(w, invalid("放回结论需要它原来的记录时间"))
		return
	}
	l, err := changeConclusions(run, func(l *conclusionList) error {
		if len(l.Items) >= maxConclusions {
			return invalid("这个 Agent 已有 %d 条结论，先删掉一些", maxConclusions)
		}
		l.Next = max(l.Next, 1)
		c := conclusion{
			ID: strconv.Itoa(l.Next), Turn: body.Turn, Prompt: body.Prompt, At: body.At.UTC(),
			Question: model.Clip(model.OneLine(body.Question), 200), Text: text, Part: body.Part, Saved: time.Now().UTC(),
		}
		if body.ID != "" {
			// Only an id this list handed out and no longer holds.
			if n, err := strconv.Atoi(body.ID); err != nil || n < 1 || n >= l.Next || strconv.Itoa(n) != body.ID {
				return invalid("结论 %q 不是这个 Agent 删除过的", model.Clip(model.OneLine(body.ID), 20))
			}
			if slices.ContainsFunc(l.Items, func(x conclusion) bool { return x.ID == body.ID }) {
				return errConclusionExists
			}
			c.ID, c.Saved = body.ID, body.Saved.UTC()
		} else {
			l.Next++
		}
		// In conversation order: by the answer's time, then by when it was marked.
		i, _ := slices.BinarySearchFunc(l.Items, c, func(a, b conclusion) int {
			if n := a.At.Compare(b.At); n != 0 {
				return n
			}
			return a.Saved.Compare(b.Saved)
		})
		l.Items = slices.Insert(l.Items, i, c)
		return nil
	})
	switch {
	case errors.Is(err, errConclusionExists):
		writeError(w, http.StatusConflict, err)
	case err != nil:
		fail(w, err)
	default:
		writeJSON(w, http.StatusOK, l)
	}
}

func (s *Server) removeConclusion(w http.ResponseWriter, r *http.Request) {
	run, id := r.PathValue("run"), r.PathValue("id")
	if _, err := store.Manifest(run); err != nil {
		writeError(w, http.StatusNotFound, errNoAgent)
		return
	}
	l, err := changeConclusions(run, func(l *conclusionList) error {
		i := slices.IndexFunc(l.Items, func(c conclusion) bool { return c.ID == id })
		if i < 0 {
			return errConclusionMissing
		}
		l.Items = slices.Delete(l.Items, i, i+1)
		return nil
	})
	switch {
	case errors.Is(err, errConclusionMissing):
		writeError(w, http.StatusNotFound, err)
	case err != nil:
		fail(w, err)
	default:
		writeJSON(w, http.StatusOK, l)
	}
}
