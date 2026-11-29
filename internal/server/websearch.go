package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/paths"
	"loom/internal/statefile"
)

// WebSearch outcomes per profile (FT101-01). Routed models
// answer some WebSearch calls with searchCount 0 and text the model wrote
// itself. The ledger keeps the latest outcomes Argo saw for each profile, so
// the ＋ menu can say a profile's web search is not working before the user
// picks it again. It only reads what the CLI recorded; the CLI is unchanged.

const (
	searchLedgerKeep   = 20                  // outcomes kept per profile
	searchLedgerWindow = 14 * 24 * time.Hour // older outcomes no longer count
	searchHintStreak   = 3                   // trailing empty searches that mark a profile
)

// webSearchView is a profile's recent WebSearch record in GET
// /api/agents/profiles: Recent outcomes seen in the window, the latest
// Empty of them all ran no search. Unavailable is Empty ≥ searchHintStreak.
type webSearchView struct {
	Recent      int       `json:"recent"`
	Empty       int       `json:"empty"`
	Unavailable bool      `json:"unavailable"`
	At          time.Time `json:"at"`
}

// searchView is a run's WebSearch count in the team view: Known calls whose
// result said how many searches ran, Empty of them none.
type searchView struct {
	Known int `json:"known"`
	Empty int `json:"empty"`
}

func runSearches(snap model.Snapshot) *searchView {
	var v searchView
	for _, a := range snap.Agents {
		v.Known += a.WebSearch.Known
		v.Empty += a.WebSearch.Empty
	}
	if v.Known == 0 {
		return nil
	}
	return &v
}

type searchLedger struct {
	mu       sync.Mutex
	loaded   bool
	dirty    bool
	profiles map[string][]model.Search // profile name → outcomes, oldest first
	// write saves the file; tests replace it to fail a save.
	write func(path string, b []byte) error
}

// searchKind is web-search.json in the D68 inventory (BG185-01): a cache
// rebuilt from the runs Argo watches. A file at another version, the
// unversioned round-1 shape or unreadable bytes are not used, not set
// aside, and replaced by the next save.
var searchKind = statefile.Register(statefile.Kind{
	Name: "web-search", Class: "web-search", Label: "联网搜索记录缓存",
	Root: statefile.StateRoot, Glob: "web-search.json", Current: 1, Cache: true, Text: statefile.NoText,
})

// searchFile is web-search.json; it holds tool call ids and times, no text.
type searchFile struct {
	Version  int                       `json:"version"`
	Profiles map[string][]model.Search `json:"profiles"`
}

func newSearchLedger() *searchLedger {
	return &searchLedger{profiles: map[string][]model.Search{}, write: statefile.WriteAtomic}
}

func searchLedgerPath() (string, error) { return paths.State(searchKind.Glob) }

// observe merges a run's outcomes: the lead and Claude subagents count for
// the run's profile, a task member for the profile it was started with
// (BG185-02: a profile is its command plus arguments, so two profiles on one
// command are kept apart). Memory only; the caller may hold the run's lock.
func (l *searchLedger) observe(profile string, snap model.Snapshot) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	for _, a := range snap.Agents {
		key := profile
		if strings.HasPrefix(a.Kind, "task:") {
			key = a.Profile // empty for a task record without one: not counted
		}
		if key == "" {
			continue
		}
		for _, s := range a.WebSearch.Recent {
			l.addLocked(key, s)
		}
	}
}

func (l *searchLedger) addLocked(key string, s model.Search) {
	list := l.profiles[key]
	if slices.ContainsFunc(list, func(x model.Search) bool { return x.ID == s.ID }) {
		return
	}
	list = append(list, s)
	slices.SortStableFunc(list, func(a, b model.Search) int { return a.At.Compare(b.At) })
	if len(list) > searchLedgerKeep {
		list = list[len(list)-searchLedgerKeep:]
	}
	l.profiles[key] = list
	l.dirty = true
}

// view is a profile's record; it saves what changed since the last save. A
// failed save is logged and retried on the next read: the record is
// advisory and never blocks the profile list.
func (l *searchLedger) view(profile string, now time.Time) *webSearchView {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	l.saveLocked()
	var list []model.Search
	for _, s := range l.profiles[profile] {
		if now.Sub(s.At) <= searchLedgerWindow {
			list = append(list, s)
		}
	}
	if len(list) == 0 {
		return nil
	}
	v := &webSearchView{Recent: len(list), At: list[len(list)-1].At}
	for i := len(list) - 1; i >= 0 && !list[i].Ran; i-- {
		v.Empty++
	}
	v.Unavailable = v.Empty >= searchHintStreak
	return v
}

func (l *searchLedger) loadLocked() {
	if l.loaded {
		return
	}
	l.loaded = true
	path, err := searchLedgerPath()
	if err != nil {
		log.Printf("web search record: %v", err)
		return
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var stored searchFile
	if err == nil {
		err = json.Unmarshal(b, &stored)
	}
	if err == nil && stored.Version != searchKind.Current {
		err = fmt.Errorf("version %d, this build uses %d", stored.Version, searchKind.Current)
	}
	if err != nil {
		log.Printf("web search record %s not used, rebuilding it: %v", path, err)
		return
	}
	for key, list := range stored.Profiles {
		for _, s := range list {
			l.addLocked(key, s)
		}
	}
	l.dirty = false
}

func (l *searchLedger) saveLocked() {
	if !l.dirty {
		return
	}
	path, err := searchLedgerPath()
	if err == nil {
		var b []byte
		if b, err = json.Marshal(searchFile{Version: searchKind.Current, Profiles: l.profiles}); err == nil {
			err = l.write(path, b)
		}
	}
	if err != nil {
		log.Printf("web search record: save: %v", err)
		return
	}
	l.dirty = false
}
