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
	size    int64
	mtime   time.Time
	scanner *providers.UsageScanner
	models  map[string]*aggregateValue
}

type sessionCache struct {
	mu    sync.Mutex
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
	table, _ := loadPrices(s.configPath)
	acc := &accum{}
	unpriced := map[string]bool{}
	var errs []error
	s.sessions.mu.Lock()
	defer s.sessions.mu.Unlock()
	if s.sessions.files == nil || len(s.sessions.files) > maxSessionFiles {
		s.sessions.files = map[string]*sessionFile{}
	}
	for _, path := range paths {
		f, err := s.sessions.read(engine, path)
		if err != nil {
			errs = append(errs, err)
		}
		if f == nil {
			continue
		}
		for model, v := range f.models {
			cost, priced := 0.0, false
			if table.configured() {
				cost, priced = table.cost(Event{Model: model, Input: v.input, Output: v.output, CacheRead: v.cacheRead, CacheWrite: v.cacheWrite})
			}
			if !priced {
				name := model
				if name == "" {
					name = "未知"
				}
				unpriced[name] = true
			}
			acc.add(v.input, v.output, v.cacheRead, v.cacheWrite, v.requests, cost, priced)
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

// read brings one transcript up to date. A file that shrank or was replaced
// is read again from the start; a malformed line is reported while the lines
// after it still count.
func (c *sessionCache) read(engine, path string) (*sessionFile, error) {
	info, err := os.Stat(path)
	if err != nil {
		delete(c.files, path)
		return nil, err
	}
	f := c.files[path]
	if f != nil && f.size == info.Size() && f.mtime.Equal(info.ModTime()) {
		return f, nil
	}
	if f == nil || info.Size() < f.size {
		f = &sessionFile{scanner: providers.NewUsageScanner(engine, path, 0, "", ""), models: map[string]*aggregateValue{}}
	}
	records, err := f.scanner.Read()
	if errors.Is(err, providers.ErrNativeUsageReset) {
		f = &sessionFile{scanner: providers.NewUsageScanner(engine, path, 0, "", ""), models: map[string]*aggregateValue{}}
		records, err = f.scanner.Read()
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
	f.size, f.mtime = info.Size(), info.ModTime()
	c.files[path] = f
	return f, err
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
