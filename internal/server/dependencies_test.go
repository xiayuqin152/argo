package server

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"loom/internal/vscode"
)

func TestHealthDependencyStatusChangesWithoutRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("XDG_DATA_HOME", filepath.Join(e.home, "data"))
	var h struct {
		RG            bool                              `json:"rg"`
		VSCode        bool                              `json:"vscode"`
		Installations map[string]DependencyInstallation `json:"installations"`
		Capabilities  []string                          `json:"capabilities"`
	}
	e.api(http.MethodGet, "/api/health", nil, &h)
	if h.RG || h.VSCode || slices.Contains(h.Capabilities, "gateway.install") {
		t.Fatalf("before install: %+v", h)
	}
	if h.Installations["vscode"].State != "idle" {
		t.Fatalf("missing editor must report installation state: %+v", h)
	}
	l, err := vscode.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{l.Binary(), filepath.Join(l.Install, "node"), filepath.Join(l.Install, "out", "server-main.js")} {
		if err := os.MkdirAll(filepath.Dir(f), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	e.s.RG = func() string { return "/fake/rg" }
	e.api(http.MethodGet, "/api/health", nil, &h)
	if !h.RG || !h.VSCode {
		t.Fatalf("after install: %+v", h)
	}
}
