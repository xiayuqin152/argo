package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Bug #16: accepted Codex native handoff history records retained in
// queue-session.json (Native.State == nativeAccepted && DeliveryUnknown == "")
// must NOT permanently pin uploaded files against cleanUploads and trimUploads,
// while pending rows and pre-ACK nativeUnknown / DeliveryUnknown rows stay pinned.
func TestAcceptedNativeHandoffDoesNotPinUploads(t *testing.T) {
	if isolate(t) {
		return
	}
	_, root := uploadEnv(t)
	now := time.Now()
	old := now.Add(-8 * 24 * time.Hour)
	mkUpload := func(day, name string) string {
		t.Helper()
		d := filepath.Join(root, day, name)
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "doc.txt"), make([]byte, 128), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
		return d
	}

	acceptedDir := mkUpload("2026-10-28", "aaaaaaaaaaaaaaaa")
	acceptedTrimDir := mkUpload("2026-12-09", "bbbbbbbbbbbbbbbb")
	// Keep acceptedTrimDir fresh so cleanUploads leaves it, allowing trimUploads to reclaim it.
	if err := os.Chtimes(acceptedTrimDir, now, now); err != nil {
		t.Fatal(err)
	}
	pendingDir := mkUpload("2026-10-28", "cccccccccccccccc")
	nativeUnknownDir := mkUpload("2026-10-28", "dddddddddddddddd")
	deliveryUnknownDir := mkUpload("2026-10-28", "eeeeeeeeeeeeeeee")

	testRun(t, "run-native-pins")
	path, err := sessionQueuePath("run-native-pins")
	if err != nil {
		t.Fatal(err)
	}
	doc := sessionQueueDoc{
		Version: sessionQueueState.Current,
		Items: []sessionQueueItem{
			{
				Position: 0,
				Item: queueItem{
					ID:     "accepted-old",
					Text:   "look at " + filepath.Join(acceptedDir, "doc.txt"),
					Native: &nativeHandoff{State: nativeAccepted, Note: nativeAcceptedNote},
				},
			},
			{
				Position: 1,
				Item: queueItem{
					ID:     "accepted-fresh",
					Text:   "look at " + filepath.Join(acceptedTrimDir, "doc.txt"),
					Native: &nativeHandoff{State: nativeAccepted, Note: nativeAcceptedNote},
				},
			},
			{
				Position: 2,
				Item: queueItem{
					ID:   "pending",
					Text: "still waiting " + filepath.Join(pendingDir, "doc.txt"),
				},
			},
			{
				Position: 3,
				Item: queueItem{
					ID:     "inflight-unknown",
					Text:   "in flight " + filepath.Join(nativeUnknownDir, "doc.txt"),
					Native: &nativeHandoff{State: nativeUnknown},
				},
			},
			{
				Position: 4,
				Item: queueItem{
					ID:              "accepted-but-unknown",
					Text:            "unknown " + filepath.Join(deliveryUnknownDir, "doc.txt"),
					Native:          &nativeHandoff{State: nativeAccepted},
					DeliveryUnknown: "uncertain",
				},
			},
		},
	}
	if err := sessionQueueState.Write(path, doc); err != nil {
		t.Fatal(err)
	}

	pins, err := queuedUploadDirs(root)
	if err != nil {
		t.Fatalf("queuedUploadDirs: %v", err)
	}
	if pins[acceptedDir] || pins[acceptedTrimDir] {
		t.Fatalf("accepted native handoff uploads were wrongly pinned: %+v", pins)
	}
	if !pins[pendingDir] || !pins[nativeUnknownDir] || !pins[deliveryUnknownDir] {
		t.Fatalf("pending or uncertain uploads lost pins: %+v", pins)
	}

	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	cleanUploads(root, now)
	if exists(acceptedDir) {
		t.Fatal("cleanUploads failed to reclaim expired accepted native handoff upload")
	}
	if !exists(pendingDir) || !exists(nativeUnknownDir) || !exists(deliveryUnknownDir) {
		t.Fatalf("cleanUploads removed pinned uploads: pending=%v unknown=%v delivUnknown=%v",
			exists(pendingDir), exists(nativeUnknownDir), exists(deliveryUnknownDir))
	}

	// Size trim with cap equal to the 3 pinned dirs (3*128 = 384 B) and below
	// total (4*128 = 512 B): without the fix, acceptedTrimDir would count into
	// own (512 > 384) and trimUploads would refuse to evict anything (HTTP 507).
	if rem := trimUploads(root, 3*128, nil); rem > 3*128 {
		t.Fatalf("trimUploads remaining = %d, want <= %d", rem, 3*128)
	}
	if exists(acceptedTrimDir) {
		t.Fatal("trimUploads failed to evict accepted native handoff upload")
	}
	if !exists(pendingDir) || !exists(nativeUnknownDir) || !exists(deliveryUnknownDir) {
		t.Fatalf("trimUploads removed pinned uploads: pending=%v unknown=%v delivUnknown=%v",
			exists(pendingDir), exists(nativeUnknownDir), exists(deliveryUnknownDir))
	}
}
