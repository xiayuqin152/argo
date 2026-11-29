package server

import (
	"loom/internal/apiproto"
	"net/http"
	"runtime"
	"slices"
	"testing"
)

func TestHealthReportsCapabilities(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var h struct {
		Capabilities []string `json:"capabilities"`
		API          *int     `json:"api"`
	}
	e.api(http.MethodGet, "/api/health", nil, &h)
	// D64: the page↔loomd protocol a client compares with its minimum.
	if h.API == nil || *h.API != apiproto.Version {
		t.Fatalf("health api = %v, want %d", h.API, apiproto.Version)
	}
	// The Mac app checks these before using the routes (HostSession,
	// AppUpdateCenter); it is installed separately and may be older or newer.
	for _, want := range []string{"agents.attention", "agents.replies", "files.transfer", "app.update", "app.publish"} {
		if !slices.Contains(h.Capabilities, want) {
			t.Fatalf("capabilities %v lack %s", h.Capabilities, want)
		}
	}
}

// D39: only the Linux dev machine runs the editor; the Mac's local serve
// must not advertise it, or the page shows editor entries that cannot work.
func TestEditorCapabilityFollowsPlatform(t *testing.T) {
	if got, want := slices.Contains(CurrentCapabilities(), "editor"), runtime.GOOS != "darwin"; got != want {
		t.Fatalf("editor capability on %s = %v, want %v", runtime.GOOS, got, want)
	}
}
