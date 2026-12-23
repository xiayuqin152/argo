package hostres

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"loom/internal/statefile"
)

// FT25-01: history points are kept for 24 hours in memory and appended every
// flushEvery samples to <state>/hostmetrics/<UTC date>.jsonl, so a loomd
// restart (an upgrade at night) does not empty the charts.
//
// The files are a cache in D68's sense: the first line names the format
// version; a file of another version is set aside with statefile.Quarantine
// (its bytes kept, never read or deleted here) and the cache starts again;
// a torn last line (a crash during a write) is skipped. Files older than
// keepDays are removed; only names this package writes are touched.
const (
	storeDir     = "hostmetrics"
	storeKind    = "hostmetrics"
	storeVersion = 1
	flushEvery   = 10 // 5 minutes on Darwin, 10 minutes on Linux
	keepDays     = 3
)

var storeName = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})\.jsonl$`)

type storeHeader struct {
	Kind    string `json:"kind"`
	Version int    `json:"version"`
}

func (m *Module) storePath(day string) string {
	return filepath.Join(m.o.StateDir, storeDir, day+".jsonl")
}

// load reads the points of the last Keep intervals back into the ring and
// removes files past keepDays. It returns what it had to set aside.
func (m *Module) load() (warnings []string) {
	if m.o.StateDir == "" {
		return nil
	}
	dir := filepath.Join(m.o.StateDir, storeDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			warnings = append(warnings, fmt.Sprintf("读取监控历史失败：%v", err))
		}
		return warnings
	}
	now := m.o.Now().UTC()
	oldest := now.Add(-time.Duration(m.o.Keep) * m.o.Interval)
	cutoff := now.AddDate(0, 0, -keepDays).Format(time.DateOnly)
	var days []string
	for _, e := range entries {
		match := storeName.FindStringSubmatch(e.Name())
		if match == nil || e.IsDir() {
			continue
		}
		if match[1] < cutoff {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				warnings = append(warnings, fmt.Sprintf("删除过期监控历史 %s 失败：%v", e.Name(), err))
			}
			continue
		}
		days = append(days, match[1])
	}
	sort.Strings(days)
	var points []Point
	for _, day := range days {
		ps, warn := readStoreFile(m.storePath(day))
		if warn != "" {
			warnings = append(warnings, warn)
		}
		for _, p := range ps {
			if p.At.After(oldest) && !p.At.After(now) {
				points = append(points, p)
			}
		}
	}
	sort.SliceStable(points, func(i, j int) bool { return points[i].At.Before(points[j].At) })
	m.mu.Lock()
	defer m.mu.Unlock()
	var last time.Time
	for _, p := range points {
		if p.At.After(last) { // a point written twice counts once
			m.history.push(p)
			last = p.At
		}
	}
	m.flushed = last
	return warnings
}

// readStoreFile reads one day file. Another version's file is quarantined.
func readStoreFile(path string) ([]Point, string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Sprintf("读取监控历史 %s 失败：%v", filepath.Base(path), err)
	}
	head, rest, _ := bytes.Cut(b, []byte("\n"))
	var h storeHeader
	if json.Unmarshal(head, &h) != nil || h.Kind != storeKind || h.Version != storeVersion {
		backup, qerr := statefile.Quarantine(path)
		if qerr != nil {
			return nil, fmt.Sprintf("监控历史 %s 不是版本 %d，也没能移开：%v", filepath.Base(path), storeVersion, qerr)
		}
		return nil, fmt.Sprintf("监控历史 %s 是版本 %d，已移到 %s，重新记录", filepath.Base(path), h.Version, filepath.Base(backup))
	}
	var out []Point
	sc := bufio.NewScanner(bytes.NewReader(rest))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var p Point
		if json.Unmarshal(sc.Bytes(), &p) == nil && !p.At.IsZero() {
			out = append(out, p)
		}
	}
	return out, ""
}

// flush appends the points newer than the last flushed one. A failed write
// leaves m.flushed alone, so the next flush writes them again; a line torn
// by that failure is skipped when read back, and load drops duplicates.
func (m *Module) flush() error {
	if m.o.StateDir == "" {
		return nil
	}
	m.mu.Lock()
	pending := m.history.after(m.flushed)
	m.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	byDay := map[string][]Point{}
	var days []string
	for _, p := range pending {
		day := p.At.UTC().Format(time.DateOnly)
		if byDay[day] == nil {
			days = append(days, day)
		}
		byDay[day] = append(byDay[day], p)
	}
	if err := os.MkdirAll(filepath.Join(m.o.StateDir, storeDir), 0o700); err != nil {
		return err
	}
	for _, day := range days {
		if err := m.appendDay(day, byDay[day]); err != nil {
			return err
		}
		m.mu.Lock()
		m.flushed = byDay[day][len(byDay[day])-1].At
		m.mu.Unlock()
	}
	return nil
}

func (m *Module) appendDay(day string, points []Point) error {
	path := m.storePath(day)
	last, empty, err := lastByte(path)
	created := errors.Is(err, os.ErrNotExist)
	var buf bytes.Buffer
	switch {
	case created || (err == nil && empty):
		h, _ := json.Marshal(storeHeader{Kind: storeKind, Version: storeVersion})
		buf.Write(h)
		buf.WriteByte('\n')
	case err != nil:
		return err
	case last != '\n':
		// A torn line from an earlier failed write: end it, so the first
		// new point is a line of its own.
		buf.WriteByte('\n')
	}
	for _, p := range points {
		b, err := json.Marshal(p)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		if created || empty {
			_ = f.Truncate(0)
		}
		f.Close()
		if created {
			_ = os.Remove(path)
		}
		return err
	}
	return f.Close()
}

// lastByte returns the file's last byte, or empty=true when the file has size 0.
func lastByte(path string) (last byte, empty bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, false, err
	}
	if fi.Size() == 0 {
		return 0, true, nil
	}
	b := make([]byte, 1)
	if _, err := f.ReadAt(b, fi.Size()-1); err != nil {
		return 0, false, err
	}
	return b[0], false, nil
}

// flushLogged is the minute loop's flush: an error is logged and retried by
// the next one.
func (m *Module) flushLogged() {
	if err := m.flush(); err != nil {
		log.Printf("hostres: 写监控历史失败（下次重试）：%v", err)
	}
}
