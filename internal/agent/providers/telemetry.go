package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

type telemetryLog struct {
	file  jsonlFile
	usage model.TelemetryUsage
	seen  map[string]bool // requests already counted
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

func (st *runState) loadTelemetry(m model.Manifest, s *model.Snapshot) {
	dir, err := store.Dir(m.ID)
	if err != nil {
		s.Warnings = append(s.Warnings, err.Error())
		return
	}
	t := &st.telemetry
	path := filepath.Join(dir, "otel.jsonl")
	t.file.path = path
	info, statErr := os.Stat(path)
	if statErr != nil {
		if !os.IsNotExist(statErr) {
			s.Warnings = append(s.Warnings, fmt.Sprintf("OTel 用量：%v", statErr))
		}
		if t.usage.Requests > 0 {
			usage := t.usage // snapshots never share the mutable accumulator
			s.Agents[0].Usage.Telemetry = &usage
		}
		return
	}
	if t.file.identity != nil && info.Size() == t.file.offset && os.SameFile(t.file.identity, info) {
		if err := t.file.err(); err != nil {
			s.Warnings = append(s.Warnings, fmt.Sprintf("OTel 用量：%v", err))
		}
		if t.usage.Requests > 0 {
			usage := t.usage // snapshots never share the mutable accumulator
			s.Agents[0].Usage.Telemetry = &usage
		}
		return
	}
	if t.seen == nil {
		t.seen = map[string]bool{}
	}
	own := st.runSessions(m)
	err = t.file.readRecords(nil, func(b []byte) error {
		var request model.RequestUsage
		if err := json.Unmarshal(b, &request); err != nil {
			return err
		}
		if request.Session != "" && !own[request.Session] {
			return nil
		}
		if key := telemetryKey(request); !t.seen[key] {
			t.seen[key] = true
			t.usage.Observe(request)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		s.Warnings = append(s.Warnings, fmt.Sprintf("OTel 用量：%v", err))
	}
	if t.usage.Requests > 0 {
		usage := t.usage // snapshots never share the mutable accumulator
		s.Agents[0].Usage.Telemetry = &usage
	}
}
