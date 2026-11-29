package automation

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"loom/internal/paths"
	"loom/internal/statefile"
)

type reviewRecord struct {
	LastStop time.Time `json:"lastStop"`
	Revision string    `json:"revision"`
	Rounds   int       `json:"rounds"`
}

type failureRecord struct {
	Occurrences []string `json:"occurrences"`
	Notified    bool     `json:"notified"`
}

type savedState struct {
	Version  int                      `json:"version"`
	Reviews  map[string]reviewRecord  `json:"reviews"`
	Failures map[string]failureRecord `json:"failures"`
	Notices  []Notice                 `json:"notices"`
	Handoffs map[string]handoff       `json:"handoffs,omitempty"`
}

func (d savedState) clone() savedState {
	return savedState{Version: d.Version, Reviews: maps.Clone(d.Reviews), Failures: maps.Clone(d.Failures), Notices: slices.Clone(d.Notices), Handoffs: maps.Clone(d.Handoffs)}
}

func (o *Options) paths() error {
	if o.ConfigFile == "" {
		dir, err := paths.ConfigDir()
		if err != nil {
			return err
		}
		o.ConfigFile = filepath.Join(dir, "automation.json")
	}
	if o.StateFile == "" {
		dir, err := paths.StateDir()
		if err != nil {
			return err
		}
		o.StateFile = filepath.Join(dir, "automation.json")
	}
	return nil
}

// The two automation files (D68). A2 wrote both without a version field.
// Version 2 (FT126-03): the config gains reviewHandoff (absent = the new
// switch's off), the state's notices gain a level.
var (
	configKind = statefile.Register(statefile.Kind{
		Text: statefile.NoText,
		Name: "automation", Class: "automation", Label: "自动化开关",
		Root: statefile.ConfigRoot, Glob: "automation.json", Current: 2, Legacy: 1,
		Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}, {From: 1, Up: statefile.SameShape}},
	})
	stateKind = statefile.Register(statefile.Kind{
		Text: statefile.UserText,
		Name: "automation-state", Class: "automation", Label: "自动化记录（审阅轮次与失败反馈预算）",
		Root: statefile.StateRoot, Glob: "automation.json", Current: 2, Legacy: 1,
		Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}, {From: 1, Up: noticeLevels}},
	})
)

// noticeLevels is the 1→2 step: before levels every notice was an error.
func noticeLevels(doc []byte) ([]byte, error) {
	var d map[string]json.RawMessage
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil, err
	}
	var notices []map[string]json.RawMessage
	if raw, ok := d["notices"]; ok {
		if err := json.Unmarshal(raw, &notices); err != nil {
			return nil, err
		}
	}
	for _, n := range notices {
		if _, ok := n["level"]; !ok {
			n["level"] = json.RawMessage(`"` + LevelError + `"`)
		}
	}
	if notices != nil {
		raw, err := json.Marshal(notices)
		if err != nil {
			return nil, err
		}
		d["notices"] = raw
	}
	return json.Marshal(d)
}

// settingsFile is the on-disk form of Settings.
type settingsFile struct {
	Version int `json:"version"`
	Settings
}

// readJSON decodes path into out. found is false when there is nothing to
// read; lost is set when a file existed but could not be used (set aside,
// or read-only without content), which the warning reports.
func readJSON(k *statefile.Kind, path string, out any) (found, lost bool, err error) {
	doc, err := k.Load(path)
	if err != nil || doc.Data == nil {
		return false, doc.Warning != nil, err
	}
	if doc.Data[0] != '{' {
		err = fmt.Errorf("需要 JSON 对象")
	} else {
		err = json.Unmarshal(doc.Data, out)
	}
	if err != nil {
		_, err = k.Reject(path, doc, err)
		return false, true, err
	}
	return true, false, nil
}

// saveLocked publishes in-memory state only after the atomic write succeeds.
func (s *Service) saveLocked(next savedState) error {
	next.Version = stateKind.Current
	if err := stateKind.Write(s.opts.StateFile, next); err != nil {
		return err
	}
	s.doc = next
	return nil
}

func key(parts ...string) string {
	b, _ := json.Marshal(parts)
	return string(b)
}
