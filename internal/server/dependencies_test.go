package server

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestHealthDependencyStatusChangesWithoutRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New)
	t.Setenv("PATH", e.home)
	e.s.RG = FindRG
	if runtime.GOOS != "linux" {
		e.s.StartDependencies()
		if w := e.do(http.MethodPost, "/api/dependencies/rg/retry", nil, bearer); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("unmanaged rg retry: %d %s", w.Code, w.Body)
		}
	}
	var h struct {
		RG            bool                              `json:"rg"`
		Installations map[string]DependencyInstallation `json:"installations"`
		Capabilities  []string                          `json:"capabilities"`
	}
	e.api(http.MethodGet, "/api/health", nil, &h)
	if h.RG || slices.Contains(h.Capabilities, "gateway.install") {
		t.Fatalf("before install: %+v", h)
	}
	if _, ok := h.Installations["vscode"]; ok {
		t.Fatal("health still reports a vscode installation")
	}
	if rg := h.Installations["rg"]; rg.State != "idle" || rg.Managed != (runtime.GOOS == "linux") {
		t.Fatalf("unexpected installations: %+v", h.Installations)
	}
	if err := os.WriteFile(filepath.Join(e.home, "rg"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodGet, "/api/health", nil, &h)
	if !h.RG || h.Installations["rg"].State != "ready" {
		t.Fatalf("after install: %+v", h)
	}
}
