package diag

// 导出诊断包 (FT27-01): the host half of the bundle the Mac shell (or a plain
// browser) saves when the user reports a problem. Everything here only reads:
// log lines inside a time window, cut to a byte budget, and masked before they
// are written into a zip held in memory. Nothing is uploaded anywhere.

import (
	"archive/zip"
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/redact"
)

const (
	// MaxLineBytes cuts one log line (a stack dump written as one line, a
	// pasted blob); the cut never splits a UTF-8 character.
	MaxLineBytes = 16 << 10
	// MaxLogBytes is each log's budget inside the window; the newest lines win.
	MaxLogBytes = 8 << 20
)

// Masker masks credentials (redact.Text) and replaces the home directory, in
// every spelling that reaches a log (the symlinked one too, e.g. /home/u and
// /real/home/u), with "~".
type Masker struct{ homes []*regexp.Regexp }

// NewMasker resolves each home and its symlink target; empty and "/" are
// ignored, so a missing HOME masks credentials only.
func NewMasker(homes ...string) Masker {
	seen := map[string]bool{}
	var list []string
	add := func(p string) {
		p = strings.TrimRight(filepath.Clean(p), "/")
		if p != "" && p != "." && !seen[p] {
			seen[p] = true
			list = append(list, p)
		}
	}
	for _, h := range homes {
		if h == "" {
			continue
		}
		add(h)
		if real, err := filepath.EvalSymlinks(h); err == nil {
			add(real)
		}
	}
	// Longest first: the longer spelling before a home that is its suffix.
	sort.Slice(list, func(i, j int) bool { return len(list[i]) > len(list[j]) })
	var m Masker
	for _, p := range list {
		// Only the whole name: /home/u2 is not under /home/u.
		m.homes = append(m.homes, regexp.MustCompile(regexp.QuoteMeta(p)+`([^\w.-]|$)`))
	}
	return m
}

// Text masks s. The home directory is replaced first: a random temporary
// home (mktemp's mixed-case suffix) would otherwise read as one high-entropy
// key together with the path around it, and the home rule would no longer
// match the already-masked text. Credentials are still masked afterwards, so
// a home path never bypasses redact.Text.
func (m Masker) Text(s string) string {
	for _, re := range m.homes {
		s = re.ReplaceAllString(s, "~${1}")
	}
	return redact.Text(s)
}

// Stamp reads a line's time; ok is false for a line without one (a stack
// trace, a wrapped message), which then belongs to the line before it.
type Stamp func(line string) (t time.Time, ok bool)

// TextStamp reads the timestamp prefix loomd.log and ptyd.log lines carry:
// either RFC 3339 (startup lines) or Go's standard log local-time prefix
// ("2006/01/02 15:04:05", with optional fractional seconds).
func TextStamp(line string) (time.Time, bool) {
	head, rest, found := strings.Cut(line, " ")
	if t, err := time.Parse(time.RFC3339Nano, head); err == nil {
		return t, true
	}
	if found && len(head) == 10 && head[4] == '/' && head[7] == '/' {
		clock, _, _ := strings.Cut(rest, " ")
		if t, err := time.ParseInLocation("2006/01/02 15:04:05.999999999", head+" "+clock, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// JSONStamp reads the "time" field of a JSON line (supervise events.jsonl).
func JSONStamp(line string) (time.Time, bool) {
	var v struct {
		Time time.Time `json:"time"`
	}
	if !strings.HasPrefix(line, "{") || json.Unmarshal([]byte(line), &v) != nil || v.Time.IsZero() {
		return time.Time{}, false
	}
	return v.Time, true
}

// Window is one log's lines at or after Since.
type Window struct {
	Lines   []string
	Dropped int  // older in-window lines left out for the byte budget
	Cut     int  // lines shortened to MaxLineBytes
	NoFile  bool // the log does not exist (yet)
}

// ReadWindow reads files (oldest first, as logrotate.Files lists them) and
// keeps the lines stamped at or after since, plus the unstamped lines that
// follow a kept one. A file last written before since is skipped unread. All
// files are opened before any is read, so a rotation meanwhile renames what
// is already open instead of moving lines between two reads.
func ReadWindow(files []string, since time.Time, stamp Stamp, budget int) (Window, error) {
	var w Window
	var open []*os.File
	defer func() {
		for _, f := range open {
			f.Close()
		}
	}()
	exists := false
	for _, p := range files {
		info, err := os.Stat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue // rotated away since it was listed
		}
		exists = true
		if err == nil && info.ModTime().Before(since) {
			continue
		}
		f, err := os.Open(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return w, err
		}
		open = append(open, f)
	}
	w.NoFile = !exists
	size := 0
	keep := false
	for _, f := range open {
		r := bufio.NewReaderSize(f, 64<<10)
		for {
			line, cut, err := readLine(r)
			if cut {
				w.Cut++
			}
			if line != "" || err == nil {
				if t, ok := stamp(line); ok {
					keep = !t.Before(since)
				}
				if keep {
					w.Lines = append(w.Lines, line)
					size += len(line) + 1
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return w, err
			}
		}
	}
	for size > budget && len(w.Lines) > 0 {
		size -= len(w.Lines[0]) + 1
		w.Lines = w.Lines[1:]
		w.Dropped++
	}
	return w, nil
}

// readLine reads one line without its newline. An over-long line is cut to
// MaxLineBytes, dropping a character the cut split; the rest is discarded.
func readLine(r *bufio.Reader) (line string, cut bool, err error) {
	var buf []byte
	for {
		chunk, e := r.ReadSlice('\n')
		if e == nil {
			chunk = chunk[:len(chunk)-1]
		}
		if room := MaxLineBytes - len(buf); len(chunk) > room {
			chunk, cut = chunk[:room], true
		}
		buf = append(buf, chunk...)
		if e != bufio.ErrBufferFull {
			err = e
			break
		}
	}
	if cut {
		if i := lastRuneStart(buf); !utf8.FullRune(buf[i:]) {
			buf = buf[:i]
		}
		return string(buf) + " …（本行过长，已截断）", true, err
	}
	return string(buf), false, err
}

func lastRuneStart(b []byte) int {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			return i
		}
	}
	return len(b)
}

// File is one entry of the zip.
type File struct {
	Name string
	Body []byte
}

// Zip writes files into one deflated zip, stamped now.
func Zip(w io.Writer, files []File, now time.Time) error {
	z := zip.NewWriter(w)
	for _, f := range files {
		h := &zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: now}
		h.SetMode(0o600)
		fw, err := z.CreateHeader(h)
		if err != nil {
			return err
		}
		if _, err := fw.Write(f.Body); err != nil {
			return err
		}
	}
	return z.Close()
}
