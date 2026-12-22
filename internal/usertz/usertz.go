// Package usertz owns the user's timezone (US-07): the zone in which usage
// statistics cut days, the daily review computes 「今天」 and the scheduled
// review fires. loomd may run on a host in another zone than the user (a UTC
// development machine reached from a Mac in Asia/Shanghai), so the host's
// time.Local is only the last fallback.
//
// The effective zone is, in order: the zone set explicitly in Settings, the
// zone the page last reported (`tz=<IANA>` on its usage and review reads),
// and the host zone.
package usertz

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"loom/internal/paths"
	"loom/internal/statefile"
)

// stateKind is timezone.json (D68). It was born at version 1, so there is
// no step; a build without a declaration reads version 1.
var stateKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "timezone", Class: "timezone", Label: "时区设置",
	Root: statefile.ConfigRoot, Glob: "timezone.json", Current: 1, Legacy: 1,
})

// Source says where the effective zone came from.
const (
	SourceManual = "manual" // set in Settings
	SourcePage   = "page"   // reported by the page (the Mac's zone)
	SourceHost   = "host"   // loomd's own time.Local
)

// Info is GET /api/timezone.
type Info struct {
	Timezone string `json:"timezone"` // effective IANA name
	Source   string `json:"source"`
	Manual   string `json:"manual,omitempty"`
	Observed string `json:"observed,omitempty"`
	Host     string `json:"host"`
}

type stored struct {
	Version  int    `json:"version"`
	Manual   string `json:"manual,omitempty"`
	Observed string `json:"observed,omitempty"`
}

// Zone is the process-wide user timezone.
type Zone struct {
	path string
	host string
	// hostLoc is time.Local unless the host zone name could be resolved.
	hostLoc *time.Location

	// Lock order: notifyMu -> mu (never acquire notifyMu while holding mu;
	// OnChange callbacks may read Location()/Name()/Info(), which lock mu).
	notifyMu     sync.Mutex
	notifiedName string // last effective zone name delivered to callbacks; guarded by notifyMu

	mu      sync.Mutex
	saved   stored
	name    string
	loc     *time.Location
	changed []func(name string, loc *time.Location)
}

// Open loads the saved choice from path (empty: $XDG_CONFIG_HOME/loom/
// timezone.json). A missing file means "follow the page, else the host". A
// broken one is set aside and reported (D68), never a reason not to start; a
// zone name this build cannot load is skipped (effectiveLocked) and kept.
func Open(path string) (*Zone, error) {
	if path == "" {
		dir, err := paths.ConfigDir()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(dir, "timezone.json")
	}
	z := &Zone{path: path, host: HostName(), hostLoc: time.Local}
	if loc, err := time.LoadLocation(z.host); err == nil && z.host != "Local" {
		z.hostLoc = loc
	}
	doc, err := stateKind.Load(path)
	if err != nil {
		return nil, err
	}
	if doc.Data != nil {
		if err := json.Unmarshal(doc.Data, &z.saved); err != nil {
			if _, err := stateKind.Reject(path, doc, err); err != nil {
				return nil, err
			}
			z.saved = stored{}
		}
	}
	z.name, z.loc = z.effectiveLocked()
	z.notifiedName = z.name
	return z, nil
}

// Load validates an IANA zone name. "Local" and empty names are refused: the
// whole point is to name the user's zone.
func Load(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "Local" {
		return nil, errors.New("时区需要 IANA 名称，例如 Asia/Shanghai")
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("未知时区 %q", name)
	}
	return loc, nil
}

// HostName is the IANA name of this process's time.Local: $TZ when set, else
// the /etc/localtime link target below zoneinfo/. "Local" when neither names
// a zone.
func HostName() string {
	if tz, ok := os.LookupEnv("TZ"); ok {
		tz = strings.TrimPrefix(tz, ":")
		if tz == "" {
			return "UTC" // Go's rule for an empty TZ
		}
		if _, err := time.LoadLocation(tz); err == nil {
			return tz
		}
	}
	if target, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		if i := strings.LastIndex(target, "zoneinfo/"); i >= 0 {
			name := target[i+len("zoneinfo/"):]
			if _, err := time.LoadLocation(name); err == nil {
				return name
			}
		}
	}
	return "Local"
}

// Location is the effective zone.
func (z *Zone) Location() *time.Location {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.loc
}

// Name is the effective zone's IANA name.
func (z *Zone) Name() string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.name
}

// Info is the effective zone and where it came from.
func (z *Zone) Info() Info {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.infoLocked()
}

func (z *Zone) infoLocked() Info {
	source := SourceHost
	switch {
	case z.saved.Manual != "":
		source = SourceManual
	case z.saved.Observed != "":
		source = SourcePage
	}
	return Info{Timezone: z.name, Source: source, Manual: z.saved.Manual, Observed: z.saved.Observed, Host: z.host}
}

// OnChange registers a callback run (outside the lock) whenever the effective
// zone changes.
func (z *Zone) OnChange(f func(name string, loc *time.Location)) {
	z.mu.Lock()
	z.changed = append(z.changed, f)
	z.mu.Unlock()
}

// Observe records the zone the page reported. An invalid or empty name is
// ignored (an older page sends none); a manual setting keeps precedence but
// the observation is still kept for when it is cleared.
func (z *Zone) Observe(name string) {
	name = strings.TrimSpace(name)
	if _, err := Load(name); err != nil {
		return
	}
	z.mu.Lock()
	if z.saved.Observed == name {
		z.mu.Unlock()
		return
	}
	next := z.saved
	next.Observed = name
	z.applyLocked(next) // a failed write keeps the old choice; the next read retries
}

// SetManual pins the zone ("" goes back to following the page).
func (z *Zone) SetManual(name string) (Info, error) {
	name = strings.TrimSpace(name)
	if name != "" {
		if _, err := Load(name); err != nil {
			return Info{}, err
		}
	}
	z.mu.Lock()
	next := z.saved
	next.Manual = name
	if err := z.applyLocked(next); err != nil {
		return Info{}, err
	}
	return z.Info(), nil
}

// applyLocked persists next, switches the effective zone and notifies. It is
// called with z.mu held and returns with it released.
func (z *Zone) applyLocked(next stored) error {
	next.Version = stateKind.Current // over a newer file Write refuses (read-only)
	if err := stateKind.Write(z.path, next); err != nil {
		z.mu.Unlock()
		return err
	}
	z.saved = next
	z.name, z.loc = z.effectiveLocked()
	z.mu.Unlock()
	z.notify()
	return nil
}

// notify synchronously delivers effective zone changes to OnChange callbacks in
// state order, coalescing concurrent transitions to the latest effective zone.
// Callbacks run under notifyMu with z.mu released.
func (z *Zone) notify() {
	z.notifyMu.Lock()
	defer z.notifyMu.Unlock()
	for {
		z.mu.Lock()
		name, loc := z.name, z.loc
		if name == z.notifiedName {
			z.mu.Unlock()
			return
		}
		callbacks := append([]func(string, *time.Location){}, z.changed...)
		z.mu.Unlock()
		for _, f := range callbacks {
			f(name, loc)
		}
		z.notifiedName = name
	}
}

func (z *Zone) effectiveLocked() (string, *time.Location) {
	for _, name := range []string{z.saved.Manual, z.saved.Observed} {
		if name == "" {
			continue
		}
		if loc, err := Load(name); err == nil {
			return name, loc
		}
	}
	return z.host, z.hostLoc
}

// Register mounts GET/PUT /api/timezone. GET also accepts the page's tz.
func (z *Zone) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/timezone", func(w http.ResponseWriter, r *http.Request) {
		z.Observe(r.URL.Query().Get("tz"))
		writeResponse(w, http.StatusOK, z.Info())
	})
	mux.HandleFunc("PUT /api/timezone", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Manual *string `json:"manual"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil || body.Manual == nil {
			writeResponse(w, http.StatusBadRequest, map[string]string{"error": `需要 {"manual": "<IANA 时区>"}；空字符串表示跟随本地`})
			return
		}
		info, err := z.SetManual(*body.Manual)
		if err != nil {
			writeResponse(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeResponse(w, http.StatusOK, info)
	})
}

func writeResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
