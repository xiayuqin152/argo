package browser

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/auth"
	"loom/internal/redact"
)

const (
	evidenceSnapshotLines = 120
	evidenceObserveLines  = 20
	evidenceObserveBytes  = 24 << 10
	evidenceSnapshotBytes = 48 << 10
	evidenceStringBytes   = 4 << 10
)

// serveEvidence composes the existing read-only page operations for the user
// working in Argo's web page. It deliberately has no Agent/bearer-token form:
// page ownership is evaluated with the same user caller as the native toolbar.
func (h *Hub) serveEvidence(w http.ResponseWriter, r *http.Request) {
	if !auth.BrowserSession(r) {
		writeFault(w, fault(403, "forbidden", "只有网页里的用户可以读取排障证据"))
		return
	}
	ws, ok := h.requestScope(w, r)
	if !ok {
		return
	}
	var req struct {
		Tab string `json:"tab"`
	}
	if err := body(r, &req); err != nil {
		writeFault(w, err)
		return
	}
	tab := strings.TrimSpace(req.Tab)
	if tab == "" {
		h.mu.Lock()
		tab = h.state.Active[ws]
		h.mu.Unlock()
	}
	id, valid := NormalizeTab(tab)
	if !valid {
		writeFault(w, usage("标签 id 应形如 t1"))
		return
	}
	caller := Caller{WS: ws, User: true}
	read := func(op string, args map[string]any) (any, error) {
		raw, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		return h.Do(r.Context(), caller, Params{Op: op, Tab: id, Args: raw})
	}
	snapshot, err := read("snapshot", map[string]any{"viewport": true, "max": float64(evidenceSnapshotLines)})
	if err != nil {
		writeFault(w, err)
		return
	}
	console, err := read("console", map[string]any{"errors": true, "limit": float64(evidenceObserveLines)})
	if err != nil {
		writeFault(w, err)
		return
	}
	network, err := read("network", map[string]any{"failed": true, "limit": float64(evidenceObserveLines)})
	if err != nil {
		writeFault(w, err)
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{
		"tab": id, "capturedAt": h.now().UTC().Format(time.RFC3339Nano),
		"snapshot": scrubSnapshot(snapshot),
		"console":  scrubObservations(console),
		"network":  scrubObservations(network),
	})
}

// scrubText applies the shared server rules before any byte limit. Native
// browser redaction remains in place too; neither pass is a substitute for the
// page-side redaction that runs before preview and delivery.
func scrubText(s string, max int) string {
	s = redact.Text(s)
	if len(s) <= max {
		return s
	}
	const mark = "…[截断]"
	cut := max - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}

func scrubValue(v any, max int) any {
	switch x := v.(type) {
	case string:
		return scrubText(x, max)
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = scrubValue(x[i], max)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, value := range x {
			out[k] = scrubValue(value, max)
		}
		return out
	default:
		return v
	}
}

func scrubSnapshot(v any) any {
	raw, _ := v.(map[string]any)
	if raw == nil {
		return scrubValue(v, evidenceStringBytes)
	}
	m := make(map[string]any, len(raw))
	for k, value := range raw {
		if k == "snapshot" {
			if text, ok := value.(string); ok {
				m[k] = scrubText(text, evidenceSnapshotBytes)
				continue
			}
		}
		m[k] = scrubValue(value, evidenceStringBytes)
	}
	return m
}

// scrubObservations keeps the newest whole entries within the byte budget.
// The native buffer already caps each string; scrubValue repeats that bound at
// this HTTP trust boundary. A single over-budget entry is still returned with
// its bounded strings rather than silently disappearing.
func scrubObservations(v any) any {
	m, _ := scrubValue(v, evidenceStringBytes).(map[string]any)
	if m == nil {
		return m
	}
	entries, _ := m["entries"].([]any)
	if len(entries) == 0 {
		return m
	}
	kept := make([]any, 0, len(entries))
	used := 0
	for i := len(entries) - 1; i >= 0; i-- {
		encoded, _ := json.Marshal(entries[i])
		if len(kept) > 0 && used+len(encoded) > evidenceObserveBytes {
			break
		}
		kept = append(kept, entries[i])
		used += len(encoded)
		if used >= evidenceObserveBytes {
			break
		}
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	m["entries"] = kept
	if len(kept) < len(entries) {
		m["evidenceTruncated"] = true
	}
	return m
}
