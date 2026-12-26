package hostres

import (
	"net/http"
	"sort"
	"time"

	"loom/internal/binname"
)

// Resources tab (U166): CPU and RSS of this host's Loom processes, grouped by
// workspace. A process belongs to whoever started it, never to a guess from
// its name:
//
//   - a ptyd terminal owns its shell's process tree (Info.PID); an Agent
//     terminal is listed as an Agent;
//   - a background task owns its runner's tree (RunnerPID + RunnerStart), or
//     the CLI's (PID + ProcessStart) when the runner is gone; its workspace is
//     the leader run's, else the deepest workspace root holding its workdir;
//   - ptyd itself and loomd itself (with any child nothing else claimed) are
//     shared rows.
//
// Terminals and tasks whose workspace no longer exists are 「其他」. Each pid
// is counted once (the first owner in the order above).
//
// Cost: computed only on request (the tab polls while it is open). The CPU
// baseline of the previous request is kept for procBaselineTTL and dropped
// after, so a reopened tab never averages over the time it was closed.

// ProcOwners is what loomd knows about the processes it started.
type ProcOwners struct {
	Workspaces []OwnerWorkspace
	Terminals  []OwnerTerminal
	Tasks      []OwnerTask
}

type OwnerWorkspace struct {
	ID, Name, Project string
	Roots             []string
}

type OwnerTerminal struct {
	ID, WS, Title string
	PID           int
	Run           string // non-empty: an Agent terminal
	Orphan        bool   // no live workspace or attached window; plain terminals only
}

type OwnerTask struct {
	ID, Name, WS string // WS resolved by the caller; empty = unknown
	PID          int
	Start        string
	RunnerPID    int
	RunnerStart  string
}

// ProcItem is one owner's process tree. CPU is percent of one core (100 =
// one core busy, like top); nil without a baseline or where the platform does
// not report process CPU time.
type ProcItem struct {
	Kind      string   `json:"kind"` // terminal, agent, task, ptyd, loomd
	ID        string   `json:"id,omitempty"`
	Run       string   `json:"run,omitempty"`
	WS        string   `json:"ws,omitempty"`
	PID       int      `json:"pid,omitempty"`
	Start     string   `json:"start,omitempty"`
	Orphan    bool     `json:"orphan,omitempty"`
	Name      string   `json:"name"`
	CPU       *float64 `json:"cpu"`
	RSS       uint64   `json:"rss"`
	Processes int      `json:"processes"`
}

// ProcGroup is one workspace (or 「其他」) and its items, largest first.
type ProcGroup struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Project   string     `json:"project,omitempty"`
	CPU       *float64   `json:"cpu"`
	RSS       uint64     `json:"rss"`
	Processes int        `json:"processes"`
	Items     []ProcItem `json:"items"`
}

type Processes struct {
	Host        string      `json:"host,omitempty"`
	At          time.Time   `json:"at"`
	SpanSec     float64     `json:"spanSec"` // CPU window; 0 for the first read
	CPUs        int         `json:"cpus"`
	Total       ProcGroup   `json:"total"` // Name 「合计」, no items
	Workspaces  []ProcGroup `json:"workspaces"`
	Shared      ProcGroup   `json:"shared"`
	Other       ProcGroup   `json:"other"`
	Unsupported []string    `json:"unsupported,omitempty"`
}

// procSample is one process in a scan. ticks is utime+stime (USER_HZ);
// hasTicks is false where the platform does not report it.
type procSample struct {
	ppid     int
	start    string
	ticks    uint64
	hasTicks bool
	rss      uint64 // bytes
	comm     string // the process name (FT25-03)
}

const (
	userHZ          = 100 // Linux USER_HZ on every ABI
	procBaselineTTL = 30 * time.Second
)

// procKey identifies a process across scans (pids are reused).
type procKey struct {
	pid   int
	start string
}

// tree is the processes the attribution looks at. A complete scan (every
// process, children indexed by ppid) or, where the kernel lists each
// thread's children (/proc/<pid>/task/<tid>/children), a lazy one that reads
// only the owners' trees: on a 2000-process dev machine that is a few dozen
// stat reads instead of all of them.
type tree struct {
	procs    map[int]procSample
	children map[int][]int
	// load reads one process and its children; nil when procs is complete.
	load   func(pid int) (procSample, []int, bool)
	missed map[int]bool
}

func newTree(procs map[int]procSample) *tree {
	t := &tree{procs: procs, children: map[int][]int{}}
	for pid, p := range procs {
		t.children[p.ppid] = append(t.children[p.ppid], pid)
	}
	for _, c := range t.children {
		sort.Ints(c)
	}
	return t
}

func newLazyTree(load func(pid int) (procSample, []int, bool)) *tree {
	return &tree{procs: map[int]procSample{}, children: map[int][]int{}, load: load, missed: map[int]bool{}}
}

func (t *tree) get(pid int) (procSample, bool) {
	if p, ok := t.procs[pid]; ok || t.load == nil || t.missed[pid] {
		return p, ok
	}
	p, kids, ok := t.load(pid)
	if !ok {
		t.missed[pid] = true
		return p, false
	}
	t.procs[pid], t.children[pid] = p, kids
	return p, true
}

// claim takes root and every unclaimed descendant. A root that is not
// running (or whose start does not match) claims nothing.
func (t *tree) claim(root int, start string, claimed map[int]bool) []int {
	p, ok := t.get(root)
	if root <= 0 || !ok || claimed[root] || (start != "" && p.start != start) {
		return nil
	}
	var out []int
	queue := []int{root}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if claimed[pid] {
			continue
		}
		if _, ok := t.get(pid); !ok {
			continue // exited while we were walking
		}
		claimed[pid] = true
		out = append(out, pid)
		queue = append(queue, t.children[pid]...)
	}
	return out
}

// procTreeFn is procTree; tests replace it to control scan timing.
var procTreeFn = procTree

// attribute builds the tab from one scan. prev holds the previous scan's
// ticks by process identity, prevTimes when each baseline was sampled, and
// span is the seconds between the previous scan and now.
func attribute(t *tree, o ProcOwners, self, ptyd int, prev map[procKey]uint64, prevAt time.Time, prevTimes map[procKey]time.Time, now time.Time, span float64) Processes {
	claimed := map[int]bool{}
	item := func(kind, id, name string, pids []int) ProcItem {
		it := ProcItem{Kind: kind, ID: id, Name: name, Processes: len(pids)}
		var ticks float64
		cpuKnown := span > 0
		for _, pid := range pids {
			p := t.procs[pid]
			it.RSS += p.rss
			if !p.hasTicks {
				cpuKnown = false
				continue
			}
			key := procKey{pid, p.start}
			before, seen := prev[key]
			if !seen {
				// A process new since the last scan ran only inside the window.
				ticks += float64(p.ticks)
				continue
			}
			if p.ticks < before {
				continue
			}
			at := prevAt
			if pt, ok := prevTimes[key]; ok {
				at = pt
			}
			entrySpan := now.Sub(at).Seconds()
			if entrySpan <= 0 || entrySpan > procBaselineTTL.Seconds() {
				cpuKnown = false
				continue
			}
			ticks += float64(p.ticks-before) * (span / entrySpan)
		}
		if cpuKnown && len(pids) > 0 {
			it.CPU = ptr(round(ticks/userHZ/span*100, 1))
		}
		if len(pids) > 0 {
			// claim returns its verified root first. This is the identity the
			// resource action sends back; it is never inferred from a name.
			it.PID, it.Start = pids[0], t.procs[pids[0]].start
		}
		return it
	}
	groups := map[string]*ProcGroup{}
	var order []string
	for _, w := range o.Workspaces {
		groups[w.ID] = &ProcGroup{ID: w.ID, Name: w.Name, Project: w.Project, Items: []ProcItem{}}
		order = append(order, w.ID)
	}
	other := &ProcGroup{ID: "other", Name: "其他", Items: []ProcItem{}}
	place := func(ws string, it ProcItem) {
		if it.Processes == 0 {
			return
		}
		it.WS = ws
		if g := groups[ws]; g != nil {
			g.Items = append(g.Items, it)
		} else {
			other.Items = append(other.Items, it)
		}
	}
	for _, term := range o.Terminals {
		kind := "terminal"
		if term.Run != "" {
			kind = "agent"
		}
		it := item(kind, term.ID, term.Title, t.claim(term.PID, "", claimed))
		it.Run, it.Orphan = term.Run, term.Orphan
		place(term.WS, it)
	}
	for _, task := range o.Tasks {
		pids := t.claim(task.RunnerPID, task.RunnerStart, claimed)
		if len(pids) == 0 {
			pids = t.claim(task.PID, task.Start, claimed)
		}
		place(task.WS, item("task", task.ID, task.Name, pids))
	}
	shared := &ProcGroup{ID: "shared", Name: "共用", Items: []ProcItem{}}
	add := func(it ProcItem) {
		if it.Processes > 0 {
			shared.Items = append(shared.Items, it)
		}
	}
	// ptyd itself only: its children are the terminals above.
	if _, ok := t.get(ptyd); ok && !claimed[ptyd] {
		claimed[ptyd] = true
		add(item("ptyd", "", "ptyd", []int{ptyd}))
	}
	// The kind stays "loomd": it is the API's name for this process (Mac and page map it to a label).
	add(item("loomd", "", binname.Name, t.claim(self, "", claimed)))

	out := Processes{Workspaces: []ProcGroup{}}
	sum := func(g *ProcGroup) {
		var cpu float64
		known := len(g.Items) > 0
		for _, it := range g.Items {
			g.RSS += it.RSS
			g.Processes += it.Processes
			if it.CPU == nil {
				known = false
			} else {
				cpu += *it.CPU
			}
		}
		if known {
			g.CPU = ptr(round(cpu, 1))
		}
		sortItems(g.Items)
	}
	for _, id := range order {
		// A workspace with nothing running has no row.
		if g := groups[id]; len(g.Items) > 0 {
			sum(g)
			out.Workspaces = append(out.Workspaces, *g)
		}
	}
	sum(shared)
	sum(other)
	sort.SliceStable(out.Workspaces, func(i, j int) bool {
		return heavier(out.Workspaces[i].CPU, out.Workspaces[i].RSS, out.Workspaces[j].CPU, out.Workspaces[j].RSS)
	})
	out.Shared, out.Other = *shared, *other
	total := ProcGroup{ID: "total", Name: "合计"}
	all := append(append([]ProcGroup{}, out.Workspaces...), out.Shared, out.Other)
	var cpu float64
	known := true
	for _, g := range all {
		total.RSS += g.RSS
		total.Processes += g.Processes
		if len(g.Items) == 0 {
			continue
		}
		if g.CPU == nil {
			known = false
		} else {
			cpu += *g.CPU
		}
	}
	if known && span > 0 {
		total.CPU = ptr(round(cpu, 1))
	}
	out.Total = total
	return out
}

// heavier orders by CPU, then RSS; unknown CPU sorts by RSS alone.
func heavier(ac *float64, ar uint64, bc *float64, br uint64) bool {
	if ac != nil && bc != nil && *ac != *bc {
		return *ac > *bc
	}
	return ar > br
}

func sortItems(items []ProcItem) {
	sort.SliceStable(items, func(i, j int) bool { return heavier(items[i].CPU, items[i].RSS, items[j].CPU, items[j].RSS) })
}

// resetBaseline drops the previous process scan's CPU baseline.
func (m *Module) resetBaseline() {
	m.procPrev = nil
	m.procPrevAt = time.Time{}
	m.procPrevTimes = nil
}

// Processes scans this host's processes and attributes them to o. The first
// call (or the first after procBaselineTTL without one) has no CPU.
func (m *Module) Processes(o ProcOwners) (Processes, error) {
	// One request at a time owns the scan and its CPU baseline, so the
	// process ticks and the timestamp are strictly ordered together.
	m.procMu.Lock()
	defer m.procMu.Unlock()
	t, err := procTreeFn(m.o.Proc)
	if err != nil {
		return Processes{}, err
	}
	now := m.o.Now()
	prev, prevAt := m.procPrev, m.procPrevAt
	prevTimes := m.procPrevTimes
	span := now.Sub(prevAt).Seconds()
	if prev == nil || span <= 0 || span > procBaselineTTL.Seconds() {
		span = 0
		m.resetBaseline()
		prev, prevTimes, prevAt = nil, nil, time.Time{}
	}
	out := attribute(t, o, m.o.LoomdPID, pidOf(m.o.PTYD), prev, prevAt, prevTimes, now, span)
	next := make(map[procKey]uint64, len(t.procs))
	nextTimes := make(map[procKey]time.Time, len(t.procs))
	for pid, p := range t.procs {
		if p.hasTicks {
			k := procKey{pid, p.start}
			next[k], nextTimes[k] = p.ticks, now
		}
	}
	if span > 0 {
		// A lazy tree may skip an owner for one request; keep the recent
		// baselines of processes absent from this scan so their return does
		// not count all their lifetime ticks over the new window.
		for k, ticks := range prev {
			if _, ok := next[k]; ok {
				continue
			}
			at := prevAt
			if pt, ok := prevTimes[k]; ok {
				at = pt
			}
			if age := now.Sub(at); age >= 0 && age <= procBaselineTTL {
				next[k], nextTimes[k] = ticks, at
			}
		}
	}
	m.procPrev, m.procPrevAt, m.procPrevTimes = next, now, nextTimes
	out.SpanSec = round(span, 1)
	out.At = now.UTC()
	out.CPUs = m.o.CPUs()
	out.Host, _ = m.o.Hostname()
	out.Unsupported = procUnsupported
	return out, nil
}

func (m *Module) handleProcesses(w http.ResponseWriter, r *http.Request) {
	if m.o.Owners == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Argo 尚未就绪"})
		return
	}
	o, err := m.o.Owners()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out, err := m.Processes(o)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}
