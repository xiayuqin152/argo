package digest

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile/statefiletest"
)

func TestA2DigestReadBack(t *testing.T) {
	dir := t.TempDir()
	cfgPath, statePath := filepath.Join(dir, "digest.json"), filepath.Join(dir, "digest-schedule.json")
	rawCfg := statefiletest.Install(t, "config/digest.json", cfgPath)
	rawState := statefiletest.Install(t, "state/digest-schedule.json", statePath)
	var wantCfg Config
	var wantState ScheduleState
	if json.Unmarshal(rawCfg, &wantCfg) != nil || json.Unmarshal(rawState, &wantState) != nil {
		t.Fatal("sample")
	}
	now := at(t, "2026-11-02T18:00:00+08:00")
	svc, err := New(Options{ConfigFile: cfgPath, StateFile: statePath, Now: func() time.Time { return now }, Loc: loc(t), TickInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	s := svc.Settings()
	if s.Enabled != wantCfg.Enabled || s.Time != wantCfg.Time || strings.Join(s.Targets, ",") != strings.Join(wantCfg.Targets, ",") || s.OnlyWhenContent != wantCfg.OnlyWhenContent {
		t.Fatalf("settings %+v, want %+v", s, wantCfg)
	}
	if (s.NextPlan == nil) != (wantState.NextPlan == nil) || (s.NextPlan != nil && !s.NextPlan.Equal(*wantState.NextPlan)) {
		t.Fatalf("next plan %v, want %v", s.NextPlan, wantState.NextPlan)
	}
	if !bytes.Equal(statefiletest.Read(t, cfgPath), rawCfg) {
		t.Fatal("current config rewritten at startup")
	}
	if _, err := svc.Save(Config{Enabled: false, Time: "20:00", Targets: []string{"t1"}}); err != nil {
		t.Fatal(err)
	}
}

func TestUnversionedDigestConfigKeepsItsContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "digest.json")
	statefiletest.Write(t, path, []byte(`{"enabled":true,"time":"08:15","targets":["t9"]}`))
	c, err := readConfig(path)
	if err != nil || !c.Enabled || c.Time != "08:15" || len(c.Targets) != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 1`) || len(statefiletest.Siblings(t, path, ".pre-v1-")) != 1 {
		t.Fatalf("not upgraded with a backup: %s", statefiletest.Read(t, path))
	}
}
