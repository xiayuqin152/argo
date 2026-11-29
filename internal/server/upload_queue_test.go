package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/store"
)

// BG104-03: a screenshot attached to a queued or scheduled message stays
// until the message went out or was withdrawn: the seven-day sweep and the
// size trim skip upload directories the run queues still name. A scheduled
// message may wait seven days, so its upload is always older than that.
func TestQueuedUploadsOutliveTheSweep(t *testing.T) {
	if isolate(t) {
		return
	}
	_, root := uploadEnv(t)
	now := time.Now()
	old := now.Add(-8 * 24 * time.Hour)
	dir := func(day, name string) string {
		t.Helper()
		d := filepath.Join(root, day, name)
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "shot.png"), make([]byte, 64), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
		return d
	}
	queued := dir("2026-10-28", "0123456789abcdef")
	scheduled := dir("2026-10-28", "1123456789abcdef")
	sent := dir("2026-10-28", "2123456789abcdef")
	testRun(t, "runu")
	if err := store.Write("runu", queueFileName, queueDoc{Items: []queueItem{{ID: "q1", Text: "看这张 " + filepath.Join(queued, "shot.png")}}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("runu", laterFileName, laterDoc{Version: laterVersion, Items: []queueItem{{ID: "l1", Text: "@" + filepath.Join(scheduled, "shot.png") + " 重置后再看", NotBefore: now.Add(time.Hour)}}}); err != nil {
		t.Fatal(err)
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	cleanUploads(root, now)
	if !exists(queued) || !exists(scheduled) || exists(sent) {
		t.Fatalf("sweep: queued %v scheduled %v sent %v", exists(queued), exists(scheduled), exists(sent))
	}
	if trimUploads(root, 1, nil); !exists(queued) || !exists(scheduled) {
		t.Fatal("the size trim removed an upload a queued message names")
	}
	// Delivered (gone from the queue): the next sweep takes it.
	if err := store.Write("runu", queueFileName, queueDoc{Items: []queueItem{}}); err != nil {
		t.Fatal(err)
	}
	cleanUploads(root, now)
	if exists(queued) || !exists(scheduled) {
		t.Fatalf("after delivery: queued %v scheduled %v", exists(queued), exists(scheduled))
	}
}

// BG129-02: a queue file loomd cannot read or parse may name any upload, so
// neither the sweep nor the size trim removes anything that pass (a missing
// file names none).
func TestUnreadableQueueKeepsUploads(t *testing.T) {
	if isolate(t) {
		return
	}
	_, root := uploadEnv(t)
	now := time.Now()
	old := now.Add(-8 * 24 * time.Hour)
	d := filepath.Join(root, "2026-10-28", "3123456789abcdef")
	exists := func() bool { _, err := os.Stat(d); return err == nil }
	testRun(t, "runv")
	path := filepath.Join(mustRoot(t), "runv", queueFileName)
	for _, tc := range []struct {
		name   string
		break_ func()
	}{
		{"unreadable", func() { os.WriteFile(path, []byte(`{"items":[]}`), 0600); os.Chmod(path, 0) }},
		{"half-written", func() { os.Chmod(path, 0600); os.WriteFile(path, []byte(`{"items":[{"id":"q1","text":"看 `), 0600) }},
	} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(d, "shot.png"), make([]byte, 64), 0600)
		os.Chtimes(d, old, old)
		tc.break_()
		if cleanUploads(root, now); !exists() {
			t.Fatalf("%s: the sweep removed an upload", tc.name)
		}
		if trimUploads(root, 1, nil); !exists() {
			t.Fatalf("%s: the size trim removed an upload", tc.name)
		}
	}
	os.Chmod(path, 0600)
	os.Remove(path)
	if cleanUploads(root, now); exists() {
		t.Fatal("no queue file: the old upload stays")
	}
}

func mustRoot(t *testing.T) string {
	t.Helper()
	r, err := store.Root()
	if err != nil {
		t.Fatal(err)
	}
	return r
}
