// Package slots is the machine-wide "heavy work" quota (FT20-04): `loomd slot
// run <name> -- <command…>` waits for one of the slot's places, then runs the
// command holding it; `loomd slot list` and GET /api/slots show who holds
// and who waits.
//
// Places are defined in config.json:
//
//	{"slots": {"heavy": {"max": 2}}}
//
// Everything lives under StateDir()/slots/<name>/ and is guarded by flock, so
// any process of this user takes part without loomd serve:
//
//   - slot.<i> is place i. A holder flocks it and execs the command with that
//     descriptor inherited, so the place is held until every process of the
//     command's tree that kept the descriptor has exited (a crash or kill
//     releases it too). slot.<i>.json says who took it.
//   - queue/<priority>-<arrival ns>-<pid> is a waiter's ticket, flocked by
//     the waiter for as long as it waits. Tickets are served by priority
//     (0 = a team Lead's --priority high, 1 = everyone else), then arrival.
//     An unlocked ticket belongs to a waiter that is gone.
//
// Admission is the place count only: the CPU/memory thresholds of FT20-02
// are not in this line yet.
package slots

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/configfile"
	"loom/internal/paths"
	"loom/internal/procid"
)

// Priorities of a waiter or holder.
const (
	PriorityHigh   = "high"
	PriorityNormal = "normal"
)

// ErrUnknown is returned for a slot name config.json does not define.
var ErrUnknown = errors.New("名额没有定义")

var validName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]{0,63}$`)

// Config reads the "slots" section of config.json: name → max.
func Config() (map[string]int, error) {
	cfg, _, err := configfile.Read()
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	raw, ok := cfg["slots"]
	if !ok || string(raw) == "null" {
		return out, nil
	}
	var section map[string]struct {
		Max *int `json:"max"`
	}
	if err := json.Unmarshal(raw, &section); err != nil {
		return nil, fmt.Errorf("config.json 里的 \"slots\" 格式不对：%v", err)
	}
	for name, s := range section {
		if !validName.MatchString(name) {
			return nil, fmt.Errorf("config.json 里的名额名 %q 只能用字母、数字、_ - .", name)
		}
		if s.Max == nil || *s.Max < 1 {
			return nil, fmt.Errorf("config.json 里的 slots.%s.max 必须是正整数", name)
		}
		out[name] = *s.Max
	}
	return out, nil
}

// maxOf is the configured max of one slot.
func maxOf(name string) (int, error) {
	cfg, err := Config()
	if err != nil {
		return 0, err
	}
	max, ok := cfg[name]
	if !ok {
		return 0, fmt.Errorf("%w：%s（在 config.json 里加 {\"slots\":{%q:{\"max\":2}}}）", ErrUnknown, name, name)
	}
	return max, nil
}

func slotDir(name string) (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "slots", name), nil
}

// Entry is one waiter's or holder's record.
type Entry struct {
	PID      int        `json:"pid"`
	Start    string     `json:"start,omitempty"` // process start identity of PID
	Command  []string   `json:"command"`
	Dir      string     `json:"cwd"`
	Priority string     `json:"priority"`
	Lead     string     `json:"lead,omitempty"` // the verified Leader run of a high-priority entry
	Queued   time.Time  `json:"queued"`
	Acquired *time.Time `json:"acquired,omitempty"`
}

// Holder is a held place. Alive is false when the process that took it has
// exited and descendants that inherited the lock still hold it; a holder
// whose record could not be read has only Slot.
type Holder struct {
	Slot  int  `json:"slot"`
	Alive bool `json:"alive"`
	Entry
}

// Status is one slot as `loomd slot list` and GET /api/slots show it.
// Waiting is in admission order.
type Status struct {
	Name    string   `json:"name"`
	Max     int      `json:"max"`
	Holders []Holder `json:"holders"`
	Waiting []Entry  `json:"waiting"`
}

// List reads every configured slot. It changes nothing: dead tickets are
// skipped here and removed by the waiters.
func List() ([]Status, error) {
	cfg, err := Config()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(cfg))
	for name := range cfg {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Status, 0, len(names))
	for _, name := range names {
		dir, err := slotDir(name)
		if err != nil {
			return nil, err
		}
		st := Status{Name: name, Max: cfg[name], Holders: []Holder{}, Waiting: []Entry{}}
		places, err := placeFiles(dir)
		if err != nil {
			return nil, err
		}
		for _, i := range places {
			busy, err := locked(placePath(dir, i))
			if err != nil {
				return nil, err
			}
			if !busy {
				continue
			}
			h := Holder{Slot: i}
			if e, ok := readEntry(placePath(dir, i) + ".json"); ok && e.Acquired != nil {
				h.Entry, h.Alive = e, alive(e)
			}
			st.Holders = append(st.Holders, h)
		}
		tickets, err := liveTickets(filepath.Join(dir, "queue"))
		if err != nil {
			return nil, err
		}
		for _, t := range tickets {
			if e, ok := readEntry(t); ok {
				st.Waiting = append(st.Waiting, e)
			}
		}
		out = append(out, st)
	}
	return out, nil
}

func placePath(dir string, i int) string { return filepath.Join(dir, "slot."+strconv.Itoa(i)) }

// placeFiles lists the place indexes that exist on disk, including ones a
// larger earlier max created.
func placeFiles(dir string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), "slot.")
		if !ok {
			continue
		}
		if i, err := strconv.Atoi(rest); err == nil && i >= 0 {
			out = append(out, i)
		}
	}
	sort.Ints(out)
	return out, nil
}

// liveTickets returns the tickets whose waiter still holds them, in
// admission order (the file names sort that way).
func liveTickets(queue string) ([]string, error) {
	entries, err := os.ReadDir(queue)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		path := filepath.Join(queue, e.Name())
		if busy, err := locked(path); err != nil {
			return nil, err
		} else if busy {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out, nil
}

func readEntry(path string) (Entry, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Entry{}, false
	}
	var e Entry
	if json.Unmarshal(b, &e) != nil || e.PID <= 0 {
		return Entry{}, false
	}
	return e, true
}

// alive reports that the entry's process is still the one that wrote it.
func alive(e Entry) bool { return e.Start != "" && procid.Start(e.PID) == e.Start }

// tryLock takes f's exclusive lock without waiting.
func tryLock(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// locked reports that another open file holds path's lock. The probe takes
// the lock for an instant when it is free; it never creates the file.
func locked(path string) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	ok, err := tryLock(f)
	return !ok, err
}
