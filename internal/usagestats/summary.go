package usagestats

import (
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/nametags"
	"loom/internal/paths"
)

// Coverage says which native directories were read and which wrapper CLIs
// could not be located.
type Coverage struct {
	Sources   []Source           `json:"sources"`
	Uncovered []UncoveredProfile `json:"uncovered,omitempty"`
	Note      string             `json:"note,omitempty"`
}

// Bucket is one aggregation row. Cost is present only when at least one
// matching model was priced; CostPartial marks a row that also contains
// unpriced usage, so the amount is a lower bound, never a silent total.
type Bucket struct {
	Input       int64    `json:"input"`
	Output      int64    `json:"output"`
	CacheRead   int64    `json:"cacheRead"`
	CacheWrite  int64    `json:"cacheWrite"`
	Requests    int64    `json:"requests"`
	Total       int64    `json:"total"`
	Cost        *float64 `json:"cost,omitempty"`
	CostPartial bool     `json:"costPartial,omitempty"`
}

// Day is one local calendar day.
type Day struct {
	Date string `json:"date"`
	Bucket
}

// Rank is one CLI, model or workspace row. Declared marks a CLI row that
// holds usage attributed only by the model patterns its profile declares.
// Claim is present on an unclassified CLI row and breaks that bucket down by
// model so the page can offer one exact-name attribution.
type Rank struct {
	Name     string      `json:"name"`
	Declared bool        `json:"declared,omitempty"`
	Claim    *ModelClaim `json:"claim,omitempty"`
	// Owner identifies the shared-home profile whose declarations matched this
	// row, so the page can remove them without reconstructing profile data.
	Owner *ClaimProfile `json:"owner,omitempty"`
	Bucket
}

// ClaimProfile is a wrapper that can receive model attribution in this bucket.
type ClaimProfile struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Models  []string `json:"models,omitempty"`
}

// ModelClaim is the model composition of one unclassified CLI bucket and the
// wrappers that actually share its home.
type ModelClaim struct {
	Engine     string         `json:"engine"`
	Models     []Rank         `json:"models"`
	Candidates []ClaimProfile `json:"candidates"`
}

// OtherChild is one worktree of a repository row in 其他 (feat/usage-by-repo).
// LastDay is the newest local day with usage for that worktree, since the
// index stores aggregates per day rather than events.
type OtherChild struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	LastDay string `json:"lastDay,omitempty"`
	Bucket
}

// OtherRank is one row of the usage outside every Project. A git checkout is
// merged into its main repository (Repo, with Children per worktree); a cwd
// that cannot be resolved stays a top-level directory (UD-10). Addable says
// Path is an existing directory the page can offer to add as a Project.
type OtherRank struct {
	Name     string       `json:"name"`
	Path     string       `json:"path"`
	Addable  bool         `json:"addable,omitempty"`
	Repo     bool         `json:"repo,omitempty"`
	Children []OtherChild `json:"children,omitempty"`
	Bucket
}

// Run is one Argo run as the usage statistics need it.
type Run struct {
	ID        string
	Workspace string
	CLI       string // profile name
	Engine    string
	// Sessions pairs the current ID with Transcript and, if distinct, the
	// launch binding's ID with RootTranscript. A move can keep the same ID.
	Sessions []string
	// Title is the manual rename, used as is; Transcript is the run's main
	// transcript, whose size and mtime keep a resolved title valid.
	Title          string
	Transcript     string
	NativeHome     string // recorded launch home when the transcript is unavailable
	RootTranscript string // launch transcript when the binding has moved
	// Place (the worktree, nametags.Place) and Started feed the suffix that
	// tells same-titled runs of a workspace apart (FT143-03).
	Place   string
	Started time.Time
}

type runSource struct{ engine, session, home string }

func (s *Service) runsBySource(files map[string]*fileState) (map[runSource]Run, error) {
	if s.opts.Runs == nil || len(files) == 0 {
		return nil, nil
	}
	list, err := s.opts.Runs()
	if err != nil {
		return nil, err
	}
	return indexRuns(list, files, func(st *fileState) homeKey { return homeKey{st.Engine, st.Home} }), nil
}

// RunsForTranscripts matches the rate meter's recent files to their runs
// without requiring the historical index to have completed a scan.
func RunsForTranscripts(list []Run, files map[string]Home) map[string]Run {
	runs := indexRuns(list, files, Home.key)
	out := make(map[string]Run)
	for path, h := range files {
		if r, ok := runs[runSource{h.Engine, SessionOf(h.Engine, path), h.Path}]; ok {
			out[path] = r
		}
	}
	return out
}

// indexRuns keeps the newest recorded binding per engine, session and home.
// A legacy ID-only match can fill a gap, never displace a recorded binding
// just because the rate meter can see only one of the session's homes.
// Exact bindings hit the reader's existing path index. For a miss, index
// only the available sessions before resolving aliases on disk. Most runs
// in a daemon's history have no files in the rate meter's recent window.
func indexRuns[T any](list []Run, files map[string]T, homeOf func(T) homeKey) map[runSource]Run {
	type sessionKey struct{ engine, id string }
	type location struct{ home, path string }
	var sessions map[sessionKey][]location
	aliases := map[string]string{}
	canonical := func(dir string) string {
		if _, ok := aliases[dir]; !ok {
			aliases[dir] = paths.Canonical(dir)
		}
		return aliases[dir]
	}
	resolve := func(engine, sid, transcript, native string) string {
		if file, ok := files[transcript]; ok && homeOf(file).engine == engine {
			return homeOf(file).path
		}
		if sessions == nil {
			sessions = make(map[sessionKey][]location)
			for path, file := range files {
				h := homeOf(file)
				key := sessionKey{h.engine, SessionOf(h.engine, path)}
				if key.id != "" {
					sessions[key] = append(sessions[key], location{h.path, path})
				}
			}
		}
		candidates := sessions[sessionKey{engine, sid}]
		switch {
		case len(candidates) == 0:
			return ""
		case filepath.IsAbs(transcript):
			// The bound main file can be idle while a subagent is active.
			// Resolve both sides, including linked projects/ and sessions/.
			path := paths.Canonical(transcript)
			for _, c := range candidates {
				if IsTranscript(canonical(TranscriptRoot(engine, c.home)), path) {
					return c.home
				}
			}
			// Discovery may have selected another hard link. Require the
			// same physical file before accepting a different home.
			if bound, err := os.Stat(transcript); err == nil {
				for _, c := range candidates {
					if info, err := os.Stat(c.path); err == nil && os.SameFile(bound, info) {
						return c.home
					}
				}
			}
		case filepath.IsAbs(native):
			return canonical(native)
		case transcript == "" && native == "":
			// Legacy manifests require one home, possibly with subagents.
			home := candidates[0].home
			for _, c := range candidates[1:] {
				if c.home != home {
					return ""
				}
			}
			return home
		}
		return ""
	}

	runs := make(map[runSource]Run)
	legacy := make(map[runSource]Run)
	for _, r := range list {
		for i, sid := range r.Sessions {
			if sid == "" {
				continue
			}
			transcript := r.Transcript
			if i > 0 {
				transcript = r.RootTranscript
			}
			key := runSource{r.Engine, sid, resolve(r.Engine, sid, transcript, r.NativeHome)}
			if key.home == "" {
				continue
			}
			dst := runs
			if transcript == "" && r.NativeHome == "" {
				dst = legacy
			}
			if _, seen := dst[key]; !seen {
				dst[key] = r
			}
		}
	}
	for key, r := range legacy {
		if _, seen := runs[key]; !seen {
			runs[key] = r
		}
	}
	return runs
}

// AgentRank is one row of byAgent: an Argo run (kind agent) or the usage of
// sessions Argo did not start, per cwd (kind external).
type AgentRank struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Run       string `json:"run,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	CLI       string `json:"cli,omitempty"`
	Engine    string `json:"engine,omitempty"`
	Session   string `json:"session,omitempty"`
	// NameTag is the sidebar's suffix for a run whose title another run of
	// the workspace shares (FT143-03); display only, Name is unchanged.
	NameTag string `json:"nameTag,omitempty"`
	Bucket
}

// PricingStatus tells the UI whether amounts are meaningful at all.
type PricingStatus struct {
	Configured bool   `json:"configured"`
	Currency   string `json:"currency,omitempty"`
	// Raw native IDs; an empty entry means a call did not record its model.
	UnpricedModels []string `json:"unpricedModels,omitempty"`
}

// Summary is GET /api/usage/summary.
type Summary struct {
	GeneratedAt    time.Time     `json:"generatedAt"`
	Timezone       string        `json:"timezone"`
	Days           int           `json:"days"`
	FirstDay       string        `json:"firstDay"`
	TodayDate      string        `json:"todayDate"`
	Scanning       bool          `json:"scanning"`
	LastScan       time.Time     `json:"lastScan,omitzero"`
	ScanDurationMs int64         `json:"scanDurationMs,omitempty"`
	Totals         Bucket        `json:"totals"`
	Today          Bucket        `json:"today"`
	Daily          []Day         `json:"daily"`
	ByCLI          []Rank        `json:"byCli"`
	ByModel        []Rank        `json:"byModel"`
	ByWorkspace    []Rank        `json:"byWorkspace"`
	ByAgent        []AgentRank   `json:"byAgent"`
	ByOther        []OtherRank   `json:"byOther"`
	Pricing        PricingStatus `json:"pricing"`
	Coverage       Coverage      `json:"coverage"`
	Warnings       []string      `json:"warnings,omitempty"`
}

type accum struct {
	Bucket
	cost     charge
	unpriced bool
	overflow bool
	declared bool
}

func (a *accum) add(b aggregate, cost charge) {
	a.Input += b.Input
	a.Output += b.Output
	a.CacheRead += b.CacheRead
	a.CacheWrite += b.CacheWrite
	a.Requests += b.Requests
	if cost.units == nil {
		a.unpriced = true
		return
	}
	a.cost.add(cost)
	if a.cost.overflows() {
		// Retain the finite lower bound and all the token counters.
		a.cost.units.Sub(a.cost.units, cost.units)
		a.overflow, a.unpriced = true, true
	}
}

func (a *accum) result() Bucket {
	b := a.Bucket
	b.Total = b.Input + b.Output + b.CacheRead + b.CacheWrite
	if a.cost.units != nil {
		cost := a.cost.amount()
		b.Cost = &cost
		b.CostPartial = a.unpriced
	}
	return b
}

func (b aggregate) tokens() model.ModelTokens {
	return model.ModelTokens{Model: b.Model, Input: b.Input, Output: b.Output, CacheRead: b.CacheRead, CacheWrite: b.CacheWrite}
}

// Summary aggregates the cached per-file buckets for the last days local
// calendar days. It does not scan; the background scanner publishes new
// buckets separately.
func (s *Service) Summary(days int) Summary {
	if days < 1 {
		days = 1
	}
	if days > historyDays {
		days = historyDays
	}
	loc, _, _ := s.zone()
	now := s.now().In(loc)
	todayDay := dayNumber(now, loc)
	firstDay := todayDay - uint32(days-1)
	return s.aggregate(firstDay, todayDay, days, nil)
}

// RangeWithin is Range limited to usage whose cwd lies inside one of roots
// (the daily review filtered to one workspace, US-09). Nil roots is the whole
// machine, as Range.
func (s *Service) RangeWithin(from, to time.Time, roots []string) Summary {
	firstDay, lastDay, days := s.rangeDays(from, to)
	if roots == nil {
		return s.aggregate(firstDay, lastDay, days, nil)
	}
	within := newResolver([]Project{{Name: "in", Roots: roots}})
	return s.aggregate(firstDay, lastDay, days, func(cwd string) bool { return within.label(cwd) == "in" })
}

// Range aggregates the cached per-file buckets for every local calendar day
// that intersects [from,to). It is the same accounting as Summary, exposed for
// the daily digest's explicit window. It never scans and never returns more
// than the fixed 31-day retention.
func (s *Service) Range(from, to time.Time) Summary { return s.RangeWithin(from, to, nil) }

func signedDayNumber(t time.Time, loc *time.Location) int64 {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400
}

// rangeDays is the local day span of [from,to), clamped to the retention.
// Empty, inverted, or wholly out-of-retention ranges return (0, 0, 0).
func (s *Service) rangeDays(from, to time.Time) (uint32, uint32, int) {
	if !from.Before(to) {
		return 0, 0, 0
	}
	loc, _, _ := s.zone()
	firstDay := signedDayNumber(from, loc)
	// to is exclusive: the last included day is the local day of to-1ns.
	lastDay := signedDayNumber(to.Add(-time.Nanosecond), loc)
	todayDay := signedDayNumber(s.now(), loc)
	earliest := todayDay - int64(historyDays-1)
	if earliest < 0 {
		earliest = 0
	}
	if firstDay < earliest {
		firstDay = earliest
	}
	if lastDay > todayDay {
		lastDay = todayDay
	}
	if firstDay > lastDay {
		return 0, 0, 0
	}
	return uint32(firstDay), uint32(lastDay), int(lastDay-firstDay) + 1
}

// aggregateInputs is the complete read-only input snapshot for one Summary
// aggregation. It is prepared once so the expensive per-bucket traversal can
// be reused while the published snapshot generation and metadata are stable.
type aggregateInputs struct {
	tz           string
	tzGen        int
	todayDay     uint32
	today        string
	firstDay     uint32
	lastDay      uint32
	days         int
	first        string
	keep         func(cwd string) bool
	files        map[string]*fileState
	gen          uint64
	homeSet      map[homeKey]Home
	coverage     Coverage
	scanning     bool
	lastScan     time.Time
	lastDuration time.Duration
	warnings     []string
	table        priceTable
	projects     []Project
	runs         map[runSource]Run
	titleRev     uint64
	cacheKey     string
}

func (s *Service) prepareAggregate(loc *time.Location, now time.Time, firstDay, lastDay uint32, days int, keep func(cwd string) bool) aggregateInputs {
	_, tz, tzGen := s.zone()
	now = now.In(loc)
	todayDay := dayNumber(now, loc)
	today := dayString(todayDay)
	if days < 0 || (days > 0 && firstDay > lastDay) {
		days = 0
	}
	first := ""
	if days > 0 {
		first = dayString(firstDay)
	}

	s.mu.RLock()
	files := s.files
	homeSet := s.homeSet
	coverage := s.coverage
	scanning := s.scanning
	lastScan := s.lastScan
	lastDuration := s.lastDuration
	warnings := slices.Clone(s.warnings)
	gen := s.dataGen
	s.mu.RUnlock()

	table, priceWarnings := s.pricesWithWarnings()
	warnings = append(warnings, priceWarnings...)
	var projects []Project
	if s.opts.Projects != nil {
		list, err := s.opts.Projects()
		if err != nil {
			warnings = append(warnings, "读取项目失败："+err.Error())
		} else {
			projects = list
		}
	}
	runs, err := s.runsBySource(files)
	if err != nil {
		warnings = append(warnings, "读取 Agent 记录失败，用量按目录归属："+err.Error())
	}
	titleRev := s.titles.revision()
	in := aggregateInputs{
		tz: tz, tzGen: tzGen, todayDay: todayDay, today: today,
		firstDay: firstDay, lastDay: lastDay, days: days, first: first, keep: keep,
		files: files, gen: gen, homeSet: homeSet, coverage: coverage,
		scanning: scanning, lastScan: lastScan, lastDuration: lastDuration,
		warnings: warnings, table: table, projects: projects, runs: runs, titleRev: titleRev,
	}
	if keep == nil {
		fp := newFingerprint()
		fp.str("summary-v1")
		fp.u64(gen)
		fp.u64(uint64(len(files)))
		fp.i64(int64(tzGen))
		fp.str(tz)
		fp.u64(uint64(firstDay))
		fp.u64(uint64(lastDay))
		fp.i64(int64(days))
		fp.str(first)
		fp.str(today)
		fp.u64(uint64(todayDay))
		hashStrings(fp, warnings)
		hashHomeSet(fp, homeSet)
		hashCoverage(fp, coverage)
		hashPriceTable(fp, table)
		hashProjects(fp, projects)
		hashRuns(fp, runs)
		fp.u64(titleRev)
		in.cacheKey = fp.finish()
	}
	return in
}

// aggregate sums the buckets of [firstDay,lastDay]; keep, when set, admits a
// bucket by its cwd.
func (s *Service) aggregate(firstDay, lastDay uint32, days int, keep func(cwd string) bool) Summary {
	loc, _, _ := s.zone()
	now := s.now().In(loc)
	in := s.prepareAggregate(loc, now, firstDay, lastDay, days, keep)
	if in.cacheKey != "" {
		if cached, probe, ok := s.summaryCacheGet(in.cacheKey); ok && s.summaryProbeValid(probe) {
			cached.GeneratedAt = s.now().UTC()
			cached.Scanning = in.scanning
			cached.LastScan = in.lastScan
			cached.ScanDurationMs = in.lastDuration.Milliseconds()
			return cached
		}
	}
	out, probe := s.aggregateFromInputs(in)
	if in.cacheKey != "" {
		s.summaryCachePut(in.cacheKey, out, probe)
	}
	return out
}

func (s *Service) aggregateFromInputs(in aggregateInputs) (Summary, *summaryProbe) {
	tz := in.tz
	todayDay := in.todayDay
	today := in.today
	days := in.days
	first := in.first
	firstDay, lastDay := in.firstDay, in.lastDay
	keep := in.keep
	files := in.files
	homeSet := in.homeSet
	coverage := in.coverage
	scanning := in.scanning
	lastScan := in.lastScan
	lastDuration := in.lastDuration
	warnings := slices.Clone(in.warnings)
	table := in.table
	projects := in.projects
	resolve := newResolver(projects)
	runs := in.runs
	byAgent := map[string]*accum{}
	agentRows := map[string]AgentRank{}
	agentRuns := map[string]Run{}
	byOther := map[string]*otherAccum{}
	top := newTopLevel(s.opts.UserHome)
	probe := newSummaryProbe(projects, top)
	label := func(cwd string) string {
		got := resolve.label(cwd)
		probe.labels[cwd] = got
		return got
	}
	baseExists := top.exists
	top.exists = func(p string) bool {
		if v, ok := probe.exists[p]; ok {
			return v
		}
		v := baseExists(p)
		probe.exists[p] = v
		return v
	}
	// Resolve each cwd once per read: the cache validates .git per call, and
	// one day × model × cwd bucket would otherwise repeat that stat.
	resolvedRepos := map[string]repoInfo{}
	repoOf := func(cwd string) repoInfo {
		if info, ok := resolvedRepos[cwd]; ok {
			return info
		}
		info := s.repos.repoOf(cwd)
		resolvedRepos[cwd] = info
		probe.repos[cwd] = info
		return info
	}

	daily := map[uint32]*accum{}
	if days > 0 {
		for day := firstDay; day <= lastDay; day++ {
			daily[day] = &accum{}
		}
	}
	total := &accum{}
	byCLI := map[string]*accum{}
	unclaimed := map[string]map[string]*accum{}
	claimEngines := map[string]string{}
	claimCandidates := map[string]map[string]ClaimProfile{}
	declaredOwners := map[string]*ClaimProfile{}
	byModel := map[string]*accum{}
	byWS := map[string]*accum{}
	unpriced := map[string]bool{}
	costOverflow := map[string]bool{}
	sumOverflow := map[string]bool{}

	var paths []string
	if days > 0 {
		paths = make([]string, 0, len(files))
		for path, st := range files {
			if st == nil || len(st.Buckets) == 0 {
				continue
			}
			paths = append(paths, path)
		}
		sort.Strings(paths)
	}
	cwdLabels := make(map[string]string, 64)
	for _, path := range paths {
		st := files[path]
		if st == nil {
			continue
		}
		run, isRun := runs[runSource{st.Engine, SessionOf(st.Engine, path), st.Home}]
		home := homeSet[homeKey{st.Engine, st.Home}]
		for _, b := range st.Buckets {
			if b.Day < firstDay || b.Day > lastDay || keep != nil && !keep(b.CWD) {
				continue
			}
			model := b.Model
			if model == "" {
				model = "未知"
			}
			workspace, cachedWS := cwdLabels[b.CWD]
			if !cachedWS {
				workspace = label(b.CWD)
				// Adding the main repository as a Project also brings in its
				// linked worktrees. An explicit cwd Project still wins.
				if workspace == "其他" {
					if info := repoOf(b.CWD); info.ok {
						workspace = label(info.repo)
					}
				}
				cwdLabels[b.CWD] = workspace
			}
			cost := table.cost(b.tokens())
			if cost.units != nil && cost.overflows() {
				costOverflow[model] = true
				cost = charge{}
			}
			if cost.units == nil {
				unpriced[b.Model] = true
			}
			total.add(b, cost)
			if a := daily[b.Day]; a != nil {
				a.add(b, cost)
			}
			cli, declared, claimEngine := cliOf(st, home, run, isRun, b.Model)
			addRank(byCLI, cli, b, cost)
			if declared {
				byCLI[cli].declared = true
				for _, w := range home.Wrappers {
					if w.Name == cli && w.Command != "" {
						owner := claimProfileOf(w)
						declaredOwners[cli] = &owner
						break
					}
				}
			}
			if claimEngine != "" {
				if claimCandidates[cli] == nil {
					claimCandidates[cli] = map[string]ClaimProfile{}
				}
				for _, w := range home.Wrappers {
					if w.Command != "" {
						claimCandidates[cli][w.Command] = claimProfileOf(w)
					}
				}
				claimEngines[cli] = claimEngine
				if b.Model != "" {
					if unclaimed[cli] == nil {
						unclaimed[cli] = map[string]*accum{}
					}
					addRank(unclaimed[cli], model, b, cost)
				}
			}
			key := "ext\x00" + b.CWD
			if isRun {
				key = "run\x00" + run.ID
				if _, ok := agentRows[key]; !ok {
					row := AgentRank{Kind: "agent", Run: run.ID, Workspace: run.Workspace, CLI: run.CLI, Engine: run.Engine}
					if len(run.Sessions) > 0 {
						row.Session = run.Sessions[0]
					}
					agentRows[key] = row
					agentRuns[key] = run
				}
			} else if _, ok := agentRows[key]; !ok {
				agentRows[key] = AgentRank{Kind: "external", Name: top.short(b.CWD)}
			}
			addRank(byAgent, key, b, cost)
			addRank(byModel, model, b, cost)
			addRank(byWS, workspace, b, cost)
			if workspace == "其他" {
				info := repoOf(b.CWD)
				var key string
				var row *otherAccum
				if info.ok {
					key = "repo\x00" + info.repo
					row = byOther[key]
					if row == nil {
						row = &otherAccum{repo: info.repo, path: info.repo, children: map[string]*otherChildAccum{}}
						byOther[key] = row
					}
					// Expansion keeps one row per actual cwd (the real path, so
					// symlink spellings merge) with its own tokens and last
					// activity; distinct cwds under one worktree must not be
					// folded together. The parent row still totals by repo, and
					// the child name's worktree-relative prefix keeps worktree
					// context without a new persisted shape.
					childKey := info.cwd
					if childKey == "" {
						childKey = b.CWD
					}
					child := row.children[childKey]
					if child == nil {
						child = &otherChildAccum{path: childKey}
						row.children[childKey] = child
					}
					child.add(b, cost)
					if b.Day > child.lastDay {
						child.lastDay = b.Day
					}
				} else {
					path := top.of(b.CWD)
					key = "dir\x00" + path
					row = byOther[key]
					if row == nil {
						row = &otherAccum{path: path}
						byOther[key] = row
					}
				}
				row.add(b, cost)
			}
		}
	}

	// A model's own running sum can overflow even when each of its events is
	// finite. Keep the existing partially-unpriced meaning for that model; the
	// model rows and every other ranking already carry CostPartial via accum.
	for model, a := range byModel {
		if a.overflow {
			sumOverflow[model] = true
			unpriced[model] = true
		}
	}
	for m := range costOverflow {
		warnings = append(warnings, "模型 "+m+" 的单价与 token 数相乘后超出可表示范围，已保留 token 用量并跳过该项费用；请调低该模型单价。")
	}
	for m := range sumOverflow {
		if costOverflow[m] {
			continue // the model's aggregate warning below is more specific
		}
		warnings = append(warnings, "模型 "+m+" 的费用合计超出可表示范围，已保留 token 用量并跳过部分费用；合计金额仅为下界，请检查该模型单价。")
	}
	// Different models can each have a finite subtotal while only their total
	// overflows. Do not blame whichever model happened to be added last or mark
	// every configured model as unpriced: only the aggregate is partial here.
	if total.overflow && len(sumOverflow) == 0 {
		warnings = append(warnings, "各模型的已定价费用分别可表示，但合计超出可表示范围，已保留 token 用量并跳过部分合计费用；合计金额仅为下界。")
	}
	out := Summary{
		GeneratedAt:    s.now().UTC(),
		Timezone:       tz,
		Days:           days,
		FirstDay:       first,
		TodayDate:      today,
		Scanning:       scanning,
		LastScan:       lastScan,
		ScanDurationMs: lastDuration.Milliseconds(),
		Totals:         total.result(),
		Today:          bucketAt(daily, todayDay),
		Daily:          make([]Day, 0, days),
		ByCLI:          ranks(byCLI),
		ByModel:        ranks(byModel),
		ByWorkspace:    ranks(byWS),
		ByAgent:        s.agentRanks(byAgent, agentRows, agentRuns),
		ByOther:        otherRanks(byOther, top),
		Pricing:        PricingStatus{Configured: table.configured()},
		Coverage:       coverage,
		Warnings:       dedupeStrings(warnings),
	}
	for i := range out.ByCLI {
		row := &out.ByCLI[i]
		row.Owner = declaredOwners[row.Name]
		if engine := claimEngines[row.Name]; engine != "" {
			set := claimCandidates[row.Name]
			candidates := make([]ClaimProfile, 0, len(set))
			for _, candidate := range set {
				candidates = append(candidates, candidate)
			}
			sort.Slice(candidates, func(i, j int) bool {
				if candidates[i].Name != candidates[j].Name {
					return candidates[i].Name < candidates[j].Name
				}
				return candidates[i].Command < candidates[j].Command
			})
			row.Claim = &ModelClaim{Engine: engine, Models: ranks(unclaimed[row.Name]), Candidates: candidates}
		}
	}
	if out.Pricing.Configured {
		out.Pricing.Currency = table.currencyOr()
	}
	for model := range unpriced {
		out.Pricing.UnpricedModels = append(out.Pricing.UnpricedModels, model)
	}
	sort.Strings(out.Pricing.UnpricedModels)
	if days > 0 {
		for day := firstDay; day <= lastDay; day++ {
			out.Daily = append(out.Daily, Day{Date: dayString(day), Bucket: daily[day].result()})
		}
	}
	return out, probe
}

// topLevel maps a cwd outside every Project to its top-level directory: the
// first directory below the user's home (matched in both spellings of a
// symlinked home, shown in the saved one), else the first path component.
type topLevel struct {
	home   string
	homes  []string
	exists func(string) bool
}

func newTopLevel(home string) topLevel {
	t := topLevel{exists: func(p string) bool { info, err := os.Stat(p); return err == nil && info.IsDir() }}
	if home != "" {
		t.home = filepath.Clean(home)
		t.homes = paths.Spellings(home)
	}
	return t
}

// of is the top-level directory's path; "" for an unknown cwd.
func (t topLevel) of(cwd string) string {
	if cwd == "" {
		return ""
	}
	cwd = filepath.Clean(cwd)
	for _, h := range t.homes {
		if rel, err := filepath.Rel(h, cwd); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.Join(t.home, strings.SplitN(rel, string(filepath.Separator), 2)[0])
		}
	}
	parts := strings.SplitN(strings.TrimPrefix(cwd, string(filepath.Separator)), string(filepath.Separator), 2)
	return string(filepath.Separator) + parts[0]
}

// short shows a cwd below the user's home as ~/…; "未知目录" when empty.
func (t topLevel) short(cwd string) string {
	if cwd == "" {
		return "未知目录"
	}
	cwd = filepath.Clean(cwd)
	for _, h := range t.homes {
		if rel, err := filepath.Rel(h, cwd); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if rel == "." {
				return "~"
			}
			return "~/" + rel
		}
	}
	return cwd
}

// otherAccum is one 其他 row while aggregating: a main repository with its
// worktrees, or a top-level directory no repository could be resolved for.
type otherAccum struct {
	accum
	repo     string
	path     string
	children map[string]*otherChildAccum
}

type otherChildAccum struct {
	accum
	path    string
	lastDay uint32
}

// otherRanks orders the usage outside every Project. Repositories are merged
// across their linked worktrees and carry each worktree's share and newest
// day; directories keep the UD-10 top-level rule.
func otherRanks(m map[string]*otherAccum, t topLevel) []OtherRank {
	out := make([]OtherRank, 0, len(m))
	for _, a := range m {
		row := OtherRank{Path: a.path, Bucket: a.result()}
		if a.repo != "" {
			row.Name = repoName(a.repo)
			row.Repo = true
			row.Addable = t.exists(a.repo)
			children := make([]OtherChild, 0, len(a.children))
			for _, c := range a.children {
				children = append(children, OtherChild{
					Name: t.worktreeName(a.repo, c.path), Path: c.path,
					LastDay: dayString(c.lastDay), Bucket: c.result(),
				})
			}
			sort.Slice(children, func(i, j int) bool {
				if children[i].Total != children[j].Total {
					return children[i].Total > children[j].Total
				}
				return children[i].Path < children[j].Path
			})
			row.Children = children
		} else {
			row.Name = a.path
			switch {
			case a.path == "":
				row.Name = "未知目录"
			case t.home != "" && strings.HasPrefix(a.path, t.home+string(filepath.Separator)):
				row.Name = "~" + strings.TrimPrefix(a.path, t.home)
				row.Addable = t.exists(a.path)
			}
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// cliOf names the CLI a bucket counts toward: its run's CLI, else a wrapper
// sharing the home whose declared model patterns match (declared), else
// 「<engine> 系（未区分）」 when wrappers share the home, else the home's label.
// The third result is the engine only for an unclassified bucket.
func cliOf(st *fileState, home Home, run Run, isRun bool, model string) (string, bool, string) {
	if isRun && run.CLI != "" {
		return run.CLI, false, ""
	}
	for _, w := range home.Wrappers {
		for _, pattern := range w.Models {
			if ok, err := pathpkg.Match(pattern, model); err == nil && ok {
				return w.Name, true, ""
			}
		}
	}
	if len(home.Wrappers) > 0 {
		if st.Engine == "codex" {
			return "Codex 系（未区分）", false, "codex"
		}
		return "Claude 系（未区分）", false, "claude"
	}
	if st.Label != "" {
		return st.Label, false, ""
	}
	return engineLabel(st.Engine), false, ""
}

// AgentName is a run's display name from the title cache (the rename, the
// stored or transcript title, else the run id); it never waits (BG101-01).
func (s *Service) AgentName(run Run) string { return s.titles.name(run, run.Transcript) }

// agentRanks orders byAgent like the other rankings and names each run
// from the title cache: it never waits for a title (BG101-01).
func (s *Service) agentRanks(m map[string]*accum, rows map[string]AgentRank, runs map[string]Run) []AgentRank {
	out := make([]AgentRank, 0, len(m))
	loc, _, _ := s.zone()
	items := []nametags.Item{}
	s.titles.sync()
	for key, a := range m {
		row := rows[key]
		row.Bucket = a.result()
		if row.Kind == "agent" {
			run := runs[key]
			row.Name = s.titles.nameSynced(run, run.Transcript)
			items = append(items, nametags.Item{Key: row.Run, Group: row.Workspace, Title: row.Name, Place: run.Place, CLI: row.CLI, Time: nametags.Clock(run.Started, loc)})
		}
		out = append(out, row)
	}
	tags := nametags.Tags(items)
	for i := range out {
		if out[i].Kind == "agent" {
			out[i].NameTag = tags[out[i].Run]
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func bucketAt(daily map[uint32]*accum, day uint32) Bucket {
	if a := daily[day]; a != nil {
		return a.result()
	}
	return Bucket{}
}

func claimProfileOf(w Wrapper) ClaimProfile {
	return ClaimProfile{Name: w.Name, Command: w.Command, Models: slices.Clone(w.Models)}
}

func addRank(m map[string]*accum, name string, b aggregate, cost charge) {
	a := m[name]
	if a == nil {
		a = &accum{}
		m[name] = a
	}
	a.add(b, cost)
}

func ranks(m map[string]*accum) []Rank {
	out := make([]Rank, 0, len(m))
	for name, a := range m {
		out = append(out, Rank{Name: name, Declared: a.declared, Bucket: a.result()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Name < out[j].Name
	})
	return out
}

type rootName struct {
	path string
	name string
}

type resolver struct{ roots []rootName }

func newResolver(projects []Project) resolver {
	var roots []rootName
	for _, p := range projects {
		name := p.Name
		if name == "" {
			name = "项目"
		}
		for _, root := range p.Roots {
			if root == "" {
				continue
			}
			// Transcripts record the resolved cwd; match both spellings of
			// a symlinked root (US-02).
			for _, path := range paths.Spellings(root) {
				roots = append(roots, rootName{path: path, name: name})
			}
		}
	}
	sort.Slice(roots, func(i, j int) bool {
		if len(roots[i].path) != len(roots[j].path) {
			return len(roots[i].path) > len(roots[j].path)
		}
		return roots[i].path < roots[j].path
	})
	return resolver{roots: roots}
}

// label attributes a cwd to the longest matching Project root, else 其他.
func (r resolver) label(cwd string) string {
	if cwd == "" {
		return "其他"
	}
	cwd = filepath.Clean(cwd)
	for _, root := range r.roots {
		rel, err := filepath.Rel(root.path, cwd)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return root.name
		}
	}
	return "其他"
}
