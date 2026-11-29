package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// Each run gets its own launch's record, in order; a record of another
// launch (or none) is the zero Runtime.
func TestReadLaunchRuntimes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	var runs []model.Manifest
	for i := 0; i < 20; i++ {
		m := model.Manifest{Version: 1, ID: fmt.Sprintf("run-%02d", i), LaunchID: fmt.Sprint("L", i), Created: time.Now()}
		if err := Create(m); err != nil {
			t.Fatal(err)
		}
		launch := m.LaunchID
		if i%5 == 4 {
			launch = "other"
		}
		if i%7 != 6 {
			Write(m.ID, "runtime.json", model.Runtime{LaunchID: launch, PID: 1000 + i})
		}
		runs = append(runs, m)
	}
	got := ReadLaunchRuntimes(runs)
	for i, rt := range got {
		want := 1000 + i
		if i%5 == 4 || i%7 == 6 {
			want = 0
		}
		if rt.PID != want {
			t.Errorf("run %d: pid %d, want %d", i, rt.PID, want)
		}
	}
	if len(ReadLaunchRuntimes(nil)) != 0 {
		t.Fatal("empty input")
	}
}

// serve's note follows one launch: a relaunch starts from an empty note, and
// a note about another launch is not read as the current one's.
func TestEndNoteBelongsToOneLaunch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	m := model.Manifest{Version: 1, ID: "noted", LaunchID: "L1", Created: time.Now()}
	if err := Create(m); err != nil {
		t.Fatal(err)
	}
	if n, err := ReadEndNote(m); err != nil || n != (model.EndNote{}) {
		t.Fatalf("no note: %+v %v", n, err)
	}
	if err := UpdateEndNote(m.ID, "L1", func(n *model.EndNote) { n.Dismissed = true }); err != nil {
		t.Fatal(err)
	}
	if n, _ := ReadEndNote(m); !n.Dismissed || n.LaunchID != "L1" {
		t.Fatalf("note: %+v", n)
	}
	m.LaunchID = "L2"
	if n, _ := ReadEndNote(m); n.Dismissed {
		t.Fatalf("an earlier launch's note read for the next launch: %+v", n)
	}
	at := time.Now().UTC()
	UpdateEndNote(m.ID, "L2", func(n *model.EndNote) { n.LostAt = &at })
	if n, _ := ReadEndNote(m); n.Dismissed || n.LostAt == nil {
		t.Fatalf("the next launch's note kept the earlier dismissal: %+v", n)
	}
}
