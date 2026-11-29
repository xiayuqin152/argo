package providers

import (
	"os"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestRunProcessAlive(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: t.TempDir(), Profile: model.Profile{Name: "x", Engine: "claude", Command: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if RunProcessAlive(m.ID) {
		t.Fatal("alive without runtime.json")
	}
	self := model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Started: time.Now()}
	if self.ProcessStart == "" {
		t.Skip("no /proc here")
	}
	store.Write(m.ID, "runtime.json", self)
	if !RunProcessAlive(m.ID) {
		t.Fatal("this process is not alive")
	}
	m.LaunchID = "restored"
	if err := store.Write(m.ID, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	if !RunProcessAlive(m.ID) {
		t.Fatal("the previous launch's living wrapper still owns this run")
	}
	self.LaunchID = m.LaunchID
	store.Write(m.ID, "runtime.json", self)
	if !RunProcessAlive(m.ID) {
		t.Fatal("the current launch's process is not alive")
	}
	reused := self
	reused.ProcessStart = "1" // another process now has that pid
	store.Write(m.ID, "runtime.json", reused)
	if RunProcessAlive(m.ID) {
		t.Fatal("a reused pid counts as alive")
	}
	exited := self
	now := time.Now()
	exited.Exited = &now
	store.Write(m.ID, "runtime.json", exited)
	if RunProcessAlive(m.ID) {
		t.Fatal("an exited run counts as alive")
	}
}
