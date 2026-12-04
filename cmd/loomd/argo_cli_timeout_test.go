package main

import (
	"testing"
	"time"
)

func TestArgoRequestTimeout(t *testing.T) {
	for _, tc := range []struct {
		method string
		path   string
		want   time.Duration
	}{
		{"POST", "/api/repositories/clone", 31 * time.Minute},
		{"GET", "/api/repositories/scan", 31 * time.Minute},
		{"GET", "/api/repositories/scan?path=/tmp&depth=2", 31 * time.Minute},
		{"POST", "/api/device-tools/update", 11 * time.Minute},
		{"POST", "/api/runtime/herdr-core/update", 11 * time.Minute},
		{"POST", "/api/workspaces/w1/simulator/connect", 11 * time.Minute},
		{"POST", "/api/workspaces/w1/simulator/install?foo=1", 11 * time.Minute},
		{"POST", "/api/channels/open", 3 * time.Minute},
		{"PUT", "/api/channels/adb", 3 * time.Minute},
		{"PUT", "/api/channels/usbmux?x=1", 3 * time.Minute},
		{"POST", "/api/skills/preview", 3 * time.Minute},
		{"POST", "/api/skills/argo-cli/preview", 3 * time.Minute},
		{"POST", "/api/skills/install", 3 * time.Minute},
		// Default 60s routes and non-matching methods/nested paths.
		{"GET", "/api/workspaces", 60 * time.Second},
		{"GET", "/api/device-tools", 60 * time.Second},
		{"GET", "/api/channels", 60 * time.Second},
		{"POST", "/api/channels/close", 60 * time.Second},
		{"PUT", "/api/channels/a/b", 60 * time.Second},
		{"GET", "/api/workspaces/w1/simulator/devices", 60 * time.Second},
		{"POST", "/api/workspaces/w1/simulator/launch", 60 * time.Second},
		{"POST", "/api/skills/uninstall", 60 * time.Second},
		{"GET", "/api/repositories/clone", 60 * time.Second},
	} {
		if got := argoRequestTimeout(tc.method, tc.path); got != tc.want {
			t.Errorf("argoRequestTimeout(%q, %q) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}
