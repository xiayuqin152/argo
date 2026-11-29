// Package health is the daemon's one list of things the user relies on but
// no longer gets (FT16-01): the startup recoveries (a quarantined state file)
// and the runtime failures of background guarantees — a notification target
// that keeps failing, an automatic checkpoint that failed, a daily review
// that was not delivered, a TPS calibration source that cannot be read.
//
// Each feature reports through the same Source contract and owns its state:
// the board never stores a runtime failure, it asks the sources, so a
// recovered source drops its warning without a separate "clear" call. A
// source calls Changed after recording a result; the board recomputes and
// pushes the new list only when it differs. Warnings are shown in the status
// bar's ⚠ N, never as a toast or a notification: the channel that broke may
// be the one that would carry the report.
package health

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"sync"
)

// KindRuntime marks a warning a running feature reported; startup warnings
// have no kind and are toasted once per tab session (OR-012), runtime ones
// never are.
const KindRuntime = "runtime"

// Warning is one entry of GET /api/health warnings[] and of the page push.
type Warning struct {
	Component string `json:"component"`
	// Key identifies the warning inside its component (a target id, a
	// workspace id); POST /api/health/retry names it.
	Key     string `json:"key,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Message string `json:"message"`
	// Reason and Backup are the startup recovery's cause and preserved file.
	Reason string `json:"reason,omitempty"`
	Backup string `json:"backup,omitempty"`
	// Retry says what 「重试」 does; empty means the warning has no retry.
	Retry string `json:"retry,omitempty"`
	// Settings is the settings category that fixes it (「去设置」).
	Settings string `json:"settings,omitempty"`
}

// Source is one feature's runtime warnings. HealthWarnings returns the
// current failures (Component is filled in by the board). RetryHealth redoes
// the failed operation for key once and records its result like any other
// attempt; it returns ErrResolved when key has no current warning.
type Source interface {
	HealthWarnings() []Warning
	RetryHealth(key string) error
}

// ErrResolved: the warning a retry names is gone (it recovered, or its
// target was removed) between showing it and clicking 「重试」.
var ErrResolved = errors.New("这条警告已经恢复或已不存在")

// ErrUnknown: no source is registered for the component.
var ErrUnknown = errors.New("没有这类健康警告")

// Board aggregates the base warnings (the server's startup and state-file
// recoveries) and the registered runtime sources.
type Board struct {
	// changeMu serializes Changed so two sources reporting at once cannot
	// push an older list after a newer one. Sources call Changed outside
	// their own locks.
	changeMu sync.Mutex
	mu       sync.Mutex
	base     func() []Warning
	sources  map[string]Source
	order    []string
	last     []Warning
	seq      int64
	push     func(frame []byte)
}

func New() *Board { return &Board{sources: map[string]Source{}} }

// SetBase sets the warnings listed before the runtime ones: the server's
// startup recoveries, state-file recoveries and unreadable runs. They are
// read on every List; nil lists none.
func (b *Board) SetBase(fn func() []Warning) {
	b.mu.Lock()
	b.base = fn
	b.mu.Unlock()
}

// Add registers a source under its component name.
func (b *Board) Add(component string, src Source) {
	b.mu.Lock()
	if _, ok := b.sources[component]; !ok {
		b.order = append(b.order, component)
	}
	b.sources[component] = src
	b.mu.Unlock()
}

// OnPush sets where a changed list goes (the page sockets). It is called
// outside the board's lock.
func (b *Board) OnPush(fn func(frame []byte)) {
	b.mu.Lock()
	b.push = fn
	b.mu.Unlock()
}

// List is the current base + runtime warnings.
func (b *Board) List() []Warning {
	b.mu.Lock()
	base := b.base
	order := append([]string{}, b.order...)
	sources := make([]Source, len(order))
	for i, c := range order {
		sources[i] = b.sources[c]
	}
	b.mu.Unlock()
	out := []Warning{}
	if base != nil {
		out = append(out, base()...)
	}
	for i, src := range sources {
		ws := src.HealthWarnings()
		sort.SliceStable(ws, func(a, c int) bool { return ws[a].Key < ws[c].Key })
		for _, w := range ws {
			w.Component, w.Kind = order[i], KindRuntime
			out = append(out, w)
		}
	}
	return out
}

// frame is the page push: seq orders frames written by concurrent Changed
// calls; a page keeps the highest seq of its current socket.
type frame struct {
	Type     string    `json:"type"` // "health"
	Seq      int64     `json:"seq"`
	Warnings []Warning `json:"warnings"`
}

// Changed is what a source calls after recording a result. Nothing is pushed
// when the list is the same as the last one.
func (b *Board) Changed() {
	b.changeMu.Lock()
	defer b.changeMu.Unlock()
	list := b.List()
	b.mu.Lock()
	if len(list) == 0 && len(b.last) == 0 || reflect.DeepEqual(list, b.last) {
		b.mu.Unlock()
		return
	}
	b.last = list
	b.seq++
	data, err := json.Marshal(frame{Type: "health", Seq: b.seq, Warnings: list})
	push := b.push
	b.mu.Unlock()
	if err == nil && push != nil {
		push(data)
	}
}

// Snapshot is the frame a newly connected page gets after hello. The seq is
// read before the list, so the list is never older than its seq; a change
// pushed while the socket opened carries a higher seq and wins on the page.
func (b *Board) Snapshot() []byte {
	b.mu.Lock()
	seq := b.seq
	b.mu.Unlock()
	data, _ := json.Marshal(frame{Type: "health", Seq: seq, Warnings: b.List()})
	return data
}

// Retry runs one source's retry and pushes the result.
func (b *Board) Retry(component, key string) error {
	b.mu.Lock()
	src := b.sources[component]
	b.mu.Unlock()
	if src == nil {
		return fmt.Errorf("%w：%s", ErrUnknown, component)
	}
	found := false
	for _, w := range src.HealthWarnings() {
		if w.Key == key {
			found = true
			break
		}
	}
	if !found {
		return ErrResolved
	}
	err := src.RetryHealth(key)
	b.Changed()
	return err
}

// Register mounts POST /api/health/retry {component, key}: 200 with the new
// list on success, 409 when the warning is already gone, 502 with the
// failure when the retry failed again.
func (b *Board) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/health/retry", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Component string `json:"component"`
			Key       string `json:"key"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || req.Component == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "需要 {component, key}（最多 4 KiB）"})
			return
		}
		err := b.Retry(req.Component, req.Key)
		status := http.StatusOK
		switch {
		case errors.Is(err, ErrUnknown):
			status = http.StatusNotFound
		case errors.Is(err, ErrResolved):
			status = http.StatusConflict
		case err != nil:
			status = http.StatusBadGateway
		}
		body := map[string]any{"ok": err == nil, "warnings": b.List()}
		if err != nil {
			body["error"] = err.Error()
		}
		writeJSON(w, status, body)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
