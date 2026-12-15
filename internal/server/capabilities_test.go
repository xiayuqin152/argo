package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"loom/internal/apiproto"
	"loom/internal/ptyd"
)

func TestHealthReportsCapabilities(t *testing.T) {
	if isolate(t) {
		return
	}
	s := &Server{
		PTY: &ptyd.Client{Socket: filepath.Join(t.TempDir(), "ptyd.sock")},
		RG:  func() string { return "" },
	}
	w := httptest.NewRecorder()
	s.handleHealth(w, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("health: %d %s", w.Code, w.Body)
	}
	var h struct {
		Capabilities []string `json:"capabilities"`
		API          *int     `json:"api"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	// D64: the page↔loomd protocol a client compares with its minimum.
	if h.API == nil || *h.API != apiproto.Version {
		t.Fatalf("health api = %v, want %d", h.API, apiproto.Version)
	}
	// The Mac app checks these before using the routes (HostSession,
	// AppUpdateCenter); it is installed separately and may be older or newer.
	for _, want := range []string{"agents.attention", "agents.replies", "files.transfer", "app.update"} {
		if !slices.Contains(h.Capabilities, want) {
			t.Fatalf("capabilities %v lack %s", h.Capabilities, want)
		}
	}
	if slices.Contains(h.Capabilities, "app.publish") {
		t.Fatalf("capabilities still advertise app.publish: %v", h.Capabilities)
	}
}

// D39: only the Linux dev machine runs the editor; the Mac's local serve
// must not advertise it, or the page shows editor entries that cannot work.
func TestEditorCapabilityFollowsPlatform(t *testing.T) {
	if got, want := slices.Contains(CurrentCapabilities(), "editor"), runtime.GOOS != "darwin"; got != want {
		t.Fatalf("editor capability on %s = %v, want %v", runtime.GOOS, got, want)
	}
}
