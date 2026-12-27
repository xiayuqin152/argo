package statefile

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Text says whether a kind's files hold text taken from the user's or an
// Agent's messages (run titles, prompts, requirements, review notes,
// notices). The purge of internal data rewrites those (BG123-01), so every
// kind must declare it: Register refuses a kind that does not.
type Text uint8

const (
	textUnset Text = iota
	NoText
	UserText
)

var rewritten struct {
	mu   sync.Mutex
	next int
	fns  map[int]func()
}

// OnTextRewritten registers fn, called after the files of UserText kinds
// were rewritten behind their owners' back (the purge): an owner that keeps
// such a file in memory reloads it there, or its next save would write the
// old text back. The returned func unregisters fn.
func OnTextRewritten(fn func()) func() {
	rewritten.mu.Lock()
	defer rewritten.mu.Unlock()
	if rewritten.fns == nil {
		rewritten.fns = map[int]func(){}
	}
	id := rewritten.next
	rewritten.next++
	rewritten.fns[id] = fn
	return func() {
		rewritten.mu.Lock()
		delete(rewritten.fns, id)
		rewritten.mu.Unlock()
	}
}

// TextRewritten tells every registered owner.
func TextRewritten() {
	rewritten.mu.Lock()
	ids := make([]int, 0, len(rewritten.fns))
	for id := range rewritten.fns {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	fns := make([]func(), 0, len(ids))
	for _, id := range ids {
		fns = append(fns, rewritten.fns[id])
	}
	rewritten.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// RedactStrings applies fn to every JSON string value of b (object keys are
// left alone, so the structure is kept) and reports whether one changed.
// Bytes that are not valid JSON (a quarantined copy) are scanned the same
// way as far as their strings go.
func RedactStrings(b []byte, fn func(string) string) ([]byte, bool) {
	var out bytes.Buffer
	changed := false
	for i := 0; i < len(b); {
		if b[i] != '"' {
			out.WriteByte(b[i])
			i++
			continue
		}
		end := i + 1
		for end < len(b) && b[end] != '"' {
			if b[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(b) { // unterminated: keep the rest as it is
			out.Write(b[i:])
			break
		}
		tok := b[i : end+1]
		i = end + 1
		if isKey(b[i:]) {
			out.Write(tok)
			continue
		}
		var s string
		if json.Unmarshal(tok, &s) != nil {
			out.Write(tok)
			continue
		}
		r := fn(s)
		if r == s {
			out.Write(tok)
			continue
		}
		var enc bytes.Buffer
		e := json.NewEncoder(&enc)
		e.SetEscapeHTML(false)
		e.Encode(r) //nolint:errcheck // a string always encodes
		out.Write(bytes.TrimRight(enc.Bytes(), "\n"))
		changed = true
	}
	if !changed {
		return b, false
	}
	return out.Bytes(), true
}

func isKey(rest []byte) bool {
	rest = bytes.TrimLeft(rest, " \t\r\n")
	return len(rest) > 0 && rest[0] == ':'
}

// copySuffix is what a .pre-v or quarantine copy adds to a state file name.
var copySuffix = regexp.MustCompile(`\.(pre-v\d+|invalid(-items)?)-[^/]*$`)

// copySuffixExact matches a copy suffix immediately following the live file
// name (anchored at the start of the trailing suffix).
var copySuffixExact = regexp.MustCompile(`^\.(pre-v\d+|invalid(-items)?)-[^/]*$`)

// LivePath returns the canonical live state file path for path when path is a
// .pre-v or .invalid copy of k, or path unchanged otherwise. Checking the live
// extension before stripping a trailing copy suffix preserves valid record
// names that themselves contain ".pre-v" or ".invalid" before the extension.
func (k *Kind) LivePath(path string) string {
	if k == nil || k.Glob == "" || path == "" || strings.HasSuffix(path, "/") || strings.HasSuffix(path, string(os.PathSeparator)) {
		return path
	}
	globBase := filepath.Base(filepath.FromSlash(k.Glob))
	base := filepath.Base(path)
	ext := filepath.Ext(globBase)
	if ext != "" && !strings.ContainsAny(ext, "*?[") {
		if strings.HasSuffix(base, ext) {
			return path
		}
		idx := strings.LastIndex(base, ext+".")
		if idx < 0 {
			return path
		}
		liveBase := base[:idx+len(ext)]
		suffix := base[idx+len(ext):]
		if !copySuffixExact.MatchString(suffix) {
			return path
		}
		if ok, _ := filepath.Match(globBase, liveBase); !ok {
			return path
		}
		return path[:len(path)-len(suffix)]
	}
	if ok, _ := filepath.Match(globBase, base); ok {
		return path
	}
	loc := copySuffix.FindStringIndex(base)
	if loc == nil {
		return path
	}
	liveBase := base[:loc[0]]
	if ok, _ := filepath.Match(globBase, liveBase); !ok {
		return path
	}
	return path[:len(path)-(len(base)-loc[0])]
}

// KindOf is the registered kind of the file at rel under root, also for a
// .pre-v or .invalid copy of one; nil when it is none.
func KindOf(root Root, rel string) *Kind {
	rel = filepath.FromSlash(filepath.ToSlash(rel))
	for _, k := range Kinds() {
		if k.Cache || k.Root != root {
			continue
		}
		if ok, _ := filepath.Match(filepath.FromSlash(k.Glob), k.LivePath(rel)); ok {
			return k
		}
	}
	return nil
}

// Files lists the regular files of k under d, with their .pre-v and
// .invalid copies when copies is set.
func (d Dirs) Files(k *Kind, copies bool) ([]string, error) {
	list, err := d.files(k)
	if err != nil || !copies {
		return list, err
	}
	for _, infix := range []string{".pre-v*", ".invalid-*"} {
		more, err := filepath.Glob(filepath.Join(escapeGlob(d.root(k.Root)), k.Glob) + infix)
		if err != nil {
			return nil, err
		}
		for _, m := range more {
			if info, err := os.Lstat(m); err == nil && info.Mode().IsRegular() {
				list = append(list, m)
			}
		}
	}
	return list, nil
}

var lockers struct {
	mu     sync.Mutex
	next   int
	byKind map[string]map[int]func(path string, fn func() error) error
}

// LockText registers lock for the files of kind: a rewrite behind the
// owner's back (the purge) runs fn inside it, so the owner's own writes
// cannot interleave and be lost (BG212-02); an owner that keeps the file in
// memory reloads it inside lock, after fn. The returned func unregisters it.
func LockText(kind string, lock func(path string, fn func() error) error) func() {
	lockers.mu.Lock()
	defer lockers.mu.Unlock()
	if lockers.byKind == nil {
		lockers.byKind = map[string]map[int]func(string, func() error) error{}
	}
	if lockers.byKind[kind] == nil {
		lockers.byKind[kind] = map[int]func(string, func() error) error{}
	}
	id := lockers.next
	lockers.next++
	lockers.byKind[kind][id] = lock
	return func() {
		lockers.mu.Lock()
		delete(lockers.byKind[kind], id)
		lockers.mu.Unlock()
	}
}

// WithTextLock runs fn on the file at path inside every lock registered for
// k (each registered owner in turn), or as is when there is none.
func (k *Kind) WithTextLock(path string, fn func() error) error {
	lockers.mu.Lock()
	run := fn
	for _, lock := range lockers.byKind[k.Name] {
		inner, lock := run, lock
		run = func() error { return lock(path, inner) }
	}
	lockers.mu.Unlock()
	return run()
}
