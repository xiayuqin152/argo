package usagestats

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/providers"
)

// SessionUsage is one native session's whole token accounting (FT56-04: a
// race member's 「本次用量」). It is read from that session's own transcripts
// with the same parser and price table as the statistics, not from the
// day-bucketed index, so it covers the session whatever its age.
type SessionUsage struct {
	Bucket
	Found    bool     `json:"found"`              // a transcript of the session exists
	Currency string   `json:"currency,omitempty"` // set with Cost
	Unpriced []string `json:"unpriced,omitempty"` // models the price table does not name
}

// sessionFile is one transcript read so far: the scanner continues from its
// offset, so a growing transcript costs only its new lines.
type sessionFile struct {
	mu       sync.Mutex
	id       transcriptID
	size     int64
	mtime    time.Time
	lastUsed int64
	scanner  *providers.UsageScanner
	models   map[string]*aggregateValue
}

type sessionCache struct {
	mu    sync.Mutex
	seq   int64
	files map[string]*sessionFile
}

// maxSessionFiles bounds the cache; the comparison asks for a few sessions.
const maxSessionFiles = 256

// SessionTranscripts lists the transcripts of one native session in home:
// Claude's <session>.jsonl (found below projects/, as cwd's directory or any
// other) and its subagents/ files; Codex's rollout named for the session.
func SessionTranscripts(engine, home, cwd, session string) []string {
	if session == "" || home == "" || strings.ContainsAny(session, `/\*?[`) {
		return nil
	}
	var out []string
	switch engine {
	case "claude":
		main := providers.ClaudeTranscriptPath(home, cwd, session)
		if _, err := os.Stat(main); err != nil {
			return nil
		}
		out = append(out, main)
		subs, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "*.jsonl"))
		sort.Strings(subs)
		out = append(out, subs...)
	case "codex":
		for _, pattern := range []string{
			filepath.Join(home, "sessions", "*", "*", "*", "*-"+session+".jsonl"),
			filepath.Join(home, "archived_sessions", "*-"+session+".jsonl"),
		} {
			found, _ := filepath.Glob(pattern)
			sort.Strings(found)
			out = append(out, found...)
		}
	}
	return out
}

// SessionUsage sums one session's transcripts. A model the price table does
// not name leaves the cost partial (or absent when nothing is priced); no
// price table means tokens only.
func (s *Service) SessionUsage(engine, home, cwd, session string) (SessionUsage, error) {
	return s.UsageOfFiles(engine, SessionTranscripts(engine, home, cwd, session))
}

// UsageOfFiles is SessionUsage for transcripts already located: a hand-started
// CLI's bound transcript is known from its process, not from a session's name.
// A Claude main transcript brings its subagents' files along.
func (s *Service) UsageOfFiles(engine string, paths []string) (SessionUsage, error) {
	out := SessionUsage{Found: len(paths) > 0}
	if !out.Found {
		return out, nil
	}
	table := s.prices()
	acc := &accum{}
	unpriced := map[string]bool{}
	var errs []error
	seen := make(map[transcriptID]bool, len(paths))
	var messages map[uint64]bool
	if engine == "claude" && len(paths) > 1 {
		messages = make(map[uint64]bool)
	}
	for _, path := range paths {
		models, err := s.sessions.read(engine, path, seen, messages)
		if err != nil {
			errs = append(errs, err)
		}
		for model, v := range models {
			b := aggregate{Model: model, Input: v.input, Output: v.output, CacheRead: v.cacheRead, CacheWrite: v.cacheWrite, Requests: v.requests}
			cost := table.cost(b.tokens())
			if cost.units == nil || cost.overflows() {
				cost = charge{}
				name := model
				if name == "" {
					name = "未知"
				}
				unpriced[name] = true
			}
			acc.add(b, cost)
		}
	}
	out.Bucket = acc.result()
	if out.Cost != nil {
		out.Currency = table.currencyOr()
	}
	for m := range unpriced {
		out.Unpriced = append(out.Unpriced, m)
	}
	sort.Strings(out.Unpriced)
	return out, errors.Join(errs...)
}

func (c *sessionCache) entry(path string) *sessionFile {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.files == nil {
		c.files = map[string]*sessionFile{}
	}
	c.seq++
	if f := c.files[path]; f != nil {
		f.lastUsed = c.seq
		return f
	}
	if len(c.files) >= maxSessionFiles {
		oldestKey := ""
		var oldestSeq int64
		for k, v := range c.files {
			if oldestKey == "" || v.lastUsed < oldestSeq {
				oldestKey, oldestSeq = k, v.lastUsed
			}
		}
		if oldestKey != "" {
			delete(c.files, oldestKey)
		}
	}
	f := &sessionFile{size: -1, lastUsed: c.seq}
	c.files[path] = f
	return f
}

func (c *sessionCache) dropIfSame(path string, f *sessionFile) {
	c.mu.Lock()
	if c.files[path] == f {
		delete(c.files, path)
	}
	c.mu.Unlock()
}

// read brings one transcript up to date without holding c.mu across disk I/O.
// A file that shrank or was replaced is read again from the start; a malformed
// line is reported while the lines after it still count.
func (c *sessionCache) read(engine, path string, seen map[transcriptID]bool, messages map[uint64]bool) (map[string]aggregateValue, error) {
	f := c.entry(path)
	f.mu.Lock()
	defer f.mu.Unlock()

	info, err := os.Stat(path)
	if err == nil && !info.Mode().IsRegular() {
		err = &os.PathError{Op: "read", Path: path, Err: os.ErrInvalid}
	}
	if err != nil {
		f.id = transcriptID{}
		f.scanner, f.models, f.size, f.mtime = nil, nil, -1, time.Time{}
		c.dropIfSame(path, f)
		return nil, err
	}
	id := identifyTranscript(engine, info)
	if seen[id] {
		return nil, nil
	}
	seen[id] = true
	if f.id != id || info.Size() != f.size || !info.ModTime().Equal(f.mtime) {
		if f.id != id || info.Size() <= f.size || info.Size() < f.scanner.Offset() {
			f.id = id
			f.scanner = providers.NewUsageScanner(engine, path, 0, "", "")
			f.models = map[string]*aggregateValue{}
		}
		records, readErr := f.scanner.Read()
		if errors.Is(readErr, providers.ErrNativeUsageReset) {
			f.scanner = providers.NewUsageScanner(engine, path, 0, "", "")
			f.models = map[string]*aggregateValue{}
			records, readErr = f.scanner.Read()
		}
		for _, r := range records {
			v := f.models[r.Model]
			if v == nil {
				v = &aggregateValue{}
				f.models[r.Model] = v
			}
			v.input += r.Input
			v.output += r.Output
			v.cacheRead += r.CacheRead
			v.cacheWrite += r.CacheWrite
			if !r.Delta { // a later line of one reply is not another request
				v.requests++
			}
		}
		if readErr == nil {
			f.size, f.mtime = info.Size(), info.ModTime()
		} else {
			f.size, f.mtime = -1, time.Time{}
		}
		err = readErr
	}
	if len(f.models) == 0 {
		return nil, err
	}
	snap := make(map[string]aggregateValue, len(f.models))
	for m, v := range f.models {
		snap[m] = *v
	}
	// SessionTranscripts lists the main transcript first. Deduct later
	// copies from this query only, leaving each file's cached totals intact.
	if messages != nil {
		for m := range f.scanner.ClaudeMessages {
			if !messages[m.Hash] {
				messages[m.Hash] = true
				continue
			}
			v := snap[m.Model]
			v.requests--
			if v.requests == 0 {
				delete(snap, m.Model)
				continue
			}
			v.input -= m.Input
			v.output -= m.Output
			v.cacheRead -= m.CacheRead
			v.cacheWrite -= m.CacheWrite
			snap[m.Model] = v
		}
	}
	return snap, err
}

// WithSubagents adds the subagent transcripts that sit next to a Claude main
// transcript (<session>.jsonl and <session>/subagents/*.jsonl).
func WithSubagents(engine, main string) []string {
	out := []string{main}
	if engine == "claude" {
		subs, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "*.jsonl"))
		sort.Strings(subs)
		out = append(out, subs...)
	}
	return out
}
