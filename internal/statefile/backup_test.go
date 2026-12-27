package statefile

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary's inventory: one config file, a glob of state files and a
// cache that must never be backed up.
var (
	testConfig = Register(Kind{Text: NoText, Name: "t-config", Class: "tconf", Label: "测试配置", Root: ConfigRoot, Glob: "tconf.json", Current: 1, Legacy: 1})
	testRuns   = Register(Kind{Text: NoText, Name: "t-run", Class: "truns", Label: "测试记录", Root: StateRoot, Glob: "runs/*/m.json", Current: 2, Legacy: 1,
		Steps: []Step{{From: 1, Up: func(b []byte) ([]byte, error) { return b, nil }}}})
	_ = Register(Kind{Text: NoText, Name: "t-cache", Label: "测试缓存", Current: 1, Cache: true})
)

func testDirs(t *testing.T) Dirs {
	t.Helper()
	base := t.TempDir()
	d := Dirs{Config: filepath.Join(base, "config"), State: filepath.Join(base, "state")}
	for _, p := range []string{d.Config, filepath.Join(d.State, "runs", "r1"), filepath.Join(d.State, "runs", "r2")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func TestSnapshotRestoreOneClass(t *testing.T) {
	d := testDirs(t)
	conf := filepath.Join(d.Config, "tconf.json")
	r1 := filepath.Join(d.State, "runs", "r1", "m.json")
	write(t, conf, `{"version":1,"a":1}`)
	write(t, r1, `{"version":2,"run":"r1"}`)
	write(t, filepath.Join(d.State, "cache.json"), `{}`)
	snap, err := TakeSnapshot(d, ReasonHourly, "test", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(snap.Classes(), ","); got != "tconf,truns" || len(snap.Files) != 2 {
		t.Fatalf("snapshot holds %v %+v", got, snap.Files)
	}
	if again, err := TakeSnapshot(d, ReasonHourly, "test", true); err != nil || again.ID != snap.ID {
		t.Fatalf("unchanged hourly snapshot taken again: %v %v", again.ID, err)
	}
	time.Sleep(2 * time.Millisecond)
	write(t, conf, `{"version":1,"a":2}`)
	write(t, r1, `{"version":2,"run":"r1","changed":true}`)
	r2 := filepath.Join(d.State, "runs", "r2", "m.json")
	write(t, r2, `{"version":2,"run":"r2"}`)

	res, err := Restore(d, "truns", time.Time{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if res.From.ID != snap.ID || len(res.Files) != 1 || read(t, r1) != `{"version":2,"run":"r1"}` {
		t.Fatalf("restore %+v: %s", res, read(t, r1))
	}
	if read(t, conf) != `{"version":1,"a":2}` {
		t.Fatal("restoring truns touched tconf")
	}
	if read(t, r2) != `{"version":2,"run":"r2"}` {
		t.Fatal("a run newer than the snapshot was removed")
	}
	// The state replaced by the restore is itself a snapshot: undo works.
	if res.Saved.Reason != ReasonPreRestore {
		t.Fatalf("saved %+v", res.Saved)
	}
	if _, err := Restore(d, "truns", res.Saved.Created, "test"); err != nil {
		t.Fatal(err)
	}
	if read(t, r1) != `{"version":2,"run":"r1","changed":true}` {
		t.Fatal("undo did not bring back the replaced file")
	}
	if _, err := Restore(d, "nope", time.Time{}, "test"); err == nil || !strings.Contains(err.Error(), "tconf") {
		t.Fatalf("unknown class: %v", err)
	}
	if _, err := Restore(d, "tconf", snap.Created.Add(-time.Hour), "test"); err == nil {
		t.Fatal("restored from a snapshot newer than --at")
	}
}

func TestRestoreRefusesATamperedSnapshot(t *testing.T) {
	d := testDirs(t)
	conf := filepath.Join(d.Config, "tconf.json")
	write(t, conf, `{"version":1}`)
	snap, err := TakeSnapshot(d, ReasonManual, "", false)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(snap.Dir, "config", "tconf.json"), `{"version":1,"evil":true}`)
	write(t, conf, `{"version":1,"now":true}`)
	if _, err := Restore(d, "tconf", time.Time{}, ""); err == nil || !strings.Contains(err.Error(), "校验不符") {
		t.Fatalf("tampered: %v", err)
	}
	if read(t, conf) != `{"version":1,"now":true}` {
		t.Fatal("partial restore")
	}
}

func TestSnapshotsKeepFivePerReason(t *testing.T) {
	d := testDirs(t)
	conf := filepath.Join(d.Config, "tconf.json")
	for i := range 7 {
		write(t, conf, `{"version":1,"i":`+string(rune('0'+i))+`}`)
		if _, err := TakeSnapshot(d, ReasonHourly, "", false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if _, err := TakeSnapshot(d, ReasonPreUpgrade, "", false); err != nil {
		t.Fatal(err)
	}
	list, err := Snapshots(d)
	if err != nil {
		t.Fatal(err)
	}
	n := map[string]int{}
	for _, s := range list {
		n[s.Reason]++
	}
	if n[ReasonHourly] != Keep || n[ReasonPreUpgrade] != 1 {
		t.Fatalf("kept %v", n)
	}
	if !strings.Contains(read(t, filepath.Join(list[1].Dir, "config", "tconf.json")), `"i":6`) {
		t.Fatal("pruned the newest instead of the oldest")
	}
}

func TestCheckReadable(t *testing.T) {
	d := testDirs(t)
	write(t, filepath.Join(d.State, "runs", "r1", "m.json"), `{"version":2}`)
	write(t, filepath.Join(d.Config, "tconf.json"), `{"version":1}`)
	if p, err := CheckReadable(d, Declared()); err != nil || len(p) != 0 {
		t.Fatalf("own declaration: %v %v", p, err)
	}
	// A build without a declaration reads t-run only up to its Legacy 1.
	p, err := CheckReadable(d, nil)
	if err != nil || len(p) != 1 || p[0].Kind != "t-run" || p[0].Version != 2 || !strings.Contains(p[0].Message, "最高只认 1") {
		t.Fatalf("legacy: %+v %v", p, err)
	}
	// A newer build that dropped the 1→2 step cannot upgrade a v1 file.
	write(t, filepath.Join(d.State, "runs", "r1", "m.json"), `{"version":1}`)
	p, err = CheckReadable(d, map[string]Range{"t-run": {Min: 2, Current: 3}})
	if err != nil || len(p) != 1 || !strings.Contains(p[0].Message, "只能从 2 升级") {
		t.Fatalf("too old for target: %+v %v", p, err)
	}
	if got := Declared(); got["t-run"] != (Range{Min: 1, Current: 2}) || got["t-cache"] != (Range{}) {
		t.Fatalf("declared %+v", got)
	}
	if _, ok := Declared()["t-cache"]; ok {
		t.Fatal("cache declared as state")
	}
	_ = testConfig
	_ = testRuns
}

// A root with glob metacharacters (a home called "a[1]*") is a literal
// path: its files are backed up and restored like any other.
func TestSnapshotRootWithGlobCharacters(t *testing.T) {
	base := filepath.Join(t.TempDir(), "a[1]*?")
	d := Dirs{Config: filepath.Join(base, "config"), State: filepath.Join(base, "state")}
	for _, p := range []string{d.Config, filepath.Join(d.State, "runs", "r1")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(d.Config, "tconf.json"), `{"version":1}`)
	write(t, filepath.Join(d.State, "runs", "r1", "m.json"), `{"version":2}`)
	snap, err := TakeSnapshot(d, ReasonManual, "", false)
	if err != nil || len(snap.Files) != 2 {
		t.Fatalf("snapshot %+v %v", snap.Files, err)
	}
	write(t, filepath.Join(d.Config, "tconf.json"), `{"version":1,"x":1}`)
	if _, err := Restore(d, "tconf", time.Time{}, ""); err != nil || read(t, filepath.Join(d.Config, "tconf.json")) != `{"version":1}` {
		t.Fatalf("restore: %v", err)
	}
	if p, err := CheckReadable(d, nil); err != nil || len(p) != 1 {
		t.Fatalf("check: %+v %v", p, err)
	}
}

// BG52-02: the quarantine message names the snapshot to restore — the newest
// one holding a readable copy, not one taken after the file broke — that
// snapshot survives the rotation, and restoring it brings the data back. An
// empty file is reported the same way. An InPlace record names it too.
func TestQuarantineNamesTheSnapshotBeforeIt(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "c"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "s"))
	d, err := DefaultDirs()
	if err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(d.Config, "tconf.json")
	if err := os.MkdirAll(d.Config, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, conf, `{"version":1,"a":1}`)
	good, err := TakeSnapshot(d, ReasonHourly, "", false)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	write(t, conf, `{"version":1,`) // broken before serve read it: the next snapshot copies the broken bytes
	if _, err := TakeSnapshot(d, ReasonHourly, "", false); err != nil {
		t.Fatal(err)
	}
	// A newer backup whose copy no longer matches its checksum is no
	// candidate either (the same rule as restore --only).
	time.Sleep(2 * time.Millisecond)
	write(t, conf, `{"version":1,"a":1}`)
	bad, err := TakeSnapshot(d, ReasonManual, "", false)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bad.Dir, "config", "tconf.json"), `{"version":1,"a":"tampered"}`)
	write(t, conf, `{"version":1,`)
	want := "argo state restore tconf --at " + good.ID
	doc, err := testConfig.Load(conf)
	if err != nil || doc.Warning == nil || !strings.Contains(doc.Warning.Message, want) {
		t.Fatalf("warning %+v %v, want %q", doc.Warning, err, want)
	}
	for range Keep + 2 { // the file is gone now: these snapshots do not hold it
		time.Sleep(2 * time.Millisecond)
		if _, err := TakeSnapshot(d, ReasonHourly, "", false); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Restore(d, "tconf", good.Created, "")
	if err != nil || res.From.ID != good.ID || read(t, conf) != `{"version":1,"a":1}` {
		t.Fatalf("restore --at %s: %+v %v", good.ID, res, err)
	}
	write(t, conf, "")
	if doc, err := testConfig.Load(conf); err != nil || doc.Warning == nil || !strings.Contains(doc.Warning.Message, "空") || !strings.Contains(doc.Warning.Message, want) {
		t.Fatalf("empty file: %+v %v", doc.Warning, err)
	}

	inPlace := Register(Kind{Text: NoText, Name: "t-inplace", Class: "tin", Label: "测试单条", Root: StateRoot, Glob: "tin/*.json", Current: 1, Legacy: 1, InPlace: true})
	rec := filepath.Join(d.State, "tin", "r.json")
	if err := os.MkdirAll(filepath.Dir(rec), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, rec, `{"version":1}`)
	recGood, err := TakeSnapshot(d, ReasonPreUpgrade, "", false)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	write(t, rec, "")
	if _, err := TakeSnapshot(d, ReasonHourly, "", false); err != nil {
		t.Fatal(err)
	}
	var ue *UnreadableError
	if _, err := inPlace.Load(rec); !errors.As(err, &ue) || !strings.Contains(err.Error(), "argo state restore tin --at "+recGood.ID+" --only tin/r.json") {
		t.Fatalf("in place: %v", err)
	}
}

// BG53-01: before a rollback starts the previous build, every file it cannot
// read is put back as it was before the upgrade: from the newest snapshot
// whose copy that build reads, else from the .pre-v original the upgrade
// wrote. A file nothing can replace is named; the rest still go back.
func TestPutBackForAnOlderBuild(t *testing.T) {
	d := testDirs(t)
	r1 := filepath.Join(d.State, "runs", "r1", "m.json")
	r2 := filepath.Join(d.State, "runs", "r2", "m.json")
	write(t, r1, `{"version":1,"run":"r1"}`)
	write(t, r2, `{"version":1,"run":"r2"}`)
	if _, err := TakeSnapshot(d, ReasonPreUpgrade, "", false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	for _, p := range []string{r1, r2} { // the new build upgrades both (.pre-v2 originals)
		if _, err := testRuns.Load(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := TakeSnapshot(d, ReasonHourly, "", false); err != nil { // taken by the new build: v2 copies
		t.Fatal(err)
	}
	r3 := filepath.Join(d.State, "runs", "r3", "m.json") // created by the new build only
	os.MkdirAll(filepath.Dir(r3), 0700)
	write(t, r3, `{"version":2,"run":"r3"}`)
	snaps, _ := Snapshots(d)
	os.RemoveAll(filepath.Join(snaps[1].Dir, "state", "runs", "r2")) // r2: only its .pre-v2 original is left
	for _, p := range siblings(t, r1, ".pre-v2-") {                  // r1: only the pre-upgrade snapshot
		os.Remove(p)
	}

	// A declaring build that reads version 2 needs nothing.
	if put, failed, err := PutBack(d, map[string]Range{"t-run": {Min: 1, Current: 2}}); err != nil || len(put) != 0 || len(failed) != 0 {
		t.Fatalf("current target: %v %v %v", put, failed, err)
	}
	put, failed, err := PutBack(d, nil) // a build before declarations: Legacy (1)
	if err != nil {
		t.Fatal(err)
	}
	if read(t, r1) != `{"version":1,"run":"r1"}` || read(t, r2) != `{"version":1,"run":"r2"}` || len(put) != 2 {
		t.Fatalf("put back %v: r1 %s r2 %s", put, read(t, r1), read(t, r2))
	}
	if len(failed) != 1 || !strings.Contains(failed[0], r3) || read(t, r3) != `{"version":2,"run":"r3"}` {
		t.Fatalf("failed %v", failed)
	}
	if left, _ := CheckReadable(d, nil); len(left) != 1 || left[0].Path != r3 {
		t.Fatalf("still unreadable %+v", left)
	}
}

// BG81-01: a snapshot a recovery hint names stays pinned and is never
// rotated away while that file is still unusable, however many other files
// pinned newer snapshots meanwhile; once the file reads again the pin goes
// and the rotation may take it.
func TestPinnedSnapshotLivesUntilItsFileIsFixed(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "c"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "s"))
	d, err := DefaultDirs()
	if err != nil {
		t.Fatal(err)
	}
	runs := func(i int) string { return filepath.Join(d.State, "pinned", fmt.Sprintf("r%d", i), "m.json") }
	for i := range Keep + 2 {
		os.MkdirAll(filepath.Dir(runs(i)), 0700)
		write(t, runs(i), `{"version":2}`)
	}
	oldest, err := TakeSnapshot(d, ReasonHourly, "", false) // the only one with a good copy of r0
	if err != nil {
		t.Fatal(err)
	}
	write(t, runs(0), "{")
	var ue *UnreadableError
	if _, err := testRunsInPlace.Load(runs(0)); !errors.As(err, &ue) || !strings.Contains(err.Error(), "--at "+oldest.ID) {
		t.Fatalf("r0: %v", err)
	}
	for i := 1; i < Keep+2; i++ { // more files break later: each pins a newer snapshot
		time.Sleep(2 * time.Millisecond)
		snap, err := TakeSnapshot(d, ReasonHourly, "", false)
		if err != nil {
			t.Fatal(err)
		}
		write(t, runs(i), "{")
		if _, err := testRunsInPlace.Load(runs(i)); err == nil || !strings.Contains(err.Error(), "--at "+snap.ID) {
			t.Fatalf("r%d: %v", i, err)
		}
	}
	for range Keep + 1 {
		time.Sleep(2 * time.Millisecond)
		if _, err := TakeSnapshot(d, ReasonHourly, "", false); err != nil {
			t.Fatal(err)
		}
	}
	if !snapshotPinned(t, d, oldest.ID) {
		t.Fatal("the snapshot r0's hint names was unpinned or rotated away while r0 is still broken")
	}
	write(t, runs(0), `{"version":2}`) // restored
	for range Keep + 1 {
		time.Sleep(2 * time.Millisecond)
		TakeSnapshot(d, ReasonHourly, "", false)
	}
	if snapshotPinned(t, d, oldest.ID) {
		t.Fatal("the pin outlived the fix")
	}
}

var testRunsInPlace = Register(Kind{Text: NoText, Name: "t-run-inplace", Class: "tpin", Label: "测试单条记录", Root: StateRoot, Glob: "pinned/*/m.json", Current: 2, Legacy: 1, InPlace: true,
	Steps: []Step{{From: 1, Up: func(b []byte) ([]byte, error) { return b, nil }}}})

func snapshotPinned(t *testing.T, d Dirs, id string) bool {
	t.Helper()
	list, err := Snapshots(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range list {
		if s.ID == id {
			return s.Pinned
		}
	}
	return false
}

// BG54-03: `restore --only <rel>` puts back that one record and nothing
// else; a whole-class restore skips (and lists) records deleted since the
// snapshot unless asked for them, but brings back a quarantined one.
func TestRestoreOnlyOneRecordAndSkipDeletedOnes(t *testing.T) {
	d := testDirs(t)
	rec := func(i int) string { return filepath.Join(d.State, "runs", fmt.Sprintf("r%d", i), "m.json") }
	for i := 1; i <= 3; i++ {
		os.MkdirAll(filepath.Dir(rec(i)), 0700)
		write(t, rec(i), fmt.Sprintf(`{"version":2,"run":%d}`, i))
	}
	snap, err := TakeSnapshot(d, ReasonHourly, "", false)
	if err != nil {
		t.Fatal(err)
	}
	write(t, rec(1), "{")
	write(t, rec(2), `{"version":2,"run":2,"later":true}`)
	res, err := Restore(d, "truns", time.Time{}, "", RestoreOptions{Only: "runs/r1/m.json"})
	if err != nil || len(res.Files) != 1 || read(t, rec(1)) != `{"version":2,"run":1}` || !strings.Contains(read(t, rec(2)), "later") {
		t.Fatalf("--only: %+v %v; r2 %s", res, err, read(t, rec(2)))
	}
	for _, bad := range []string{"../x/m.json", "runs/r1/other.json", "/abs/m.json", "runs/r9/m.json"} {
		if _, err := Restore(d, "truns", time.Time{}, "", RestoreOptions{Only: bad}); err == nil {
			t.Errorf("--only %s accepted", bad)
		}
	}

	os.RemoveAll(filepath.Dir(rec(2)))            // the owner deleted r2 (a rolled-back task)
	if _, err := Quarantine(rec(3)); err != nil { // r3 was set aside: it comes back
		t.Fatal(err)
	}
	res, err = Restore(d, "truns", snap.Created, "")
	if err != nil || len(res.Skipped) != 1 || res.Skipped[0] != rec(2) || len(res.Files) != 2 {
		t.Fatalf("whole class: %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Dir(rec(2))); !os.IsNotExist(err) || read(t, rec(3)) != `{"version":2,"run":3}` {
		t.Fatalf("deleted record recreated (%v) or quarantined one not back", err)
	}
	if res, err = Restore(d, "truns", snap.Created, "", RestoreOptions{IncludeDeleted: true}); err != nil || len(res.Skipped) != 0 || read(t, rec(2)) != `{"version":2,"run":2}` {
		t.Fatalf("--include-deleted: %+v %v", res, err)
	}
}

// BG103-05: `--only` without --at skips the copies that would not help — an
// hourly backup taken after the damage holds the broken bytes, a tampered
// one fails its checksum — and takes the newest good one; with none it
// says so instead of "restored 1 file".
func TestRestoreOnlyTakesTheNewestGoodCopy(t *testing.T) {
	d := testDirs(t)
	rec := filepath.Join(d.State, "runs", "r1", "m.json")
	write(t, rec, `{"version":2,"good":1}`)
	good, err := TakeSnapshot(d, ReasonHourly, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, broken := range []string{"{", ""} { // two hourly backups of the damage
		time.Sleep(2 * time.Millisecond)
		write(t, rec, broken)
		if _, err := TakeSnapshot(d, ReasonHourly, "", false); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(2 * time.Millisecond)
	write(t, rec, `{"version":2,"tampered":1}`)
	tampered, err := TakeSnapshot(d, ReasonManual, "", false)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(tampered.Dir, "state", "runs", "r1", "m.json"), `{"version":2,"evil":1}`)
	write(t, rec, "{")
	res, err := Restore(d, "truns", time.Time{}, "", RestoreOptions{Only: "runs/r1/m.json"})
	if err != nil || res.From.ID != good.ID || read(t, rec) != `{"version":2,"good":1}` {
		t.Fatalf("restored from %s (%v): %s, want %s", res.From.ID, err, read(t, rec), good.ID)
	}
	os.RemoveAll(good.Dir)
	write(t, rec, "{")
	if _, err := Restore(d, "truns", time.Time{}, "", RestoreOptions{Only: "runs/r1/m.json"}); err == nil || !strings.Contains(err.Error(), "可用") {
		t.Fatalf("no good copy left: %v", err)
	}
}

// BG103-05 (the paths that take the snapshot as asked): an explicit --at or
// a whole-class restore still writes what the user chose, but a copy that
// is itself not a readable document is named, so "restored N files" does
// not hide that one of them is the damage again.
func TestRestoreNamesCopiesThatAreThemselvesBroken(t *testing.T) {
	d := testDirs(t)
	r1, r2 := filepath.Join(d.State, "runs", "r1", "m.json"), filepath.Join(d.State, "runs", "r2", "m.json")
	write(t, r1, "{")
	write(t, r2, `{"version":2}`)
	snap, err := TakeSnapshot(d, ReasonHourly, "", false) // the hourly backup of r1's damage
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []RestoreOptions{{}, {Only: "runs/r1/m.json"}} {
		res, err := Restore(d, "truns", snap.Created, "", o)
		if err != nil || len(res.Broken) != 1 || res.Broken[0] != r1 {
			t.Errorf("%+v: %+v %v", o, res, err)
		}
	}
}

func TestTakeSnapshotUnchangedCompletenessAndCorruptManifestSkip(t *testing.T) {
	d := testDirs(t)
	conf := filepath.Join(d.Config, "tconf.json")
	r1 := filepath.Join(d.State, "runs", "r1", "m.json")
	write(t, conf, `{"version":1,"k":"v"}`)
	write(t, r1, `{"version":2,"run":"r1"}`)

	snap, err := TakeSnapshot(d, ReasonHourly, "b1", false)
	if err != nil {
		t.Fatal(err)
	}
	again, err := TakeSnapshot(d, ReasonHourly, "b1", true)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != snap.ID || again.Dir != snap.Dir || again.Build != "b1" || len(again.Files) != len(snap.Files) {
		t.Fatalf("unchanged snapshot incomplete: got %+v, want %+v", again, snap)
	}
	for i := range snap.Files {
		if again.Files[i] != snap.Files[i] {
			t.Fatalf("unchanged snapshot file[%d] = %+v, want %+v", i, again.Files[i], snap.Files[i])
		}
	}

	// Create a newer same-reason dir whose header parses cleanly, but "files" is corrupt.
	// skipUnchanged must skip it via readFullSnapshot and match snap instead.
	badID := time.Now().UTC().Add(time.Minute).Format("20060102T150405.000000000Z") + "-" + ReasonHourly
	badDir := filepath.Join(d.BackupRoot(), badID)
	if err := os.MkdirAll(badDir, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(badDir, "manifest.json"), fmt.Sprintf(
		`{"version":1,"id":%q,"created":%q,"reason":%q,"files":"corrupt"}`,
		badID, time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano), ReasonHourly,
	))

	again2, err := TakeSnapshot(d, ReasonHourly, "b1", true)
	if err != nil {
		t.Fatal(err)
	}
	if again2.ID != snap.ID || len(again2.Files) != len(snap.Files) {
		t.Fatalf("skipUnchanged failed to skip corrupt-files manifest: got %+v, want %s", again2, snap.ID)
	}
}

func TestDirsFilesNonGlobFastPath(t *testing.T) {
	d := testDirs(t)
	literal := &Kind{Name: "t-lit", Class: "tlit", Label: "lit", Root: ConfigRoot, Glob: "tconf.json", Text: NoText}

	// Missing file -> empty.
	if got, err := d.files(literal); err != nil || len(got) != 0 {
		t.Fatalf("missing literal = %v %v, want empty", got, err)
	}

	// Directory at literal path -> skipped (not regular).
	confPath := filepath.Join(d.Config, "tconf.json")
	if err := os.Mkdir(confPath, 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := d.files(literal); err != nil || len(got) != 0 {
		t.Fatalf("dir at literal = %v %v, want empty", got, err)
	}
	if err := os.Remove(confPath); err != nil {
		t.Fatal(err)
	}

	// Symlink to regular file -> skipped (Lstat is not regular).
	realTarget := filepath.Join(d.Config, "real.json")
	write(t, realTarget, `{"version":1}`)
	if err := os.Symlink(realTarget, confPath); err != nil {
		t.Fatal(err)
	}
	if got, err := d.files(literal); err != nil || len(got) != 0 {
		t.Fatalf("symlink at literal = %v %v, want empty", got, err)
	}
	if err := os.Remove(confPath); err != nil {
		t.Fatal(err)
	}

	// Regular file -> returned directly.
	write(t, confPath, `{"version":1}`)
	got, err := d.files(literal)
	if err != nil || len(got) != 1 || got[0] != confPath {
		t.Fatalf("regular literal = %v %v, want [%s]", got, err, confPath)
	}

	// Backslash in Glob must fall back to filepath.Glob rather than literal Lstat.
	escaped := &Kind{Name: "t-esc", Class: "tesc", Label: "esc", Root: ConfigRoot, Glob: `tconf\.json`, Text: NoText}
	gotEsc, err := d.files(escaped)
	if err != nil || len(gotEsc) != 1 || gotEsc[0] != confPath {
		t.Fatalf("escaped backslash glob = %v %v, want [%s]", gotEsc, err, confPath)
	}
}

var (
	testSharedConfig = Register(Kind{Text: NoText, Name: "t-shared-config", Class: "tshared", Label: "共享配置", Root: ConfigRoot, Glob: "shared.json", Current: 1, Legacy: 1})
	testSharedState  = Register(Kind{Text: NoText, Name: "t-shared-state", Class: "tshared", Label: "共享状态", Root: StateRoot, Glob: "shared.json", Current: 1, Legacy: 1})
)

func TestRestoreOnlySharedRelAcrossRootsUsesDistinctBytes(t *testing.T) {
	_ = testSharedConfig
	_ = testSharedState
	d := testDirs(t)
	cfgPath := filepath.Join(d.Config, "shared.json")
	stPath := filepath.Join(d.State, "shared.json")
	write(t, cfgPath, `{"version":1,"root":"config"}`)
	write(t, stPath, `{"version":1,"root":"state"}`)

	snap, err := TakeSnapshot(d, ReasonHourly, "", false)
	if err != nil {
		t.Fatal(err)
	}
	write(t, cfgPath, `{"version":1,"root":"corrupted-cfg"}`)
	write(t, stPath, `{"version":1,"root":"corrupted-state"}`)

	res, err := Restore(d, "tshared", time.Time{}, "", RestoreOptions{Only: "shared.json"})
	if err != nil {
		t.Fatalf("Restore shared.json: %v", err)
	}
	if res.From.ID != snap.ID || len(res.Files) != 2 {
		t.Fatalf("unexpected restore result: %+v", res)
	}
	if got := read(t, cfgPath); got != `{"version":1,"root":"config"}` {
		t.Fatalf("config shared.json = %s, want config bytes", got)
	}
	if got := read(t, stPath); got != `{"version":1,"root":"state"}` {
		t.Fatalf("state shared.json = %s, want state bytes", got)
	}
}

func TestScrubBackupsReportsUnreadableManifestsBG8602(t *testing.T) {
	d := testDirs(t)
	conf := filepath.Join(d.Config, "tconf.json")
	write(t, conf, `{"version":1,"secret":"x"}`)
	if _, err := TakeSnapshot(d, ReasonHourly, "", false); err != nil {
		t.Fatal(err)
	}

	missingDir := filepath.Join(d.BackupRoot(), "20260101T000000.000000000Z-hourly")
	corruptDir := filepath.Join(d.BackupRoot(), "20260102T000000.000000000Z-hourly")
	mismatchDir := filepath.Join(d.BackupRoot(), "20260103T000000.000000000Z-hourly")
	dotDir := filepath.Join(d.BackupRoot(), ".tmp-in-flight")
	for _, dir := range []string{missingDir, corruptDir, mismatchDir, dotDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(corruptDir, "manifest.json"), `{not-json`)
	write(t, filepath.Join(mismatchDir, "manifest.json"), `{"version":1,"id":"wrong-id","created":"2026-01-03T00:00:00Z","reason":"hourly","files":[]}`)

	_, err := ScrubBackups(d, nil, func(_ Root, _ string, b []byte) ([]byte, error) {
		return b, nil
	})
	if err == nil {
		t.Fatal("expected error for unreadable backup directories, got nil")
	}
	msg := err.Error()
	for _, dir := range []string{missingDir, corruptDir, mismatchDir} {
		if !strings.Contains(msg, dir) {
			t.Errorf("ScrubBackups error missing unreadable dir %s: %v", dir, err)
		}
	}
	if strings.Contains(msg, dotDir) {
		t.Errorf("ScrubBackups erroneously reported hidden dot dir %s: %v", dotDir, err)
	}
}

func TestPruneWithListPreservesConcurrentPinAndDoesNotMutateCallerSlice(t *testing.T) {
	d := testDirs(t)
	conf := filepath.Join(d.Config, "tconf.json")
	var snaps []Snapshot
	for i := range Keep {
		write(t, conf, fmt.Sprintf(`{"version":1,"i":%d}`, i))
		s, err := TakeSnapshot(d, ReasonHourly, "", false)
		if err != nil {
			t.Fatal(err)
		}
		snaps = append(snaps, s)
		time.Sleep(2 * time.Millisecond)
	}
	oldest := snaps[0]

	// Capture preloaded list BEFORE the concurrent pin is created.
	preloaded, err := Snapshots(d)
	if err != nil {
		t.Fatal(err)
	}
	origOrder := make([]string, len(preloaded))
	for i, s := range preloaded {
		origOrder[i] = s.ID
	}

	// Simulate concurrent pin written during snapshot creation while file is broken.
	write(t, conf, "{")
	pin(d, oldest, ConfigRoot, "tconf.json")

	// Take one more hourly snapshot passing the stale preloaded slice (where oldest.Pinned == false).
	time.Sleep(2 * time.Millisecond)
	if _, err := takeSnapshot(d, ReasonHourly, "", false, preloaded, true); err != nil {
		t.Fatal(err)
	}

	// Caller's preloaded slice must remain completely unmutated.
	for i, id := range origOrder {
		if preloaded[i].ID != id {
			t.Fatalf("caller preloaded slice mutated at %d: got %s, want %s", i, preloaded[i].ID, id)
		}
	}

	// Concurrently pinned oldest snapshot must still exist and remain pinned (BG81-01).
	if _, err := os.Stat(oldest.Dir); err != nil {
		t.Fatalf("concurrently pinned oldest snapshot %s was deleted: %v", oldest.ID, err)
	}
	if !snapshotPinned(t, d, oldest.ID) {
		t.Fatalf("concurrently pinned oldest snapshot %s lost its pin", oldest.ID)
	}
}

var (
	testPinTooOld = Register(Kind{
		Text: NoText, Name: "t-pin-too-old", Class: "tpinold", Label: "测试过旧记录",
		Root: StateRoot, Glob: "pin-old/*/m.json", Current: 3, Legacy: 2,
		Steps: []Step{{From: 2, Up: SameShape}},
	})
	testPinMigFail = Register(Kind{
		Text: NoText, Name: "t-pin-mig-fail", Class: "tpinmig", Label: "测试迁移失败记录",
		Root: StateRoot, Glob: "pin-mig/*/m.json", Current: 2, Legacy: 1, InPlace: true,
		Steps: []Step{{From: 1, Up: func(b []byte) ([]byte, error) {
			if bytes.Contains(b, []byte(`"good":true`)) {
				return b, nil
			}
			return nil, errors.New("migration rejected")
		}}},
	})
	testPinSchema = Register(Kind{
		Text: NoText, Name: "t-pin-schema", Class: "tpinschema", Label: "测试语义损坏记录",
		Root: StateRoot, Glob: "pin-schema/*/m.json", Current: 2, Legacy: 1, InPlace: true,
	})
)

func TestPinnedSnapshotSurvivesValidJSONBrokenFiles(t *testing.T) {
	rotate := func(t *testing.T, d Dirs) {
		t.Helper()
		for range Keep + 1 {
			time.Sleep(2 * time.Millisecond)
			if _, err := TakeSnapshot(d, ReasonHourly, "", false); err != nil {
				t.Fatal(err)
			}
		}
	}

	setup := func(t *testing.T, rel, good string) (Dirs, string, Snapshot) {
		t.Helper()
		base := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "c"))
		t.Setenv("XDG_STATE_HOME", filepath.Join(base, "s"))
		d, err := DefaultDirs()
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(d.State, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		write(t, p, good)
		s0, err := TakeSnapshot(d, ReasonHourly, "", false)
		if err != nil {
			t.Fatal(err)
		}
		return d, p, s0
	}

	t.Run("too-old version", func(t *testing.T) {
		d, p, s0 := setup(t, "pin-old/r1/m.json", `{"version":3,"ok":true}`)
		write(t, p, `{"version":1,"old":true}`)
		doc, err := testPinTooOld.Load(p)
		if err != nil || doc.Warning == nil || !strings.Contains(doc.Warning.Message, "--at "+s0.ID) {
			t.Fatalf("too-old Load = (%+v, %v), want warning naming %s", doc, err, s0.ID)
		}
		rotate(t, d)
		if !snapshotPinned(t, d, s0.ID) {
			t.Fatal("too-old file lost its pinned backup")
		}
		if _, err := os.Stat(s0.Dir); err != nil {
			t.Fatalf("pinned snapshot removed: %v", err)
		}
		// Replacing with different still-too-old bytes must also keep S0 pinned.
		write(t, p, `{"version":0,"stillOld":true}`)
		rotate(t, d)
		if !snapshotPinned(t, d, s0.ID) {
			t.Fatal("different too-old bytes unpinned S0")
		}
		// Replacing with a valid current-version file releases the pin.
		write(t, p, `{"version":3,"fixed":true}`)
		rotate(t, d)
		if snapshotPinned(t, d, s0.ID) {
			t.Fatal("valid replacement did not release too-old pin")
		}
	})

	t.Run("failed InPlace migration", func(t *testing.T) {
		d, p, s0 := setup(t, "pin-mig/r1/m.json", `{"version":2,"ok":true}`)
		write(t, p, `{"version":1,"bad":1}`)
		var ue *UnreadableError
		if _, err := testPinMigFail.Load(p); !errors.As(err, &ue) || !strings.Contains(err.Error(), "--at "+s0.ID) {
			t.Fatalf("failed migration Load = %v, want UnreadableError naming %s", err, s0.ID)
		}
		rotate(t, d)
		if !snapshotPinned(t, d, s0.ID) {
			t.Fatal("failed migration lost its pinned backup")
		}
		if _, err := os.Stat(s0.Dir); err != nil {
			t.Fatalf("pinned snapshot removed: %v", err)
		}
		// Replacing with different still-failing v1 bytes must keep S0 pinned.
		write(t, p, `{"version":1,"bad":2}`)
		rotate(t, d)
		if !snapshotPinned(t, d, s0.ID) {
			t.Fatal("different failing-migration bytes unpinned S0")
		}
		// Replacing with a valid current-version file releases the pin.
		write(t, p, `{"version":2,"fixed":true}`)
		rotate(t, d)
		if snapshotPinned(t, d, s0.ID) {
			t.Fatal("valid replacement did not release migration pin")
		}
	})

	t.Run("owner-schema-invalid valid JSON", func(t *testing.T) {
		d, p, s0 := setup(t, "pin-schema/r1/m.json", `{"version":2,"ok":true}`)
		write(t, p, `{"version":2,"bad":true}`)
		hint := testPinSchema.RestoreHint(p)
		if !strings.Contains(hint, "--at "+s0.ID) {
			t.Fatalf("RestoreHint = %q, want %s", hint, s0.ID)
		}
		rotate(t, d)
		if !snapshotPinned(t, d, s0.ID) {
			t.Fatal("owner-schema-invalid valid JSON lost its pinned backup")
		}
		if _, err := os.Stat(s0.Dir); err != nil {
			t.Fatalf("pinned snapshot removed: %v", err)
		}
		// Updating the pin for newly written broken bytes keeps S0 pinned until fixed.
		write(t, p, `{"version":2,"bad":2}`)
		pin(d, s0, StateRoot, "pin-schema/r1/m.json")
		rotate(t, d)
		if !snapshotPinned(t, d, s0.ID) {
			t.Fatal("updated pin digest did not keep S0 pinned")
		}
		// Replacing with a valid current-version file releases the pin.
		write(t, p, `{"version":2,"ok":true}`)
		rotate(t, d)
		if snapshotPinned(t, d, s0.ID) {
			t.Fatal("valid replacement did not release owner-schema pin")
		}
	})
}
