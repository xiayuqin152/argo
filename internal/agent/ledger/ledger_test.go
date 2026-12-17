package ledger

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

func turn(id, text string, at time.Time) model.Entry {
	return model.Entry{NativeID: id, Text: text, Time: at}
}

func TestSyncDeduplicatesNativeTurnsAcrossReplays(t *testing.T) {
	isolate(t)
	now := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	turns := []model.Entry{
		turn("u1", "先做 A\n然后 B", now),
		turn("", "no identity is not a user turn for the ledger", now),
		turn("u2", "  \n ", now), // empty text is ignored
		turn("u3", "第三条要求", now.Add(time.Minute)),
	}
	l, err := Sync("run-a", turns)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Items) != 2 || l.Items[0].ID != "1" || l.Items[1].ID != "2" {
		t.Fatalf("items: %+v", l.Items)
	}
	if l.Items[0].Status != StatusOpen || l.Items[1].Summary != "第三条要求" {
		t.Fatalf("items: %+v", l.Items)
	}
	// A context compaction replays the same native turns and adds one more.
	l, err = Sync("run-a", append(turns, turn("u4", "新增要求", now.Add(2*time.Minute))))
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Items) != 3 || l.Items[2].NativeID != "u4" || l.Open() != 3 {
		t.Fatalf("replay duplicated items: %+v", l.Items)
	}
	// A fresh read (the "read the ledger after compaction" path) sees the same list.
	reloaded, err := Load("run-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Items) != 3 || reloaded.Items[1].Summary != "第三条要求" {
		t.Fatalf("reload: %+v", reloaded.Items)
	}
}

func TestUpdateEnforcesEvidenceAndReasonRules(t *testing.T) {
	isolate(t)
	if _, err := Sync("run-b", []model.Entry{turn("u1", "要求一", time.Now()), turn("u2", "要求二", time.Now())}); err != nil {
		t.Fatal(err)
	}
	if _, err := Update("run-b", "1", Change{Status: StatusDone}); err == nil {
		t.Fatal("done without evidence was accepted")
	}
	if _, err := Update("run-b", "1", Change{Status: StatusDeclined}); err == nil {
		t.Fatal("declined without a reason was accepted")
	}
	if _, err := Update("run-b", "1", Change{Status: StatusSuperseded, Reason: "重复", SupersededBy: "9"}); err == nil {
		t.Fatal("superseded by a missing item was accepted")
	}
	if _, err := Update("run-b", "1", Change{Status: StatusSuperseded, Reason: "重复", SupersededBy: "1"}); err == nil {
		t.Fatal("an item superseded itself")
	}
	if _, err := Update("run-b", "1", Change{Status: "later"}); err == nil {
		t.Fatal("unknown status was accepted")
	}
	l, err := Update("run-b", "1", Change{Status: StatusDone, Task: "t-123"})
	if err != nil {
		t.Fatal(err)
	}
	if l.Items[0].Status != StatusDone || l.Items[0].Task != "t-123" || l.Open() != 1 {
		t.Fatalf("done: %+v (open %d)", l.Items[0], l.Open())
	}
	l, err = Update("run-b", "2", Change{Status: StatusDeclined, Reason: "用户撤回"})
	if err != nil || l.Items[1].Reason != "用户撤回" || l.Open() != 0 {
		t.Fatalf("declined: %+v err=%v", l.Items, err)
	}
	if _, err := Update("run-b", "2", Change{Status: StatusSuperseded, Reason: "被新要求取代", SupersededBy: "1"}); err != nil {
		t.Fatalf("superseded: %v", err)
	}
}

func TestUpdateRejectsIgnoredFieldsWithoutChangingLedger(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change Change
		flag   string
	}{
		{"open/evidence", Change{Status: StatusOpen, Evidence: "progress"}, "--evidence"},
		{"open/task", Change{Status: StatusOpen, Task: "t-progress"}, "--task"},
		{"open/reason", Change{Status: StatusOpen, Reason: "progress"}, "--reason"},
		{"open/by", Change{Status: StatusOpen, SupersededBy: "2"}, "--by"},
		{"doing/evidence", Change{Status: StatusDoing, Evidence: "progress"}, "--evidence"},
		{"doing/task", Change{Status: StatusDoing, Task: "t-progress"}, "--task"},
		{"doing/reason", Change{Status: StatusDoing, Reason: "progress"}, "--reason"},
		{"doing/by", Change{Status: StatusDoing, SupersededBy: "2"}, "--by"},
		{"done/reason", Change{Status: StatusDone, Evidence: "new proof", Reason: "ignored"}, "--reason"},
		{"done/by", Change{Status: StatusDone, Task: "t-new", SupersededBy: "2"}, "--by"},
		{"declined/evidence", Change{Status: StatusDeclined, Reason: "withdrawn", Evidence: "ignored"}, "--evidence"},
		{"declined/task", Change{Status: StatusDeclined, Reason: "withdrawn", Task: "t-ignored"}, "--task"},
		{"declined/by", Change{Status: StatusDeclined, Reason: "withdrawn", SupersededBy: "2"}, "--by"},
		{"dismissed/evidence", Change{Status: StatusDismissed, Reason: "greeting", Evidence: "ignored"}, "--evidence"},
		{"dismissed/task", Change{Status: StatusDismissed, Reason: "greeting", Task: "t-ignored"}, "--task"},
		{"dismissed/by", Change{Status: StatusDismissed, Reason: "greeting", SupersededBy: "2"}, "--by"},
		{"superseded/evidence", Change{Status: StatusSuperseded, Reason: "replaced", SupersededBy: "2", Evidence: "ignored"}, "--evidence"},
		{"superseded/task", Change{Status: StatusSuperseded, Reason: "replaced", SupersededBy: "2", Task: "t-ignored"}, "--task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			if _, err := Sync("run-reject", []model.Entry{turn("u1", "first", time.Now()), turn("u2", "second", time.Now())}); err != nil {
				t.Fatal(err)
			}
			if _, err := Update("run-reject", "1", Change{Status: StatusDone, Evidence: "retained proof", Task: "t-retained"}); err != nil {
				t.Fatal(err)
			}
			path, err := Path("run-reject")
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Update("run-reject", "1", tc.change); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.flag) {
				t.Errorf("unsupported field must be rejected with %s: %v", tc.flag, err)
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
				t.Errorf("rejected change modified persisted ledger: %v", err)
			}
		})
	}
}

func TestUpdateStatusFieldsPersistAndClearOnTransitions(t *testing.T) {
	isolate(t)
	at := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	turns := []model.Entry{turn("u1", "first", at), turn("u2", "second", at)}
	if _, err := Sync("run-transition", turns); err != nil {
		t.Fatal(err)
	}
	for _, c := range []Change{
		{Status: StatusDone, Evidence: " text proof ", Task: " t-proof "},
		{Status: StatusOpen},
		{Status: StatusDone, Task: "t-only"},
		{Status: StatusDeclined, Reason: " withdrawn "},
		{Status: StatusDoing},
		{Status: StatusSuperseded, Reason: " replaced ", SupersededBy: "#2"},
		{Status: StatusDismissed, Reason: " greeting "},
		{Status: StatusDone, Evidence: "new proof"},
		{Status: StatusDoing},
		{Status: " doing ", Evidence: " \n", Task: " \t", Reason: " \n", SupersededBy: " \t"},
	} {
		l, err := Update("run-transition", "1", c)
		if err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		by := strings.TrimPrefix(strings.TrimSpace(c.SupersededBy), "#")
		it := l.Items[0]
		if it.Status != strings.TrimSpace(c.Status) || it.Evidence != strings.TrimSpace(c.Evidence) || it.Task != strings.TrimSpace(c.Task) ||
			it.Reason != strings.TrimSpace(c.Reason) || it.SupersededBy != by {
			t.Fatalf("transition fields: %+v, want %+v", it, c)
		}
		reloaded, err := Load(l.Run)
		if err != nil || !reflect.DeepEqual(reloaded.Items, l.Items) {
			t.Fatalf("persisted transition: %+v, err=%v", reloaded, err)
		}
		replayed, err := Sync(l.Run, turns)
		if err != nil || !reflect.DeepEqual(replayed, reloaded) {
			t.Fatalf("native replay changed status fields: %+v, err=%v", replayed, err)
		}
	}
}

func TestLedgersAreRunScoped(t *testing.T) {
	isolate(t)
	if _, err := Sync("run-a", []model.Entry{turn("u1", "A 的要求", time.Now())}); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync("run-b", []model.Entry{turn("u1", "B 的要求", time.Now())}); err != nil {
		t.Fatal(err)
	}
	if _, err := Update("run-b", "1", Change{Status: StatusDone, Evidence: "ok"}); err != nil {
		t.Fatal(err)
	}
	a, err := Load("run-a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Load("run-b")
	if err != nil {
		t.Fatal(err)
	}
	if a.Items[0].Status != StatusOpen || b.Items[0].Status != StatusDone {
		t.Fatalf("run isolation: a=%+v b=%+v", a.Items, b.Items)
	}
	// Item identities are run-local: run A's item 1 is untouched by run B.
	if _, err := Update("run-a", "9", Change{Status: StatusDone, Evidence: "ok"}); err == nil || !strings.Contains(err.Error(), "没有台账项") {
		t.Fatalf("missing item: %v", err)
	}
}

func TestSplitReplacesOneMessageWithItsRequirements(t *testing.T) {
	isolate(t)
	if _, err := Sync("run-c", []model.Entry{turn("u1", "做 A，同时做 B", time.Now())}); err != nil {
		t.Fatal(err)
	}
	if _, err := Split("run-c", "1", []string{"做 A"}); err == nil {
		t.Fatal("split with one requirement was accepted")
	}
	l, err := Split("run-c", "1", []string{"做 A", "做 B"})
	if err != nil {
		t.Fatal(err)
	}
	var parent *Item
	children := 0
	for i := range l.Items {
		switch l.Items[i].ID {
		case "1":
			parent = &l.Items[i]
		case "1.1", "1.2":
			children++
			if l.Items[i].Parent != "1" || l.Items[i].Status != StatusOpen {
				t.Fatalf("child: %+v", l.Items[i])
			}
		}
	}
	if parent == nil || parent.Status != StatusSuperseded || parent.SupersededBy != "1.1" || !strings.Contains(parent.Reason, "1.1、1.2") {
		t.Fatalf("parent: %+v", parent)
	}
	if children != 2 || l.Open() != 2 {
		t.Fatalf("children=%d open=%d items=%+v", children, l.Open(), l.Items)
	}
	// Replaying the native turn after the split must not recreate the parent.
	l, err = Sync("run-c", []model.Entry{turn("u1", "做 A，同时做 B", time.Now())})
	if err != nil || len(l.Items) != 3 {
		t.Fatalf("split replay: %+v err=%v", l.Items, err)
	}
}

func TestNormalizeID(t *testing.T) {
	for in, want := range map[string]string{"1": "1", "L2": "2", "#3": "3", "1.2": "1.2"} {
		if got, err := NormalizeID(in); err != nil || got != want {
			t.Errorf("NormalizeID(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "0", "01", "L", "1.x", "1.2.3"} {
		if _, err := NormalizeID(bad); err == nil {
			t.Errorf("NormalizeID(%q) accepted", bad)
		}
	}
}

func TestLedgerFileIsPrivate(t *testing.T) {
	isolate(t)
	if _, err := Sync("run-d", []model.Entry{turn("u1", "x", time.Now())}); err != nil {
		t.Fatal(err)
	}
	path, err := Path("run-d")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 {
		t.Fatalf("ledger mode = %v", info.Mode().Perm())
	}
}

// WF-21: a resumed run starts from the earlier run's ledger; nothing to carry
// and a ledger the new run already has are left alone.
func TestCarryCopiesOnlyIntoAnEmptyLedger(t *testing.T) {
	isolate(t)
	now := time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)
	if err := Carry("run-none", "run-b"); err != nil {
		t.Fatal(err)
	}
	if p, _ := Path("run-b"); fileExists(p) {
		t.Fatal("an empty earlier ledger wrote a file")
	}
	if _, err := Sync("run-a", []model.Entry{turn("u1", "A", now), turn("u2", "B", now)}); err != nil {
		t.Fatal(err)
	}
	if _, err := Update("run-a", "2", Change{Status: StatusDeclined, Reason: "不做"}); err != nil {
		t.Fatal(err)
	}
	if err := Carry("run-a", "run-b"); err != nil {
		t.Fatal(err)
	}
	b, err := Load("run-b")
	if err != nil || b.Run != "run-b" || len(b.Items) != 2 || b.Items[1].Status != StatusDeclined || b.Next != 3 {
		t.Fatalf("carried: %+v %v", b, err)
	}
	if _, err := Sync("run-c", []model.Entry{turn("u9", "C", now)}); err != nil {
		t.Fatal(err)
	}
	if err := Carry("run-a", "run-c"); err != nil {
		t.Fatal(err)
	}
	if c, _ := Load("run-c"); len(c.Items) != 1 || c.Items[0].Summary != "C" {
		t.Fatalf("an existing ledger was replaced: %+v", c)
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// FT159-02: a done item is not split (the user changes it back first): the
// page and loomd ledger split refuse it alike.
func TestSplitRefusesADoneItem(t *testing.T) {
	isolate(t)
	if _, err := Sync("run-d", []model.Entry{turn("u1", "做 A、做 B", time.Now())}); err != nil {
		t.Fatal(err)
	}
	if _, err := Update("run-d", "1", Change{Status: StatusDone, Evidence: "做完了"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Split("run-d", "1", []string{"做 A", "做 B"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "改回待办") {
		t.Fatalf("split of a done item: %v", err)
	}
	if l, _ := Load("run-d"); len(l.Items) != 1 || l.Items[0].Status != StatusDone {
		t.Fatalf("a refused split changed the ledger: %+v", l.Items)
	}
}

// UD-12: a greeting is "not a requirement": dismissed needs a reason and
// leaves the 待办 count, and reopening it counts it again.
func TestDismissedIsNotOpenAndNeedsAReason(t *testing.T) {
	isolate(t)
	if _, err := Sync("run-d", []model.Entry{turn("u1", "你好", time.Now()), turn("u2", "修登录页", time.Now())}); err != nil {
		t.Fatal(err)
	}
	if _, err := Update("run-d", "1", Change{Status: StatusDismissed, Reason: "  "}); err == nil {
		t.Fatal("dismissed without a reason was accepted")
	}
	l, err := Update("run-d", "1", Change{Status: StatusDismissed, Reason: "问候"})
	if err != nil || l.Items[0].Reason != "问候" || l.Open() != 1 || len(Filter(l, true)) != 1 {
		t.Fatalf("dismissed: %+v open=%d err=%v", l.Items, l.Open(), err)
	}
	if l, err = Update("run-d", "1", Change{Status: StatusOpen}); err != nil || l.Items[0].Reason != "" || l.Open() != 2 {
		t.Fatalf("reopen: %+v err=%v", l.Items, err)
	}
}

// A ledger write that fails midway leaves the file as it was and no temp
// file behind; the same change succeeds once the directory is writable.
func TestFailedWriteKeepsTheLedgerAndRetries(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	isolate(t)
	if _, err := Sync("run-w", []model.Entry{turn("u1", "你好", time.Now())}); err != nil {
		t.Fatal(err)
	}
	path, _ := Path("run-w")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0500); err != nil { // the temp file cannot be created
		t.Fatal(err)
	}
	_, err = Update("run-w", "1", Change{Status: StatusDismissed, Reason: "问候"})
	os.Chmod(dir, 0700)
	if err == nil {
		t.Fatal("a failed write reported success")
	}
	after, _ := os.ReadFile(path)
	left, _ := filepath.Glob(filepath.Join(dir, ".*tmp-*"))
	if string(after) != string(before) || len(left) != 0 {
		t.Fatalf("failed write changed the ledger or left %v", left)
	}
	l, err := Update("run-w", "1", Change{Status: StatusDismissed, Reason: "问候"})
	if err != nil || l.Items[0].Status != StatusDismissed {
		t.Fatalf("retry: %+v %v", l.Items, err)
	}
	if reread, _ := Load("run-w"); reread.Items[0].Status != StatusDismissed {
		t.Fatalf("retry not on disk: %+v", reread.Items)
	}
}

func TestSyncEmptyTurnsReturnsLoadedLedger(t *testing.T) {
	isolate(t)
	l, err := Sync("run-empty", nil)
	if err != nil || l.Run != "run-empty" || len(l.Items) != 0 {
		t.Fatalf("empty sync on missing ledger = %+v %v", l, err)
	}
	if p, _ := Path("run-empty"); fileExists(p) {
		t.Fatal("empty sync created a ledger file")
	}
	if _, err := Sync("run-empty", []model.Entry{turn("u1", "需求一", time.Now())}); err != nil {
		t.Fatal(err)
	}
	l, err = Sync("run-empty", nil)
	if err != nil || len(l.Items) != 1 || l.Items[0].NativeID != "u1" {
		t.Fatalf("empty sync on existing ledger = %+v %v", l, err)
	}
}

func TestSplitRejectsChildItems(t *testing.T) {
	isolate(t)
	if _, err := Sync("run-child-split", []model.Entry{turn("u1", "做 A 和 B", time.Now())}); err != nil {
		t.Fatal(err)
	}
	if _, err := Split("run-child-split", "1", []string{"做 A", "做 B"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Split("run-child-split", "1.1", []string{"A1", "A2"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "不能再拆分") {
		t.Fatalf("Split(1.1) err = %v, want ErrInvalid child rejection", err)
	}
	// Missing child ID still reports ErrItemNotFound.
	if _, err := Split("run-child-split", "1.9", []string{"A1", "A2"}); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("Split(1.9) err = %v, want ErrItemNotFound", err)
	}
	persisted, err := Load("run-child-split")
	if err != nil {
		t.Fatal(err)
	}
	if len(persisted.Items) != 3 {
		t.Fatalf("persisted items after rejected child split = %+v, want 3 items", persisted.Items)
	}
	gotIDs := []string{persisted.Items[0].ID, persisted.Items[1].ID, persisted.Items[2].ID}
	if !reflect.DeepEqual(gotIDs, []string{"1", "1.1", "1.2"}) {
		t.Fatalf("persisted IDs = %v, want [1 1.1 1.2]", gotIDs)
	}
	if persisted.Items[1].Status != StatusOpen {
		t.Fatalf("item 1.1 status = %q, want %q", persisted.Items[1].Status, StatusOpen)
	}
	// Updating child item 1.1 continues to work normally.
	updated, err := Update("run-child-split", "1.1", Change{Status: StatusDone, Evidence: "done A"})
	if err != nil {
		t.Fatalf("Update(1.1) failed: %v", err)
	}
	if updated.Items[1].Status != StatusDone || updated.Items[1].Evidence != "done A" {
		t.Fatalf("updated 1.1 = %+v", updated.Items[1])
	}
	// Splitting a done child item rejects as child item rather than asking to reopen first.
	if _, err := Split("run-child-split", "1.1", []string{"A1", "A2"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "不能再拆分") {
		t.Fatalf("Split(done 1.1) err = %v, want ErrInvalid child rejection", err)
	}
}
