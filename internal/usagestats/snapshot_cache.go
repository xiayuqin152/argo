package usagestats

import (
	"math"
	"slices"
	"sort"
	"strconv"
)

// fingerprint is a small deterministic FNV-1a accumulator used to build
// in-memory cache keys from published snapshot metadata.
type fingerprint struct{ h uint64 }

func newFingerprint() *fingerprint {
	return &fingerprint{h: 14695981039346656037}
}

func (f *fingerprint) byte(b byte) {
	f.h ^= uint64(b)
	f.h *= 1099511628211
}

func (f *fingerprint) u64(v uint64) {
	for range 8 {
		f.byte(byte(v))
		v >>= 8
	}
}

func (f *fingerprint) i64(v int64) { f.u64(uint64(v)) }

func (f *fingerprint) str(s string) {
	f.u64(uint64(len(s)))
	for i := 0; i < len(s); i++ {
		f.byte(s[i])
	}
}

func (f *fingerprint) finish() string {
	return strconv.FormatUint(f.h, 16)
}

func hashStrings(f *fingerprint, list []string) {
	f.u64(uint64(len(list)))
	for _, s := range list {
		f.str(s)
	}
}

func hashHomeSet(f *fingerprint, set map[homeKey]Home) {
	keys := make([]homeKey, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].engine != keys[j].engine {
			return keys[i].engine < keys[j].engine
		}
		return keys[i].path < keys[j].path
	})
	f.u64(uint64(len(keys)))
	for _, k := range keys {
		h := set[k]
		f.str(k.engine)
		f.str(k.path)
		f.str(h.Path)
		f.str(h.Engine)
		f.str(h.Label)
		f.u64(uint64(len(h.Wrappers)))
		for _, w := range h.Wrappers {
			f.str(w.Name)
			f.str(w.Command)
			f.u64(uint64(len(w.Models)))
			for _, m := range w.Models {
				f.str(m)
			}
		}
	}
}

func hashCoverage(f *fingerprint, c Coverage) {
	f.u64(uint64(len(c.Sources)))
	for _, s := range c.Sources {
		f.str(s.Home)
		f.str(s.Engine)
		f.str(s.Label)
		f.i64(int64(s.Files))
	}
	f.u64(uint64(len(c.Uncovered)))
	for _, u := range c.Uncovered {
		f.str(u.Name)
		f.str(u.Engine)
		f.str(u.Command)
		f.str(u.Reason)
	}
	f.str(c.Note)
}

func hashPriceTable(f *fingerprint, t priceTable) {
	f.str(t.currency)
	keys := make([]string, 0, len(t.exact))
	for name := range t.exact {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	f.u64(uint64(len(keys)))
	for _, name := range keys {
		f.str(name)
		p := t.exact[name]
		f.u64(math.Float64bits(p.Input))
		f.u64(math.Float64bits(p.Output))
		f.u64(math.Float64bits(p.CacheRead))
		f.u64(math.Float64bits(p.CacheWrite))
	}
}

func hashProjects(f *fingerprint, projects []Project) {
	f.u64(uint64(len(projects)))
	for _, p := range projects {
		f.str(p.Name)
		f.u64(uint64(len(p.Roots)))
		for _, root := range p.Roots {
			f.str(root)
		}
	}
}

func hashRuns(f *fingerprint, runs map[runSource]Run) {
	keys := make([]runSource, 0, len(runs))
	for k := range runs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].engine != keys[j].engine {
			return keys[i].engine < keys[j].engine
		}
		if keys[i].session != keys[j].session {
			return keys[i].session < keys[j].session
		}
		return keys[i].home < keys[j].home
	})
	f.u64(uint64(len(keys)))
	for _, k := range keys {
		f.str(k.engine)
		f.str(k.session)
		f.str(k.home)
		r := runs[k]
		f.str(r.ID)
		f.str(r.Workspace)
		f.str(r.CLI)
		f.str(r.Engine)
		f.u64(uint64(len(r.Sessions)))
		for _, sid := range r.Sessions {
			f.str(sid)
		}
		f.str(r.Title)
		f.str(r.Transcript)
		f.str(r.NativeHome)
		f.str(r.RootTranscript)
		f.str(r.Place)
		f.i64(r.Started.UnixNano())
		key := transcriptKey(r.Transcript)
		f.str(key.Path)
		f.i64(key.Size)
		f.i64(key.MTimeNS)
	}
}

// summaryProbe records the deduplicated filesystem facts observed while
// aggregating one Summary: git repository resolution per unique cwd, project
// label resolution (including symlinked root spellings), home spelling
// resolution, and directory existence for Addable rows. Cache hits re-check
// these few facts so filesystem changes invalidate the snapshot even when the
// transcript generation and clock are unchanged.
type summaryProbe struct {
	projects []Project
	labels   map[string]string
	repos    map[string]repoInfo
	exists   map[string]bool
	topHome  string
	topHomes []string
}

func newSummaryProbe(projects []Project, top topLevel) *summaryProbe {
	cloned := make([]Project, len(projects))
	for i, p := range projects {
		cloned[i] = Project{Name: p.Name, Roots: slices.Clone(p.Roots)}
	}
	return &summaryProbe{
		projects: cloned,
		labels:   make(map[string]string),
		repos:    make(map[string]repoInfo),
		exists:   make(map[string]bool),
		topHome:  top.home,
		topHomes: slices.Clone(top.homes),
	}
}

func (s *Service) summaryProbeValid(probe *summaryProbe) bool {
	if probe == nil {
		return false
	}
	top := newTopLevel(s.opts.UserHome)
	if top.home != probe.topHome || !slices.Equal(top.homes, probe.topHomes) {
		return false
	}
	for cwd, want := range probe.repos {
		if s.repos.repoOf(cwd) != want {
			return false
		}
	}
	if len(probe.labels) > 0 {
		resolve := newResolver(probe.projects)
		for cwd, want := range probe.labels {
			if resolve.label(cwd) != want {
				return false
			}
		}
	}
	for path, want := range probe.exists {
		if top.exists(path) != want {
			return false
		}
	}
	return true
}

type cachedSummary struct {
	value Summary
	probe *summaryProbe
}

type cachedUpstreamAggregate struct {
	requests int64
	errors   int
	byCLI    []UpstreamRank
	byModel  []UpstreamRank
	byKind   []UpstreamRank
	warnings []string
}

func (s *Service) summaryCacheGet(key string) (Summary, *summaryProbe, bool) {
	s.aggMu.Lock()
	defer s.aggMu.Unlock()
	entry, ok := s.summaryCache[key]
	if !ok {
		return Summary{}, nil, false
	}
	return entry.value, entry.probe, true
}

func (s *Service) summaryCachePut(key string, value Summary, probe *summaryProbe) {
	s.aggMu.Lock()
	defer s.aggMu.Unlock()
	if s.summaryCache == nil {
		s.summaryCache = make(map[string]cachedSummary)
	}
	if len(s.summaryCache) >= 32 {
		clear(s.summaryCache)
	}
	s.summaryCache[key] = cachedSummary{value: value, probe: probe}
}

func (s *Service) upstreamCacheGet(key string) (cachedUpstreamAggregate, bool) {
	s.aggMu.Lock()
	defer s.aggMu.Unlock()
	entry, ok := s.upstreamCache[key]
	if !ok {
		return cachedUpstreamAggregate{}, false
	}
	return entry, true
}

func (s *Service) upstreamCachePut(key string, value cachedUpstreamAggregate) {
	s.aggMu.Lock()
	defer s.aggMu.Unlock()
	if s.upstreamCache == nil {
		s.upstreamCache = make(map[string]cachedUpstreamAggregate)
	}
	if len(s.upstreamCache) >= 32 {
		clear(s.upstreamCache)
	}
	s.upstreamCache[key] = value
}
