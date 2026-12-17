package usagestats

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"loom/internal/agent/model"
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
	mu        sync.Mutex
	id        transcriptID
	stamp     providers.TranscriptStamp
	lastUsed  int64
	scanner   *providers.UsageScanner
	models    map[string]*aggregateValue
	responses map[uint64]model.ModelTokens // only multi-file queries need per-ID deductions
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
		return WithSubagents("claude", main)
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
	if len(paths) > 1 {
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
	f := &sessionFile{lastUsed: c.seq}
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
		f.scanner, f.models, f.stamp = nil, nil, providers.TranscriptStamp{}
		c.dropIfSame(path, f)
		return nil, err
	}
	id := identifyTranscript(engine, info)
	if seen[id] {
		return nil, nil
	}
	seen[id] = true
	stamp := providers.StampTranscript(info)
	indexIDs := messages != nil && engine == "codex"
	reindex := indexIDs && f.responses == nil
	if f.id != id || f.stamp != stamp || reindex {
		if reindex || f.id != id || info.Size() <= f.stamp.Size || info.Size() < f.scanner.Offset() {
			f.id = id
			f.scanner = providers.NewUsageScanner(engine, path, 0, "", "")
			f.models = map[string]*aggregateValue{}
			f.responses = nil
		}
		records, readErr := f.scanner.Read()
		if errors.Is(readErr, providers.ErrNativeUsageReset) {
			f.scanner = providers.NewUsageScanner(engine, path, 0, "", "")
			f.models = map[string]*aggregateValue{}
			f.responses = nil
			records, readErr = f.scanner.Read()
		}
		if indexIDs && f.responses == nil {
			f.responses = map[uint64]model.ModelTokens{}
		}
		for _, r := range records {
			if h := r.ResponseHash; h != 0 && f.responses != nil {
				v := f.responses[h]
				if p := r.Previous; p != nil {
					v.Input, v.Output, v.CacheRead, v.CacheWrite = p.Input, p.Output, p.CacheRead, p.CacheWrite
				}
				v.Model = r.Model
				v.Input += r.Input
				v.Output += r.Output
				v.CacheRead += r.CacheRead
				v.CacheWrite += r.CacheWrite
				f.responses[h] = v
			}
			v := f.models[r.Model]
			if v == nil {
				v = &aggregateValue{}
				f.models[r.Model] = v
			}
			v.addUsage(r)
		}
		if readErr == nil {
			f.stamp = stamp
		} else {
			f.stamp = providers.TranscriptStamp{}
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
		deduct := func(hash uint64, model string, input, output, read, write int64) {
			if messages[hash] {
				deductCall(snap, model, input, output, read, write)
			}
			messages[hash] = true
		}
		for m := range f.scanner.ClaudeMessages {
			deduct(m.Hash, m.Model, m.Input, m.Output, m.CacheRead, m.CacheWrite)
		}
		for hash, c := range f.responses {
			deduct(hash, c.Model, c.Input, c.Output, c.CacheRead, c.CacheWrite)
		}
	}
	return snap, err
}

func deductCall[K comparable](totals map[K]aggregateValue, key K, input, output, read, write int64) {
	v := totals[key]
	v.requests--
	if v.requests <= 0 {
		delete(totals, key)
		return
	}
	v.input -= input
	v.output -= output
	v.cacheRead -= read
	v.cacheWrite -= write
	totals[key] = v
}

func claudeSubagentTranscripts(main string) []string {
	subRoot := filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents")
	var subs []string
	_ = fs.WalkDir(os.DirFS(subRoot), ".", func(rel string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && rel != "." {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".jsonl") || strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		if isWorkflowJournal(filepath.Join("subagents", rel)) {
			return nil
		}
		path := filepath.Join(subRoot, filepath.FromSlash(rel))
		var info os.FileInfo
		if d.Type()&fs.ModeSymlink != 0 {
			info, err = os.Stat(path)
		} else {
			info, err = d.Info()
		}
		if err == nil && info.Mode().IsRegular() {
			subs = append(subs, path)
		}
		return nil
	})
	sort.Strings(subs)
	return subs
}

// WithSubagents adds the subagent transcripts that sit next to a Claude main
// transcript (<session>.jsonl and transcripts below <session>/subagents/,
// including Workflow agent transcripts).
func WithSubagents(engine, main string) []string {
	out := []string{main}
	if engine == "claude" {
		out = append(out, claudeSubagentTranscripts(main)...)
	}
	return out
}
