package statefile

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// RedactStrings changes string values only — never keys, never the
// structure — also around escapes and multibyte text, and in a document
// that is cut off (a quarantined copy).
func TestRedactStrings(t *testing.T) {
	fn := func(s string) string { return strings.ReplaceAll(s, "http://x.in/a", "[已清理]") }
	for name, tc := range map[string]struct{ in, want string }{
		"value":      {`{"t":"见 http://x.in/a 。"}`, `{"t":"见 [已清理] 。"}`},
		"key kept":   {`{"http://x.in/a" : 1}`, `{"http://x.in/a" : 1}`},
		"escapes":    {`{"t":"\"http://x.in/a\"\n下一行"}`, `{"t":"\"[已清理]\"\n下一行"}`},
		"nested":     {`[{"a":["http://x.in/a",2]}]`, `[{"a":["[已清理]",2]}]`},
		"html chars": {`{"t":"<http://x.in/a>&"}`, `{"t":"<[已清理]>&"}`},
		"cut off":    {`{"t":"http://x.in/a","u":"http://x.in/a 没有结`, `{"t":"[已清理]","u":"http://x.in/a 没有结`},
	} {
		got, changed := RedactStrings([]byte(tc.in), fn)
		if string(got) != tc.want || changed != (tc.in != tc.want) {
			t.Errorf("%s: %s (changed %v)", name, got, changed)
		}
		if name != "cut off" && !json.Valid(got) {
			t.Errorf("%s: no longer JSON", name)
		}
	}
	same := []byte(`{"t":"nothing"}`)
	if got, changed := RedactStrings(same, fn); changed || &got[0] != &same[0] {
		t.Error("an unchanged document was copied or reported changed")
	}
}

// BG122-02: an empty file of a kind that allows it (a hand-made empty
// config.json) is a usable copy, not "broken itself"; for any other kind an
// empty copy is the damage.
func TestEmptyCopyOfAnEmptyOKKind(t *testing.T) {
	d := testDirs(t)
	conf := filepath.Join(d.Config, "tempty.json")
	write(t, conf, "")
	write(t, filepath.Join(d.State, "runs", "r1", "m.json"), "")
	snap, err := TakeSnapshot(d, ReasonHourly, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := Restore(d, "tempty", time.Time{}, "", RestoreOptions{Only: "tempty.json"}); err != nil || len(res.Broken) != 0 {
		t.Fatalf("empty-ok: %+v %v", res, err)
	}
	if res, err := Restore(d, "truns", snap.Created, ""); err != nil || len(res.Broken) != 1 {
		t.Fatalf("other kind: %+v %v", res, err)
	}
	if doc, err := testEmptyOK.Load(conf); err != nil || doc.Warning != nil || doc.Data != nil {
		t.Fatalf("empty-ok load: %+v %v", doc, err)
	}
}

var testEmptyOK = Register(Kind{Text: NoText, Name: "t-empty", Class: "tempty", Label: "测试可空", Root: ConfigRoot, Glob: "tempty.json", Current: 1, Legacy: 1, EmptyOK: true})

// BG212-02: a rewrite behind the owners' back runs inside every lock they
// registered for the kind, and an unregistered lock is no longer taken.
func TestWithTextLockNestsTheOwnersLocks(t *testing.T) {
	k := &Kind{Name: "t-locked"}
	var held []string
	inside := func(name string) func(string, func() error) error {
		return func(path string, fn func() error) error {
			held = append(held, name+":"+path)
			defer func() { held = held[:len(held)-1] }()
			return fn()
		}
	}
	unA := LockText(k.Name, inside("a"))
	unB := LockText(k.Name, inside("b"))
	var during []string
	if err := k.WithTextLock("/p", func() error { during = append([]string{}, held...); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(during) != 2 {
		t.Fatalf("held %v", during)
	}
	unA()
	unB()
	if err := k.WithTextLock("/p", func() error { during = append([]string{}, held...); return nil }); err != nil || len(during) != 0 {
		t.Fatalf("after unregistering: %v %v", during, err)
	}
}
