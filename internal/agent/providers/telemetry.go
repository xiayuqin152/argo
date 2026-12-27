package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

const maxTelemetrySeenKeys = 4096

type telemetryLog struct {
	file      jsonlFile
	usage     model.TelemetryUsage
	byModel   model.UsageByModel
	seen      map[string]bool // recent requests already counted (bounded ring)
	seenOrder []string
	seenPos   int
	skipped   map[string]bool // sessions whose requests arrived before evidence of ownership
}

func (t *telemetryLog) markSeen(key string) bool {
	if t.seen == nil {
		t.seen = make(map[string]bool, 64)
	}
	if t.seen[key] {
		return false
	}
	if len(t.seenOrder) < maxTelemetrySeenKeys {
		t.seenOrder = append(t.seenOrder, key)
	} else {
		evicted := t.seenOrder[t.seenPos]
		delete(t.seen, evicted)
		t.seenOrder[t.seenPos] = key
		t.seenPos = (t.seenPos + 1) % maxTelemetrySeenKeys
	}
	t.seen[key] = true
	return true
}

// telemetryKey identifies one request attempt: an exporter that retries a
// delivery writes the same event again.
func telemetryKey(r model.RequestUsage) string {
	if r.RequestID != "" {
		return fmt.Sprintf("%s|%v|%d", r.RequestID, r.Failed, r.Attempt)
	}
	return fmt.Sprintf("%s|%s|%s|%v|%d", r.At.Format(time.RFC3339Nano), r.Session, r.Model, r.Failed, r.Attempt)
}

// runSessions are the native sessions the run owns: the one it launched with,
// the one it is on and every one its own hooks reported. A nested Claude a
// tool call starts inherits the exporter settings but is none of these.
func (st *runState) runSessions(m model.Manifest) map[string]bool {
	own := map[string]bool{m.RootSessionID: true, BindExplicit(m).SessionID: true}
	for sid := range st.hooks.ownSessions {
		own[sid] = true
	}
	return own
}

// loadTelemetry returns false when Refresh must leave a replaced log to Load.
func (st *runState) loadTelemetry(m model.Manifest, s *model.Snapshot) bool {
	dir, err := store.Dir(m.ID)
	if err != nil {
		s.Warnings = append(s.Warnings, err.Error())
		return true
	}
	t := &st.telemetry
	path := filepath.Join(dir, "otel.jsonl")
	info, statErr := os.Stat(path)
	if os.IsNotExist(statErr) {
		*t = telemetryLog{}
		return true
	}
	if prev := t.file.identity; statErr == nil && prev != nil {
		rewritten := info.Size() == prev.Size() && !info.ModTime().Equal(prev.ModTime())
		if rewritten || info.Size() < t.file.offset || !os.SameFile(prev, info) {
			if st.keep {
				return false
			}
			*t = telemetryLog{}
		}
	}
	defer func() {
		if t.usage.Requests > 0 {
			// Exported counters and their attribution replace native telemetry
			// together. Published snapshots never share mutable accumulators.
			usage := t.usage
			s.Agents[0].Usage.Telemetry = &usage
			s.Agents[0].Usage.ByModel = slices.Clone(t.byModel)
		}
	}()
	if statErr != nil {
		s.Warnings = append(s.Warnings, fmt.Sprintf("OTel 用量：%v", statErr))
		return true
	}
	unchanged := t.file.identity != nil && info.Size() == t.file.offset
	var own map[string]bool
	if !unchanged || len(t.skipped) != 0 {
		own = st.runSessions(m)
	}
	for sid := range own {
		if t.skipped[sid] {
			// Only replay OTel when a previously skipped session becomes ours.
			// File order decides request deduplication and model order.
			*t = telemetryLog{}
			unchanged = false
			break
		}
	}
	if unchanged {
		if err := t.file.err(); err != nil {
			s.Warnings = append(s.Warnings, fmt.Sprintf("OTel 用量：%v", err))
		}
		return true
	}
	t.file.path = path
	err = t.file.readRecords(nil, func(b []byte) error {
		var request model.RequestUsage
		if err := json.Unmarshal(b, &request); err != nil {
			return err
		}
		if request.Session != "" && !own[request.Session] {
			if t.skipped == nil {
				t.skipped = map[string]bool{}
			}
			t.skipped[request.Session] = true
			return nil
		}
		if t.markSeen(telemetryKey(request)) {
			t.usage.Observe(request)
			t.byModel.Add(model.ModelTokens{Model: request.Model, Input: request.InputTokens, Output: request.OutputTokens,
				CacheRead: request.CacheReadTokens, CacheWrite: request.CacheCreationTokens})
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		s.Warnings = append(s.Warnings, fmt.Sprintf("OTel 用量：%v", err))
	}
	return true
}
