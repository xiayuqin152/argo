package server

import (
	"errors"
	"os"
	"sync"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

// FT56-03: the Mac shell posts one 「都做完了，可以对比了」 per race. loomd
// decides (providers.TallyRaces, the same rule as the off-machine summary);
// /api/attention lists the races and the unscoped Agent event socket wakes
// the shell ({"race":true}) when one changes, so the shell's own diff (first sight never
// notifies) turns the change into one notification.

// raceNoticeWindow bounds how long a settled race stays in the snapshot; an
// unsettled race is always listed.
const raceNoticeWindow = 24 * time.Hour

// raceWatchEvery is the record scan interval of the race watch (tests shorten it).
var raceWatchEvery = 2 * time.Second

// attentionRace is one race in /api/attention.
type attentionRace struct {
	ID        string `json:"id"`
	WS        string `json:"ws"`
	Workspace string `json:"workspace"`
	Settled   bool   `json:"settled"`
	// Failed is a settled race where no member reported done.
	Failed bool   `json:"failed,omitempty"`
	Title  string `json:"title,omitempty"`
	Body   string `json:"body,omitempty"`
}

type raceWatch struct {
	scanMu   sync.Mutex
	mu       sync.Mutex
	scanned  bool
	enabled  bool
	watching bool
	warming  bool
	stopCh   chan struct{}
	startFn  func(stop chan struct{})
	tallies  []providers.RaceTally
	members  map[string]providers.TaskMeta // the last scan's race members by task id
	subs     map[chan struct{}]struct{}
}

// subscribe returns a channel that receives (coalesced) when a race changes.
// Once StartRaceWatch enabled watching, the background ticker runs only while
// at least one subscriber is connected.
func (w *raceWatch) subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	var startCh chan struct{}
	var startFn func(chan struct{})
	w.mu.Lock()
	if w.subs == nil {
		w.subs = map[chan struct{}]struct{}{}
	}
	w.subs[ch] = struct{}{}
	if w.enabled && !w.watching && w.startFn != nil {
		w.watching = true
		w.warming = true
		startCh = make(chan struct{})
		w.stopCh = startCh
		startFn = w.startFn
	}
	w.mu.Unlock()
	if startCh != nil && startFn != nil {
		startFn(startCh)
	}
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			w.mu.Lock()
			delete(w.subs, ch)
			if len(w.subs) == 0 && w.watching {
				close(w.stopCh)
				w.stopCh = nil
				w.watching = false
				w.warming = false
			}
			w.mu.Unlock()
		})
	}
}

func (w *raceWatch) wake() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for ch := range w.subs {
		select {
		case ch <- struct{}{}:
		default: // one pending wake is enough: the reader refetches everything
		}
	}
}

// raceTasks is the race members among the task records. A member that has
// not ended is refreshed, so a runner that vanished still lets its race
// settle (the cached index alone never converges it). A member of the last
// scan whose record cannot be read now but whose task directory is still
// there (or cannot be checked) keeps its last state: only a removed
// directory takes it away.
func (s *Server) raceTasks() ([]providers.TaskMeta, error) {
	tasks, _, err := s.tasks.list()
	if err != nil {
		return nil, err
	}
	return s.raceMembersFrom(tasks), nil
}

// raceMembersFrom is raceTasks after the listing: tasks is what was read.
func (s *Server) raceMembersFrom(tasks []providers.TaskMeta) []providers.TaskMeta {
	out := make([]providers.TaskMeta, 0, 8)
	seen := map[string]bool{}
	for _, t := range tasks {
		seen[t.ID] = true
		if t.Race == nil {
			continue
		}
		if !t.Ended() {
			if fresh, err := providers.RefreshTask(t.ID); err == nil {
				t = fresh
			}
		}
		out = append(out, t)
	}
	s.races.mu.Lock()
	prev := s.races.members
	s.races.mu.Unlock()
	for id, t := range prev {
		if seen[id] {
			continue
		}
		dir, err := providers.TaskFile(id, "")
		if err != nil {
			continue
		}
		// Only a directory known to be gone drops the member: an unreadable
		// tasks directory (EACCES) says nothing about it.
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			out = append(out, t)
		}
	}
	return out
}

// scanRaces stores the current tallies and reports whether any race appeared,
// disappeared or changed its settled state since the last scan. A scan that
// cannot read the task records keeps the last tallies: an empty list would
// make the shell forget every race and miss the end of one (the next good
// scan retries).
func (s *Server) scanRaces() bool {
	changed, _ := s.scanRacesState()
	return changed
}

func (s *Server) scanRacesState() (changed, hadPrev bool) {
	s.races.scanMu.Lock()
	defer s.races.scanMu.Unlock()
	tasks, err := s.raceTasks()
	if err != nil {
		return false, false
	}
	next := providers.TallyRaces(tasks)
	members := make(map[string]providers.TaskMeta, len(tasks))
	for _, t := range tasks {
		members[t.ID] = t
	}
	s.races.mu.Lock()
	defer s.races.mu.Unlock()
	hadPrev = s.races.scanned
	s.races.members = members
	prev := map[string]bool{}
	for _, r := range s.races.tallies {
		prev[r.ID] = r.Settled
	}
	changed = len(prev) != len(next)
	for _, r := range next {
		if settled, ok := prev[r.ID]; !ok || settled != r.Settled {
			changed = true
		}
	}
	s.races.tallies, s.races.scanned = next, true
	return changed, hadPrev
}

// StartRaceWatch enables subscriber-driven race polling: the scan ticker runs
// every raceWatchEvery only while unscoped Agent event sockets are subscribed
// and wakes them when a race changes; when zero subscribers are connected, no
// background ticker runs and attentionRaces scans on demand.
func (s *Server) StartRaceWatch() {
	var startCh chan struct{}
	var startFn func(chan struct{})
	s.races.mu.Lock()
	s.races.enabled = true
	s.races.startFn = func(stop chan struct{}) {
		if !s.goBG(func() {
			if changed, hadPrev := s.scanRacesState(); changed && hadPrev {
				s.races.wake()
			}
			s.races.mu.Lock()
			if s.races.stopCh == stop {
				s.races.warming = false
			}
			s.races.mu.Unlock()
			select {
			case <-s.ctx.Done():
				return
			case <-stop:
				return
			default:
			}
			t := time.NewTicker(raceWatchEvery)
			defer t.Stop()
			for {
				select {
				case <-s.ctx.Done():
					return
				case <-stop:
					return
				case <-t.C:
					if s.scanRaces() {
						s.races.wake()
					}
				}
			}
		}) {
			s.races.mu.Lock()
			if s.races.stopCh == stop {
				s.races.stopCh = nil
				s.races.watching = false
				s.races.warming = false
			}
			s.races.mu.Unlock()
		}
	}
	if len(s.races.subs) > 0 && !s.races.watching {
		s.races.watching = true
		s.races.warming = true
		startCh = make(chan struct{})
		s.races.stopCh = startCh
		startFn = s.races.startFn
	}
	s.races.mu.Unlock()
	if startCh != nil && startFn != nil {
		startFn(startCh)
	}
}

// attentionRaces is the snapshot's race list: unsettled races, and settled
// ones that ended within raceNoticeWindow and have no winner yet. It is nil
// (the field is omitted) until one scan of the task records has succeeded:
// an empty list would tell the shell every race is gone (BG137-01), while a
// missing one leaves its race state alone.
func (s *Server) attentionRaces(now time.Time) *[]attentionRace {
	return s.attentionRacesWith(now, nil, nil, nil)
}

func (s *Server) attentionRacesWith(now time.Time, terms map[string]ptyd.Info, wsList []workspace.Workspace, wsMap map[string]workspace.Workspace) *[]attentionRace {
	s.races.mu.Lock()
	scanned := s.races.scanned
	watching := s.races.watching && !s.races.warming
	s.races.mu.Unlock()
	if !scanned || !watching {
		if changed, hadPrev := s.scanRacesState(); changed && hadPrev {
			s.races.wake()
		}
	}
	s.races.mu.Lock()
	scanned = s.races.scanned
	tallies := append([]providers.RaceTally(nil), s.races.tallies...)
	s.races.mu.Unlock()
	if !scanned {
		return nil
	}
	termsFetched := terms != nil
	out := []attentionRace{}
	for _, r := range tallies {
		if r.Settled {
			if r.Finished == nil || now.Sub(*r.Finished) > raceNoticeWindow {
				continue
			}
			if rec, err := providers.LoadRace(r.ID); err == nil && rec.Winner != "" {
				continue
			}
		}
		v := attentionRace{ID: r.ID, WS: r.WorkspaceID, Settled: r.Settled}
		if r.Settled { // the texts of the one notice; a running race has none
			v.Failed = r.Success == 0
			v.Title, v.Body = "同题对比 "+r.ID+"："+r.Headline(), "可以对比了"
			if c := r.CheckText(); c != "" {
				v.Body += "；检查：" + c
			}
		}
		if v.WS == "" && r.Run != "" {
			if !termsFetched {
				termsFetched = true
				if s.PTY != nil {
					if list, err := s.PTY.List(); err == nil {
						terms = latestAgentTerminals(list)
					}
				}
			}
			v.WS = s.raceRunWorkspace(r.Run, terms)
		}
		if v.WS != "" {
			if wsMap != nil {
				v.Workspace = wsMap[v.WS].Name
			} else {
				v.Workspace = s.workspaceName(v.WS)
			}
		} else if r.Repo != "" {
			if wsList != nil {
				for _, ws := range wsList {
					if p, _, _ := backgroundLocation(ws, r.Repo); p != "" {
						v.WS, v.Workspace = ws.ID, ws.Name
						break
					}
				}
			} else {
				v.WS, v.Workspace = s.WorkspaceOf(r.Repo)
			}
		}
		out = append(out, v)
	}
	return &out
}

func (s *Server) raceRunWorkspace(run string, terms map[string]ptyd.Info) string {
	if info, has := terms[run]; has && info.WS != "" {
		return info.WS
	}
	if s.agents != nil {
		if id, found := s.agents.residentWorkspace(run); found {
			return id
		}
	}
	if m, err := store.ManifestReadOnly(run); err == nil {
		return m.WorkspaceID
	}
	return ""
}

// WorkspaceOf names the first workspace with a root holding path; "" when none.
func (s *Server) WorkspaceOf(path string) (id, name string) {
	if s.WS == nil {
		return "", ""
	}
	list, err := s.WS.List()
	if err != nil {
		return "", ""
	}
	for _, ws := range list {
		if p, _, _ := backgroundLocation(ws, path); p != "" {
			return ws.ID, ws.Name
		}
	}
	return "", ""
}
