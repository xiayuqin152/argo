package digest

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	now := at(t, "2026-11-02T18:00:00+08:00")
	cfg, st := filepath.Join(out, "config", "digest.json"), filepath.Join(out, "state", "digest-schedule.json")
	os.MkdirAll(filepath.Dir(cfg), 0700)
	os.MkdirAll(filepath.Dir(st), 0700)
	svc, err := New(Options{ConfigFile: cfg, StateFile: st, Now: func() time.Time { return now }, Loc: loc(t), TickInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Save(Config{Enabled: true, Time: "19:30", Targets: []string{"t1"}, OnlyWhenContent: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st); err != nil {
		if err := writeFileJSON(st, svc.state); err != nil {
			t.Fatal(err)
		}
	}
}
