package digest

import (
	"encoding/json"
	"fmt"
	"time"

	"loom/internal/statefile"
)

const (
	configVersion = 1
	stateVersion  = 1
	// DefaultTime is the default local send time.
	DefaultTime = "19:00"
)

// Config is the user's scheduled review settings. New configs are disabled.
type Config struct {
	Version         int      `json:"version"`
	Enabled         bool     `json:"enabled"`
	Time            string   `json:"time"`
	Targets         []string `json:"targets"`
	OnlyWhenContent bool     `json:"onlyWhenContent"`
	// Days (FT148-04) is when the scheduled review goes out: "" every day,
	// DaysWeekdays Monday to Friday of the review's zone.
	Days string `json:"days,omitempty"`
	// Branches (FT24-02) is the user's integration branch per repository
	// (git common dir) for the 合入 section; others use the default branch.
	Branches map[string]string `json:"branches,omitempty"`
}

// DaysWeekdays sends the scheduled review on working days only.
const DaysWeekdays = "weekdays"

func defaultConfig() Config {
	return Config{Version: configVersion, Time: DefaultTime, Targets: []string{}, OnlyWhenContent: true}
}

// DeliveryState is one target's most recent scheduled or manual send. It is
// persisted so the settings page can show a failure after a restart.
type DeliveryState struct {
	Target string    `json:"target"`
	Name   string    `json:"name,omitempty"`
	OK     bool      `json:"ok"`
	Status int       `json:"status,omitempty"`
	Code   int       `json:"code,omitempty"`
	Error  string    `json:"error,omitempty"`
	At     time.Time `json:"at"`
}

// ScheduleState is durable scheduler state. LastSentPlan is the exact plan
// instant, so a restart in the same minute never sends twice. Missed lists
// plans skipped because loomd was not running; they stay until a digest that
// mentions them is delivered.
type ScheduleState struct {
	Version      int             `json:"version"`
	NextPlan     *time.Time      `json:"nextPlan,omitempty"`
	LastSentPlan *time.Time      `json:"lastSentPlan,omitempty"`
	LastSentAt   *time.Time      `json:"lastSentAt,omitempty"`
	LastOK       bool            `json:"lastOk"`
	LastError    string          `json:"lastError,omitempty"`
	LastSkipped  string          `json:"lastSkipped,omitempty"` // empty
	LastResults  []DeliveryState `json:"lastResults,omitempty"`
	Missed       []time.Time     `json:"missed,omitempty"`
}

func defaultState() ScheduleState {
	return ScheduleState{Version: stateVersion}
}

// Settings is GET/PUT /api/digest/settings.
type Settings struct {
	Enabled         bool            `json:"enabled"`
	Time            string          `json:"time"`
	Targets         []string        `json:"targets"`
	OnlyWhenContent bool            `json:"onlyWhenContent"`
	Days            string          `json:"days"`
	Timezone        string          `json:"timezone"`
	NextPlan        *time.Time      `json:"nextPlan,omitempty"`
	LastSentPlan    *time.Time      `json:"lastSentPlan,omitempty"`
	LastSentAt      *time.Time      `json:"lastSentAt,omitempty"`
	LastOK          bool            `json:"lastOk"`
	LastError       string          `json:"lastError,omitempty"`
	LastSkipped     string          `json:"lastSkipped,omitempty"`
	LastResults     []DeliveryState `json:"lastResults,omitempty"`
	Missed          []time.Time     `json:"missed,omitempty"`
}

// The two digest files (D68). Version 0 is a file without the field.
var (
	configKind = statefile.Register(statefile.Kind{
		Text: statefile.NoText,
		Name: "digest", Class: "digest", Label: "每日回顾设置",
		Root: statefile.ConfigRoot, Glob: "digest.json", Current: configVersion, Legacy: 1,
		Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}},
	})
	stateKind = statefile.Register(statefile.Kind{
		Text: statefile.NoText,
		Name: "digest-schedule", Class: "digest", Label: "每日回顾调度状态",
		Root: statefile.StateRoot, Glob: "digest-schedule.json", Current: stateVersion, Legacy: 1,
		Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}},
	})
)

// readJSON decodes path into target, which holds the defaults. A file that
// is set aside or cannot be interpreted leaves the defaults.
func readJSON(k *statefile.Kind, path string, target any) error {
	doc, err := k.Load(path)
	if err != nil || doc.Data == nil {
		return err
	}
	if doc.Data[0] != '{' {
		err = fmt.Errorf("需要 JSON 对象")
	} else {
		err = json.Unmarshal(doc.Data, target)
	}
	if err != nil {
		_, err = k.Reject(path, doc, err)
	}
	return err
}

func readConfig(path string) (Config, error) {
	c := defaultConfig()
	if err := readJSON(configKind, path, &c); err != nil {
		return Config{}, err
	}
	c.Version = configVersion
	if c.Time == "" {
		c.Time = DefaultTime
	}
	if c.Targets == nil {
		c.Targets = []string{}
	}
	return c, nil
}

func readState(path string) (ScheduleState, error) {
	s := defaultState()
	if err := readJSON(stateKind, path, &s); err != nil {
		return ScheduleState{}, err
	}
	s.Version = stateVersion
	return s, nil
}
