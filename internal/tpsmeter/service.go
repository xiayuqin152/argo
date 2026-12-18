package tpsmeter

import (
	"context"
	"errors"
	"log"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"loom/internal/agent/providers"
	"loom/internal/usagestats"
)

// Frame is the live push message, at most once per tick and only when a
// value changed: an idle meter sends one 0 and then nothing.
type Frame struct {
	Type string `json:"type"` // "tps"
	T    int64  `json:"t"`    // Unix milliseconds
	// Rate, Estimated, InFlight, Stalled and StalledAfter are Sample's:
	// the bar reads Rate (completed output only, FT162-01).
	Rate         float64 `json:"rate"`
	Estimated    float64 `json:"estimated"`
	InFlight     int     `json:"inFlight"`
	Stalled      int     `json:"stalled,omitempty"`
	StalledAfter float64 `json:"stalledAfter,omitempty"`
	// Error ends the feed: the transcripts cannot be watched. A later
	// subscription tries again.
	Error string `json:"error,omitempty"`
}

// Options configures the service; every field is injectable for tests.
type Options struct {
	// Homes lists the native homes to read; nil uses the usage statistics'
	// discovery.
	Homes func() []usagestats.Home
	// Watch subscribes the transcript roots on the process's one file
	// watcher and reports changed paths until stop is called. It returns
	// once the watches are in place, so a write after it returns is seen.
	Watch func(roots []string, changed func(paths []string)) (stop func(), err error)
	Now   func() time.Time
	// Tick is the push cadence (1 s).
	Tick time.Duration
	// Gateway is the optional calibration source; nil means none.
	Gateway *Gateway
	// Agents names the managed transcripts by path for the per-Agent lines.
	// Without it every line is named by CLI and directory.
	Agents func(files map[string]usagestats.Home) (map[string]AgentRef, error)
}

// AgentRef is an Argo Agent as the per Agent lines name it.
type AgentRef struct{ Name, Run string }

// Service tails the recently written transcripts into a Meter while someone
// subscribes, and answers history requests. With no subscriber it runs no
// goroutine, holds no watch and reads nothing; a history request reads what
// was appended since the last read, once.
type Service struct {
	opts Options
	now  func() time.Time
	tick time.Duration

	// ioMu serializes transcript scans and guards files. A waiting history
	// request can leave without interrupting the reader.
	ioMu      *semaphore.Weighted
	files     map[string]*tailFile
	lastScan  time.Time
	lastPrune time.Time

	mu      sync.Mutex
	meter   *Meter
	subs    map[*subscriber]struct{}
	dirty   map[string]bool
	last    Frame
	hasLast bool
	stop    context.CancelFunc // non-nil while the tail runs
	done    chan struct{}
	closed  bool
	stats   TailStats
}

type tailFile struct {
	path, engine, home, cli string
	aliases                 []string
	info                    os.FileInfo
	scanner                 *providers.RateScanner
}

type subscriber struct{ send func(Frame) }

// TailStats counts the tail's work (tests and the performance budget).
type TailStats struct {
	Files     int   // transcripts being tailed
	BytesRead int64 // transcript bytes read, backward search included
	Reads     int   // file reads that found appended bytes or reset
	Ticks     int
}

// New returns a stopped service.
func New(opts Options) *Service {
	if opts.Homes == nil {
		opts.Homes = usagestats.DiscoverHomes
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Tick <= 0 {
		opts.Tick = time.Second
	}
	return &Service{opts: opts, now: opts.Now, tick: opts.Tick, ioMu: semaphore.NewWeighted(1), files: map[string]*tailFile{},
		meter: NewMeter(), subs: map[*subscriber]struct{}{}, dirty: map[string]bool{}}
}

// Subscribe delivers frames to send until cancel is called. send must not
// block; it is called with the service's lock held. The first subscriber
// starts the tail; its first frame follows the backfill. A later subscriber
// gets the current frame at once.
func (s *Service) Subscribe(send func(Frame)) (cancel func()) {
	sub := &subscriber{send: send}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return func() {}
	}
	s.subs[sub] = struct{}{}
	if s.stop == nil {
		prevDone := s.done
		ctx, cancel := context.WithCancel(context.Background())
		s.stop, s.done = cancel, make(chan struct{})
		s.hasLast = false
		go s.run(ctx, s.done, prevDone)
	} else if s.hasLast {
		send(s.last)
	}
	var once sync.Once
	return func() { once.Do(func() { s.unsubscribe(sub) }) }
}

func (s *Service) unsubscribe(sub *subscriber) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.subs, sub)
	if len(s.subs) == 0 {
		s.stopLocked()
	}
}

func (s *Service) stopLocked() {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
}

// Close stops the tail; later subscriptions receive nothing.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.subs = map[*subscriber]struct{}{}
	s.stopLocked()
	done := s.done
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

// Stopped returns a channel closed once no tail goroutine runs (tests).
func (s *Service) Stopped() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done == nil {
		c := make(chan struct{})
		close(c)
		return c
	}
	return s.done
}

// Stats reports the tail's counters.
func (s *Service) Stats() TailStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// SetGatewaySettings updates the live calibration gateway's settings.
func (s *Service) SetGatewaySettings(g GatewaySettings) {
	if s != nil && s.opts.Gateway != nil {
		s.opts.Gateway.SetSettings(g)
	}
}

func (s *Service) run(ctx context.Context, done, prevDone chan struct{}) {
	defer close(done)
	if prevDone != nil {
		<-prevDone
	}
	if ctx.Err() != nil {
		return
	}
	homes := s.opts.Homes()
	var roots []string
	var watched []os.FileInfo
	for _, h := range homes {
		if ctx.Err() != nil {
			return
		}
		root := usagestats.TranscriptRoot(h.Engine, h.Path)
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			if slices.ContainsFunc(watched, func(prev os.FileInfo) bool { return os.SameFile(prev, info) }) {
				continue
			}
			watched = append(watched, info)
			roots = append(roots, root)
		}
	}
	if len(roots) > 0 && s.opts.Watch != nil {
		unwatch, err := s.opts.Watch(roots, s.changed)
		if err != nil {
			log.Printf("tps: 无法监听 transcript 目录：%v", err)
			s.fail(ctx, "无法监听 transcript 目录："+err.Error())
			return
		}
		defer unwatch()
	}
	s.catchUp(ctx, homes, true, nil)
	s.emit(ctx)
	ticker := time.NewTicker(s.tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.catchUp(ctx, homes, false, s.takeDirty())
			s.emit(ctx)
		}
	}
}

// fail ends the current subscribers' feed and lets the next subscription
// start over. A newer tail is left alone.
func (s *Service) fail(ctx context.Context, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	f := Frame{Type: "tps", T: s.now().UnixMilli(), Error: msg}
	for sub := range s.subs {
		sub.send(f)
	}
	s.subs = map[*subscriber]struct{}{}
	s.stopLocked()
}

func (s *Service) changed(paths []string) {
	s.mu.Lock()
	for _, p := range paths {
		s.dirty[p] = true
	}
	s.mu.Unlock()
}

func (s *Service) takeDirty() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.dirty) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.dirty))
	for p := range s.dirty {
		out = append(out, p)
	}
	s.dirty = map[string]bool{}
	return out
}

func (s *Service) emit(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	now := s.now()
	s.stats.Ticks++
	r := s.meter.Rate(now)
	f := Frame{Type: "tps", T: now.UnixMilli(), Rate: round1(r.Rate), Estimated: round1(r.Estimated), InFlight: r.InFlight,
		Stalled: r.Stalled, StalledAfter: r.StalledAfter}
	if prev := s.last; s.hasLast && f.Rate == prev.Rate && f.Estimated == prev.Estimated && f.InFlight == prev.InFlight &&
		f.Stalled == prev.Stalled && f.StalledAfter == prev.StalledAfter {
		return
	}
	s.last, s.hasLast = f, true
	for sub := range s.subs {
		sub.send(f)
	}
}

// catchUp reads what was appended. discover lists every transcript and
// tracks those written within Retention (a start, or a history request with
// no tail running); otherwise only the changed paths are read. A history
// request supplies no homes so that discovery waits for scan admission.
func (s *Service) catchUp(ctx context.Context, homes []usagestats.Home, discover bool, paths []string) {
	if s.ioMu.Acquire(ctx, 1) != nil {
		return
	}
	defer s.ioMu.Release(1)
	if discover && homes == nil {
		homes = s.opts.Homes()
	}
	if ctx.Err() != nil {
		return
	}
	now := s.now()
	cutoff := now.Add(-Retention)
	if s.lastScan.Before(cutoff) {
		// Nothing read for longer than the history holds: start fresh from
		// each file's recent tail instead of reading all that was appended.
		s.files = map[string]*tailFile{}
		s.mu.Lock()
		s.meter = NewMeter()
		s.mu.Unlock()
	}
	// An interrupted first scan can already have committed complete lines.
	// Keep their meter and cursors together for the next request.
	s.lastScan = now
	var targets []*tailFile
	var retired []string
	if !discover {
	changes:
		for _, path := range paths {
			if ctx.Err() != nil {
				return
			}
			h, ok := homeOf(homes, path)
			if !ok {
				continue
			}
			info, err := os.Stat(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				continue
			}
			tf := s.files[path]
			regular := err == nil && info.Mode().IsRegular()
			if tf == nil {
				// An atomic replacement can notify only the target of a
				// preferred session symlink. Recheck its previous owner too.
				for _, other := range s.files {
					if other.engine != h.Engine {
						continue
					}
					if slices.Contains(other.aliases, path) {
						tf = other
						break
					}
					if regular && os.SameFile(info, other.info) {
						// A newly created alias can change which session
						// owns the file, regardless of notification order.
						discover = true
						break changes
					}
				}
			}
			if tf != nil && (!regular || !os.SameFile(info, tf.info)) {
				// The selected path went away. A previously skipped hard link
				// can now be the only remaining path to this transcript.
				discover = true
				break
			}
			if !regular {
				continue
			}
			if tf != nil && tf.path != path {
				// Process a write through an alias against the chosen owner,
				// including same-size rewrites and changes in the saved size.
				path = tf.path
				h = usagestats.Home{Engine: tf.engine, Path: tf.home, Label: tf.cli}
			}
			targets = append(targets, s.track(h, path, info))
		}
	}
	if discover {
		trees := usagestats.ListHomeTranscripts(ctx, homes)
		// A cancelled walk returns nil. Keep the previous owners.
		if ctx.Err() != nil {
			return
		}
		targets = targets[:0]
		unseen := maps.Clone(s.files)
		var incomplete []usagestats.Home
		for _, tree := range trees {
			if tree.Err != nil {
				incomplete = append(incomplete, tree.Home)
			}
			for _, file := range tree.Files {
				if ctx.Err() != nil {
					return
				}
				path, info := file.Path, file.Info
				delete(unseen, path)
				if info.ModTime().Before(cutoff) {
					if s.files[path] != nil {
						retired = append(retired, path)
					}
					continue
				}
				tf := s.track(tree.Home, path, info)
				tf.aliases = file.Aliases
				targets = append(targets, tf)
			}
		}
		// A directory can be searchable but not listable. Preserve the
		// previous file unless it disappeared or a readable alias took over.
		for path, tf := range unseen {
			if ctx.Err() != nil {
				return
			}
			if _, failed := homeOf(incomplete, path); failed {
				info, err := os.Stat(path)
				stillPresent := err == nil && info.Mode().IsRegular() && os.SameFile(tf.info, info)
				unknown := err != nil && !errors.Is(err, os.ErrNotExist)
				if (stillPresent || unknown) && !slices.ContainsFunc(targets, func(other *tailFile) bool {
					return other.engine == tf.engine && os.SameFile(other.info, tf.info)
				}) {
					continue
				}
			}
			retired = append(retired, path)
		}
	}
	if len(retired) > 0 {
		s.drop(retired...)
	}
	for _, tf := range targets {
		if ctx.Err() != nil {
			break
		}
		s.read(ctx, tf, cutoff)
	}
	if discover || len(targets) > 0 || len(retired) > 0 || s.lastPrune.IsZero() || now.Sub(s.lastPrune) >= 15*time.Second || now.Before(s.lastPrune) {
		now = s.now()
		s.mu.Lock()
		// A later split can move a call's completion into retention. Keep
		// its earlier counters until the interrupted scan has caught up.
		if ctx.Err() == nil {
			s.lastPrune = now
			s.meter.Prune(now)
		}
		s.stats.Files = len(s.files)
		s.mu.Unlock()
	}
}

func homeOf(homes []usagestats.Home, path string) (usagestats.Home, bool) {
	for _, h := range homes {
		if usagestats.IsTranscript(usagestats.TranscriptRoot(h.Engine, h.Path), path) {
			return h, true
		}
	}
	return usagestats.Home{}, false
}

// track records the selected file. Defer backfill until we actually read it.
func (s *Service) track(h usagestats.Home, path string, info os.FileInfo) *tailFile {
	var aliases []string
	if tf := s.files[path]; tf != nil {
		if !os.SameFile(info, tf.info) || info.Size() < tf.info.Size() ||
			info.Size() == tf.info.Size() && !info.ModTime().Equal(tf.info.ModTime()) {
			// A rewrite can replace the uncommitted part of a partial read.
			aliases = tf.aliases
			s.drop(path)
		} else {
			tf.info, tf.home = info, h.Path
			if tf.cli != h.Label {
				tf.cli = h.Label
				s.mu.Lock()
				if src := s.meter.sources[path]; src != nil {
					src.cli = tf.cli
				}
				s.mu.Unlock()
			}
			return tf
		}
	}
	tf := &tailFile{path: path, aliases: aliases, info: info, engine: h.Engine, home: h.Path, cli: h.Label}
	s.files[path] = tf
	return tf
}

func (s *Service) drop(paths ...string) {
	for _, path := range paths {
		delete(s.files, path)
	}
	s.mu.Lock()
	s.meter.Drop(paths...)
	s.mu.Unlock()
}

func (s *Service) read(ctx context.Context, tf *tailFile, cutoff time.Time) {
	var events []providers.RateEvent
	var err error
	var before int64
	if tf.scanner != nil {
		if tf.scanner.CaughtUp(tf.info) {
			return
		}
		before = tf.scanner.Offset()
		events, err = tf.scanner.ReadContext(ctx)
	}
	reset := errors.Is(err, providers.ErrNativeUsageReset)
	if reset {
		// The file changed between discovery and opening it.
		s.mu.Lock()
		s.meter.Drop(tf.path)
		s.mu.Unlock()
	}
	if tf.scanner == nil || reset {
		offset, n, berr := backfillOffset(ctx, tf.path, tf.engine, tf.info.Size(), cutoff)
		if n > 0 {
			s.mu.Lock()
			s.stats.BytesRead += n
			s.mu.Unlock()
		}
		if berr != nil {
			delete(s.files, tf.path)
			return
		}
		tf.scanner = providers.NewRateScanner(tf.engine, tf.path, offset)
		before = offset
		events, err = tf.scanner.ReadContext(ctx)
	}
	if errors.Is(err, os.ErrNotExist) {
		s.drop(tf.path)
		return
	}
	// The CLI may have finished a call while discovery was running.
	now := s.now()
	// ReadContext advances through complete lines even on cancellation.
	// Apply exactly those events before releasing the scan lock.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats.BytesRead += tf.scanner.BytesRead()
	if tf.scanner.Offset() > before || reset {
		s.stats.Reads++
	}
	if len(events) > 0 {
		s.meter.Apply(tf.path, tf.engine, tf.cli, events, now)
	}
	if st := s.meter.sources[tf.path]; st != nil {
		// Publish the scanner's version, not the earlier directory entry.
		// Even an append with no rate events changes the page's stamp.
		st.stamp = tf.scanner.Stamp()
	}
}

// Performance contains independent native measurements from one transcript.
type Performance struct {
	OutputPerSecond float64 `json:"outputPerSecond,omitempty"`
	TTFTMs          int64   `json:"ttftMs,omitempty"`
}

// Performance reads only the already collected version of a chat page.
// A poll never starts discovery, waits for a scan, or consults other sources.
func (s *Service) Performance(engine, path string, stamp providers.TranscriptStamp) (Performance, bool) {
	if stamp == (providers.TranscriptStamp{}) || !s.mu.TryLock() {
		return Performance{}, false
	}
	defer s.mu.Unlock()
	st := s.meter.sources[path]
	if s.closed || st == nil || st.engine != engine || st.stamp != stamp {
		return Performance{}, false
	}
	now := s.now()
	cutoff := now.Add(-Retention)
	var p Performance
	if r := st.latest; r != nil && !r.End.Before(cutoff) && !r.End.After(now) {
		p.OutputPerSecond = float64(r.Output) / r.End.Sub(r.Start).Seconds()
	}
	if !st.ttftAt.Before(cutoff) && !st.ttftAt.After(now) {
		p.TTFTMs = st.ttftMs
	}
	return p, p != (Performance{})
}

func (s *Service) refresh(ctx context.Context) {
	s.mu.Lock()
	running := s.stop != nil
	s.mu.Unlock()
	if !running {
		s.catchUp(ctx, nil, true, nil)
	}
}

// Sources answers from the meter for the window ending now, reading what
// was appended first when no tail runs (as History does).
func (s *Service) Sources(window time.Duration) []SourceStat {
	s.refresh(context.Background())
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	return s.meter.Sources(now.Add(-window), now)
}

// HistoryQuery selects a history.
type HistoryQuery struct {
	Range time.Duration
	Step  time.Duration
	Dim   Dimension
	// Models includes native per-model usage on the same time grid. The
	// panel requests it; status-bar-only polls avoid the extra aggregation.
	Models bool
	// Since, when after now − Range, starts the buckets there instead (the
	// curve patches only its recent part).
	Since time.Time
}

// History answers from the meter. With no tail running it first reads
// what was appended since the last read. The gateway calibration, when on,
// is sampled after the meter's lock is released. A cancelled query returns
// an empty result and leaves completed records available for the next one.
func (s *Service) History(ctx context.Context, q HistoryQuery) History {
	if ctx.Err() != nil {
		return History{}
	}
	s.refresh(ctx)
	if ctx.Err() != nil {
		return History{}
	}
	agents, agentsErr := s.agentLookup(ctx, q.Dim)
	if ctx.Err() != nil {
		return History{}
	}
	h := func() History {
		s.mu.Lock()
		defer s.mu.Unlock()
		now := s.now()
		from := now.Add(-q.Range)
		if q.Since.After(from) {
			from = q.Since
		}
		return s.meter.history(from, now, q.Step, q.Dim, agents, q.Models)
	}()
	if agentsErr != nil {
		h.AgentsError = "读取 Agent 记录失败，按目录分线：" + agentsErr.Error()
	}
	if s.opts.Gateway != nil && ctx.Err() == nil {
		h.Gateway = s.opts.Gateway.Speeds(ctx)
	}
	return h
}

// agentLookup maps a tailed transcript to its Argo Agent through the
// transcript's native session id (FT162-02).
func (s *Service) agentLookup(ctx context.Context, dim Dimension) (AgentLookup, error) {
	if dim != DimAgent || s.opts.Agents == nil {
		return nil, nil
	}
	if err := s.ioMu.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	files := make(map[string]usagestats.Home, len(s.files))
	for path, tf := range s.files {
		files[path] = usagestats.Home{Engine: tf.engine, Path: tf.home}
	}
	s.ioMu.Release(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	refs, err := s.opts.Agents(files)
	if err != nil {
		return nil, err
	}
	return func(path string) (string, string, bool) {
		ref, ok := refs[path]
		return ref.Name, ref.Run, ok
	}, nil
}
