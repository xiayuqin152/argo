package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVaultTrashRestoreAndExpiry(t *testing.T) {
	ix, home, _ := newIndex(t)
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	ix.opts.Now = func() time.Time { return now }
	ix.opts.TrashDir = filepath.Join(t.TempDir(), "trash")
	id := "trash-round-trip"
	path := filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
	content := `{"type":"user","sessionId":"` + id + `","cwd":"/work","message":{"role":"user","content":"keep me"}}` + "\n"
	writeFile(t, path, content)
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ := ix.Snapshot()
	source := SessionSource(list[0])
	entry, err := ix.Delete(context.Background(), "claude", id, source, nil)
	if err != nil {
		t.Fatal(err)
	}
	if entry.ExpiresAt.Sub(entry.DeletedAt) != DefaultTrashTTL {
		t.Fatalf("TTL = %s", entry.ExpiresAt.Sub(entry.DeletedAt))
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("native record still exists after delete: %v", err)
	}
	trashRecord := filepath.Join(ix.opts.TrashDir, entry.Token, "record.jsonl")
	if got, err := os.ReadFile(trashRecord); err != nil || string(got) != content {
		t.Fatalf("trash content = %q, %v", got, err)
	}
	if _, err := ix.Restore(context.Background(), entry.Token); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != content {
		t.Fatalf("restored content = %q, %v", got, err)
	}
	if list, _ := ix.Snapshot(); len(list) != 1 || list[0].ID != id {
		t.Fatalf("restored session missing from Vault: %+v", list)
	}

	entry, err = ix.Delete(context.Background(), "claude", id, source, nil)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(DefaultTrashTTL + time.Nanosecond)
	if err := ix.PurgeExpiredTrash(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ix.opts.TrashDir, entry.Token)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired trash survives purge: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired record returned to native home: %v", err)
	}
	if _, err := ix.Restore(context.Background(), entry.Token); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired trash restored: %v", err)
	}
}

func TestVaultTrashRestoreRefusesSymlinkParent(t *testing.T) {
	ix, home, _ := newIndex(t)
	ix.opts.TrashDir = filepath.Join(t.TempDir(), "trash")
	id := "trash-symlink-parent"
	path := filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
	writeFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"keep me"}}`+"\n")
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ := ix.Snapshot()
	source := SessionSource(list[0])
	entry, err := ix.Delete(context.Background(), "claude", id, source, nil)
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(path)
	if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Mkdir(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, parent); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Restore(context.Background(), entry.Token); !errors.Is(err, ErrUnownedRecord) {
		t.Fatalf("restore followed a replaced symlink parent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, id+".jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("record escaped its native home: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ix.opts.TrashDir, entry.Token, "record.jsonl")); err != nil {
		t.Fatalf("refused restore lost the trash record: %v", err)
	}
}

func TestListTrashPagesWarningsAndRestore(t *testing.T) {
	ix, home, _ := newIndex(t)
	base := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	now := base
	ix.opts.Now = func() time.Time { return now }
	ix.opts.TrashDir = filepath.Join(t.TempDir(), "trash")
	ids := []string{"trash-list-expired", "trash-list-broken", "trash-list-first", "trash-list-second", "trash-list-third"}
	paths := map[string]string{}
	for _, id := range ids {
		path := filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
		paths[id] = path
		writeFile(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/work","message":{"role":"user","content":"keep `+id+`"}}`+"\n")
	}
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ := ix.Snapshot()
	sources := map[string]string{}
	for _, session := range list {
		sources[session.ID] = SessionSource(session)
	}

	remove := func(id string) TrashEntry {
		t.Helper()
		entry, err := ix.Delete(context.Background(), "claude", id, sources[id], nil)
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	ix.opts.TrashTTL = time.Hour
	expired := remove(ids[0])
	ix.opts.TrashTTL = DefaultTrashTTL
	broken := remove(ids[1])
	now = base.Add(2 * time.Hour)
	first, second := remove(ids[2]), remove(ids[3])
	now = base.Add(3 * time.Hour)
	third := remove(ids[4])
	manifest := filepath.Join(ix.opts.TrashDir, broken.Token, "manifest.json")
	writeFile(t, manifest, `{"version":1`)

	page, err := ix.ListTrash(0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 3 || len(page.Entries) != 2 || page.NextOffset != 2 || len(page.Warnings) != 1 || !strings.Contains(page.Warnings[0], broken.Token) {
		t.Fatalf("first trash page: %+v", page)
	}
	if first.Token > second.Token {
		first, second = second, first
	}
	want := []string{third.ID, first.ID, second.ID}
	for i, entry := range page.Entries {
		if entry.ID != want[i] {
			t.Fatalf("stable order at %d = %s, want %s", i, entry.ID, want[i])
		}
	}
	last, err := ix.ListTrash(2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if last.Total != 3 || len(last.Entries) != 1 || last.Entries[0].ID != want[2] || last.NextOffset != 0 || len(last.Warnings) != 1 {
		t.Fatalf("second trash page: %+v", last)
	}
	beyond, err := ix.ListTrash(99, 2)
	if err != nil || beyond.Total != 3 || len(beyond.Entries) != 0 {
		t.Fatalf("page beyond end: %+v, %v", beyond, err)
	}
	for _, bounds := range [][2]int{{-1, 2}, {0, 0}, {0, TrashPageMax + 1}} {
		if _, err := ix.ListTrash(bounds[0], bounds[1]); err == nil {
			t.Fatalf("invalid paging accepted: %v", bounds)
		}
	}
	if _, err := os.Stat(filepath.Join(ix.opts.TrashDir, expired.Token)); err != nil {
		t.Fatalf("listing deleted an expired record: %v", err)
	}
	if got, err := os.ReadFile(manifest); err != nil || string(got) != `{"version":1` {
		t.Fatalf("listing changed broken manifest: %q, %v", got, err)
	}

	writeFile(t, paths[third.ID], "newer record\n")
	if _, err := ix.Restore(context.Background(), third.Token); !errors.Is(err, ErrTrashDestinationExists) {
		t.Fatalf("occupied destination restore: %v", err)
	}
	if got, err := os.ReadFile(paths[third.ID]); err != nil || string(got) != "newer record\n" {
		t.Fatalf("occupied destination overwritten: %q, %v", got, err)
	}
	if page, err := ix.ListTrash(0, TrashPageMax); err != nil || page.Total != 3 {
		t.Fatalf("refused restore removed receipt: %+v, %v", page, err)
	}
	if err := os.Remove(paths[third.ID]); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Restore(context.Background(), third.Token); err != nil {
		t.Fatalf("restore after clearing destination: %v", err)
	}
	page, err = ix.ListTrash(0, TrashPageMax)
	if err != nil || page.Total != 2 {
		t.Fatalf("restored receipt still listed: %+v, %v", page, err)
	}
	if got, err := os.ReadFile(paths[third.ID]); err != nil || !strings.Contains(string(got), "keep "+third.ID) {
		t.Fatalf("original record not restored: %q, %v", got, err)
	}
	list, _ = ix.Snapshot()
	if len(list) != 1 || list[0].ID != third.ID {
		t.Fatalf("restored session missing from index: %+v", list)
	}
}
