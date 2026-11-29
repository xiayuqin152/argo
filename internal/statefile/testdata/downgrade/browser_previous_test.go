package browser

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPreviousReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	release := os.Getenv("ARGO_DOWNGRADE_PREVIOUS_RELEASE")
	if root == "" || release == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	h, err := New(Options{Layout: Layout{State: filepath.Join(root, "browser")}, Workspace: func(string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if len(h.state.Tabs) != 1 || h.state.Tabs[0].ID != "t1" {
		t.Fatalf("old browser could not load tabs: %+v", h.state)
	}
	// downloads.json is a state kind this release does not know: opening and
	// saving the tab catalog must not rewrite or remove it.
	downloadsPath := filepath.Join(root, "browser", "downloads.json")
	before, beforeErr := os.ReadFile(downloadsPath)
	h.state.Tabs[0].Title = "旧版标题"
	h.state.Revision++
	if err := h.saveLocked(); err != nil {
		t.Fatalf("old browser writer must remain writable: %v", err)
	}
	if after, err := os.ReadFile(downloadsPath); beforeErr == nil && (err != nil || !bytes.Equal(before, after)) {
		t.Fatalf("old browser changed the unknown download records file: %v", err)
	}
	t.Logf("%s successfully saved tabs.json using its native catalog writer and left downloads.json alone", release)
}
