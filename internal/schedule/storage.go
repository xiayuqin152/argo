package schedule

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"loom/internal/statefile"
)

// stateVersion 2 stores every item's notify level explicitly (FT55-02).
const stateVersion = 2

type savedState struct {
	Version int                  `json:"version"`
	Items   []Item               `json:"items"`
	Runs    []Run                `json:"runs"`
	Cursors map[string]time.Time `json:"cursors"`
	Notices []Notice             `json:"notices"`
}

func newState() savedState {
	return savedState{Version: stateVersion, Items: []Item{}, Runs: []Run{}, Cursors: map[string]time.Time{}, Notices: []Notice{}}
}

func (d savedState) clone() savedState {
	return savedState{
		Version: d.Version,
		Items:   slices.Clone(d.Items),
		Runs:    slices.Clone(d.Runs),
		Cursors: maps.Clone(d.Cursors),
		Notices: slices.Clone(d.Notices),
	}
}

// stateKind is scheduled_tasks.json (D68). The framework backs a version 1
// file up as <file>.pre-v2-<time> before the step runs, and a rollback puts
// that copy back.
var stateKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText,
	Name: "scheduled", Class: "scheduled", Label: "定时任务记录",
	Root: statefile.StateRoot, Glob: "scheduled_tasks.json", Current: stateVersion, Legacy: 1,
	Steps: []statefile.Step{{From: 1, Up: upgradeNotify}},
})

// upgradeNotify is step 1→2: an item saved before the notify level existed
// notified every round, so an empty level becomes NotifyAlways. Members this
// build does not know are kept.
func upgradeNotify(doc []byte) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(doc, &top); err != nil {
		return nil, err
	}
	var items []map[string]json.RawMessage
	if raw, ok := top["items"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
	}
	always, _ := json.Marshal(NotifyAlways)
	for _, item := range items {
		var level string
		if raw, ok := item["notify"]; ok {
			if err := json.Unmarshal(raw, &level); err != nil {
				return nil, err
			}
		}
		if level == "" {
			item["notify"] = always
		}
	}
	if items != nil {
		raw, err := json.Marshal(items)
		if err != nil {
			return nil, err
		}
		top["items"] = raw
	}
	return json.Marshal(top)
}

// loadState reads the ledger. found is false when there is nothing to
// continue from: no file, or one that was set aside (Warning says where).
// readOnly is why the file must not be replaced (a newer build wrote it, or
// its upgrade could not be backed up); "" when it is writable.
func loadState(path string) (d savedState, found bool, readOnly string, err error) {
	doc, err := stateKind.Load(path)
	if err != nil {
		return newState(), false, "", err
	}
	if doc.ReadOnly {
		readOnly = "定时任务记录只读"
		if doc.Warning != nil {
			readOnly = doc.Warning.Message
		}
	}
	if doc.Data == nil {
		return newState(), false, readOnly, nil
	}
	if doc.Data[0] != '{' {
		err = fmt.Errorf("需要 JSON 对象")
	} else {
		err = json.Unmarshal(doc.Data, &d)
	}
	if err != nil {
		_, err = stateKind.Reject(path, doc, err)
		return newState(), false, readOnly, err
	}
	return d, true, readOnly, nil
}

func (s *Service) saveLocked(next savedState) error {
	s.saveTries++
	next.Runs = trimRuns(next.Runs)
	next.Notices = trimNotices(next.Notices)
	next.Version = stateVersion
	if err := stateKind.Write(s.opts.StateFile, next); err != nil {
		return err
	}
	s.doc = next
	s.targetDirty = false
	return nil
}

// trimRuns keeps the newest 1000 rounds by dropping the oldest finished
// ones. A running round is never dropped (BG483-01): its result and the
// item's concurrency slot are settled against this record when it ends.
func trimRuns(runs []Run) []Run {
	const maxRuns = 1000
	drop := len(runs) - maxRuns
	if drop <= 0 {
		return runs
	}
	// A new slice: runs may share its array with the saved document, which a
	// failed write must leave as it was.
	kept := make([]Run, 0, maxRuns)
	for _, r := range runs {
		if drop > 0 && r.Status != RunRunning {
			drop--
			continue
		}
		kept = append(kept, r)
	}
	return kept
}

func trimNotices(notices []Notice) []Notice {
	const maxNotices = 50
	if len(notices) > maxNotices {
		return notices[len(notices)-maxNotices:]
	}
	return notices
}
