package server

import (
	"os"
	"path/filepath"
	"testing"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(out, "xdg-state"))
	c := &continueEngine{settings: continueSettings{Plan: true, PlanLimit: 5}}
	c.mu.Lock()
	err := c.saveSettingsLocked()
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
}
