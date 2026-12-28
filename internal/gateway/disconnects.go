package gateway

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"loom/internal/statefile"
)

// UD-08: why and for how long the Mac was offline. After a reconnect the
// Mac's hello carries its own record of the drop (lastDisconnect: the cause
// it saw, whether it slept or changed networks, how long it was away); the
// gateway adds the reason it closed the old control stream with and keeps
// the last MaxDisconnects in disconnects.json for 设置 › 网络 › 网关.
// A Mac app that sends no lastDisconnect adds nothing.

// MaxDisconnects is how many drops the log keeps.
const MaxDisconnects = 20

// maxOffline bounds a reported duration; anything longer is not a drop of
// this gateway's lifetime but a bad clock.
const maxOffline = 400 * 24 * time.Hour

// disconnectsKind is disconnects.json (D68). It was born at version 1, so
// there is no step.
var disconnectsKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "gateway-disconnects", Class: "gateway", Label: "Mac 断线记录",
	Root: statefile.ConfigRoot, Glob: "gateway/disconnects.json", Current: 1, Legacy: 1,
})

// macDisconnect is the lastDisconnect member of the Mac's hello.
type macDisconnect struct {
	At        int64  `json:"at"`        // the Mac's wall clock at the drop, unix ms; identity only
	OfflineMs int64  `json:"offlineMs"` // drop → this hello, on a Mac clock that counts sleep
	SleptMs   int64  `json:"sleptMs"`   // of that, asleep
	Reason    string `json:"reason"`    // sleep, network, or the cause
	Cause     string `json:"cause"`     // what ended the control stream on the Mac
	Detail    string `json:"detail"`    // the Mac's error text
}

// Disconnect is one entry of GET /api/gateway/disconnects.
type Disconnect struct {
	Device string `json:"device"`
	Name   string `json:"name"`
	// At is on this machine's clock (the hello minus the Mac's duration),
	// so a Mac clock that is off does not move it.
	At        time.Time `json:"at"`
	Back      time.Time `json:"back"`
	OfflineMs int64     `json:"offlineMs"`
	SleptMs   int64     `json:"sleptMs,omitempty"`
	Reason    string    `json:"reason"`
	Cause     string    `json:"cause,omitempty"`
	Detail    string    `json:"detail,omitempty"`
	// Server is how the gateway ended that device's old control stream
	// (heartbeat_timeout, client_close, …); empty when it had not noticed.
	Server string `json:"server,omitempty"`
	MacAt  int64  `json:"macAt"`
}

type disconnectFile struct {
	Version int          `json:"version"`
	Entries []Disconnect `json:"entries"`
}

// controlEnd is how the gateway ended a device's control stream.
type controlEnd struct {
	reason  string
	since   time.Time
	at      time.Time
	retired time.Time // when a newer stream replaced it; zero if it was the active one
}

// DisconnectReport is GET /api/gateway/disconnects.
type DisconnectReport struct {
	Disconnects []Disconnect `json:"disconnects"` // most recent first
	// Unreadable says why the log on disk could not be read this run (also
	// in /api/health's warnings); empty when it was.
	Unreadable string `json:"unreadable,omitempty"`
	// NotSaved: the file was left as it is, so new drops are kept in memory
	// until loomd restarts. Without it the unreadable bytes were set aside
	// and new drops start a new file.
	NotSaved bool `json:"notSaved,omitempty"`
}

// disconnects is the log: in memory, written through to path. A failed
// write is logged and repeated by the next change (the whole list is
// written each time); a newer build's file is never overwritten.
type disconnects struct {
	mu         sync.Mutex
	path       string
	logf       func(string, ...any)
	list       []Disconnect // oldest first
	readOnly   bool
	unreadable string
	ended      map[string]controlEnd // device → last control end no entry claimed yet
}

// loadDisconnects reads the log (D68). Bytes that are not the log are set
// aside (Load, Reject) and the log starts empty; a file that cannot be read
// or set aside is left alone and the log is not saved. Either way the
// reason is reported for /api/health and the settings page.
func loadDisconnects(dir string, logf func(string, ...any)) *disconnects {
	d := &disconnects{path: filepath.Join(dir, "disconnects.json"), logf: logf, ended: map[string]controlEnd{}}
	doc, err := disconnectsKind.Load(d.path)
	loaded := doc.Data != nil
	if err == nil && loaded {
		var f disconnectFile
		if uerr := json.Unmarshal(doc.Data, &f); uerr != nil {
			loaded = false
			doc.Warning, err = disconnectsKind.Reject(d.path, doc, uerr)
		} else {
			d.list = f.Entries
		}
	}
	if err != nil {
		d.readOnly, d.unreadable = true, err.Error()
		statefile.Report(statefile.Warning{Component: disconnectsKind.Name, Reason: "unreadable", Message: d.unreadable})
		logf("gateway: reading the disconnect log: %v", err)
		return d
	}
	d.readOnly = doc.ReadOnly
	if doc.Warning != nil {
		logf("gateway: %s", doc.Warning.Message)
		if !loaded {
			d.unreadable = doc.Warning.Message // set aside, too old, or a newer shape
		}
	}
	return d
}

func (d *disconnects) saveLocked() {
	if d.readOnly {
		return
	}
	if err := disconnectsKind.Write(d.path, disconnectFile{Version: disconnectsKind.Current, Entries: d.list}); err != nil {
		d.logf("gateway: saving the disconnect log: %v", err)
	}
}

var tokenRE = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)

func cleanToken(s string) string {
	if tokenRE.MatchString(s) {
		return s
	}
	if s == "" {
		return ""
	}
	return "other"
}

// cleanDetail keeps one line of at most 200 characters.
func cleanDetail(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

// add records the drop a Mac reported in the hello it sent at now. window
// is how long a control end may precede the drop and still be its cause
// (the gateway closes first when it shuts down or revokes). A malformed
// record is dropped, never an error: the hello itself stays valid.
func (d *disconnects) add(dev Device, m *macDisconnect, now time.Time, window time.Duration) {
	if m.At <= 0 || m.OfflineMs < 0 || m.OfflineMs > maxOffline.Milliseconds() || m.SleptMs < 0 {
		return
	}
	offline := time.Duration(m.OfflineMs) * time.Millisecond
	e := Disconnect{Device: dev.ID, Name: dev.Name, At: now.Add(-offline).UTC(), Back: now.UTC(), OfflineMs: m.OfflineMs,
		SleptMs: min(m.SleptMs, m.OfflineMs), Reason: cleanToken(m.Reason), Cause: cleanToken(m.Cause),
		Detail: cleanDetail(m.Detail), MacAt: m.At}
	if e.Reason == "" {
		e.Reason = "other"
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// The Mac repeats a record until a hello carrying it was answered: the
	// same drop updates its entry, keeping the server reason it already got.
	for i := range d.list {
		if d.list[i].Device == e.Device && d.list[i].MacAt == e.MacAt {
			e.Server = d.list[i].Server
			d.list = append(d.list[:i], d.list[i+1:]...)
			d.list = append(d.list, e)
			d.saveLocked()
			return
		}
	}
	// A close the gateway saw before this report belongs to this drop only
	// when the drop did not happen after that stream was replaced.
	if end, ok := d.ended[dev.ID]; ok && !end.at.Before(e.At.Add(-window)) &&
		(end.retired.IsZero() || !e.At.After(end.retired)) {
		e.Server = end.reason
		delete(d.ended, dev.ID)
	}
	d.list = append(d.list, e)
	if n := len(d.list); n > MaxDisconnects {
		d.list = append([]Disconnect(nil), d.list[n-MaxDisconnects:]...)
	}
	d.saveLocked()
}

// closed notes that the gateway ended a control stream of device that was
// up since (and retired when a newer stream replaced it, if it was). A Mac
// that noticed first may already have reconnected and reported the drop:
// the oldest unclaimed drop during the stream's life gets the reason now;
// otherwise the next report of the device takes it, if the drop falls in
// that same life (so a late close of an old stream cannot attach to a later
// drop).
func (d *disconnects) closed(device, reason string, since, retired, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	until := at
	if !retired.IsZero() {
		until = retired
	}
	var match *Disconnect
	for i := range d.list {
		e := &d.list[i]
		if e.Device == device && e.Server == "" && !e.At.Before(since) && !e.At.After(until) &&
			(match == nil || e.At.Before(match.At)) {
			match = e
		}
	}
	if match != nil {
		match.Server = reason
		d.saveLocked()
		return
	}
	// A retired stream can finish after its replacement closed. Preserve
	// the newer cause until the Mac's next report arrives.
	if prev, ok := d.ended[device]; !ok || !since.Before(prev.since) {
		d.ended[device] = controlEnd{reason: reason, since: since, at: at, retired: retired}
	}
}

// newestFirst returns a copy of the log, most recent drop first.
func (d *disconnects) newestFirst() []Disconnect { return d.report().Disconnects }

func (d *disconnects) report() DisconnectReport {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]Disconnect, len(d.list))
	for i, e := range d.list {
		out[len(d.list)-1-i] = e
	}
	return DisconnectReport{Disconnects: out, Unreadable: d.unreadable, NotSaved: d.unreadable != "" && d.readOnly}
}
