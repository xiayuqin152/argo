package statefile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sampleKind is version 2: 0 is a legacy bare array of names, 1 an object
// {names}, 2 renames names to items.
func sampleKind() *Kind {
	return &Kind{Text: NoText, Name: "sample", Class: "sample", Label: "样例状态", Root: StateRoot, Glob: "sample.json", Current: 2, Steps: []Step{
		{From: 0, Up: func(b []byte) ([]byte, error) {
			var names []string
			if err := json.Unmarshal(b, &names); err != nil {
				return nil, err
			}
			return json.Marshal(map[string]any{"names": names})
		}},
		{From: 1, Up: func(b []byte) ([]byte, error) {
			var m map[string]json.RawMessage
			if err := json.Unmarshal(b, &m); err != nil {
				return nil, err
			}
			m["items"] = m["names"]
			delete(m, "names")
			return json.Marshal(m)
		}},
	}}
}

type sampleDoc struct {
	Version int      `json:"version"`
	Items   []string `json:"items"`
}

func decodeSample(t *testing.T, d Doc) sampleDoc {
	t.Helper()
	var s sampleDoc
	if err := json.Unmarshal(d.Data, &s); err != nil {
		t.Fatalf("decode %s: %v", d.Data, err)
	}
	return s
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func siblings(t *testing.T, p, infix string) []string {
	t.Helper()
	m, err := filepath.Glob(p + infix + "*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestLoadUpgradesThroughEveryStepAfterABackup(t *testing.T) {
	for _, tc := range []struct{ name, old string }{
		{"v0 array", `["a","b"]`},
		{"v1 object", `{"version":1,"names":["a","b"],"extra":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := sampleKind()
			p := filepath.Join(t.TempDir(), "sample.json")
			write(t, p, tc.old+"\n")
			d, err := k.Load(p)
			if err != nil || d.ReadOnly || d.Warning != nil {
				t.Fatalf("load: %+v %v", d, err)
			}
			if got := decodeSample(t, d); got.Version != 2 || strings.Join(got.Items, ",") != "a,b" {
				t.Fatalf("upgraded: %+v", got)
			}
			var onDisk sampleDoc
			if err := json.Unmarshal([]byte(read(t, p)), &onDisk); err != nil || onDisk.Version != 2 || len(onDisk.Items) != 2 {
				t.Fatalf("not written back: %s", read(t, p))
			}
			backups := siblings(t, p, ".pre-v2-")
			if len(backups) != 1 || read(t, backups[0]) != tc.old+"\n" {
				t.Fatalf("backup %v", backups)
			}
			// A second load is a plain read: no further backup.
			if d2, _ := k.Load(p); d2.From != 2 || len(siblings(t, p, ".pre-v2-")) != 1 {
				t.Fatalf("reload %+v", d2)
			}
			if err := k.Write(p, sampleDoc{Version: 2, Items: []string{"c"}}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLoadWithoutTheStepIsReadOnlyAndKeepsTheFile(t *testing.T) {
	k := sampleKind()
	k.Steps = k.Steps[1:] // this build cannot read the legacy array
	p := filepath.Join(t.TempDir(), "sample.json")
	write(t, p, `["a"]`)
	d, err := k.Load(p)
	if err != nil || !d.ReadOnly || d.Data != nil || d.Warning == nil || !strings.Contains(d.Warning.Message, "太旧") {
		t.Fatalf("%+v %v", d, err)
	}
	var ro *ReadOnlyError
	if err := k.Write(p, sampleDoc{Version: 2}); !errors.As(err, &ro) {
		t.Fatalf("write over an un-upgraded file: %v", err)
	}
	if read(t, p) != `["a"]` {
		t.Fatal("file changed")
	}
}

func TestNewerDocumentIsReadOnly(t *testing.T) {
	k := sampleKind()
	p := filepath.Join(t.TempDir(), "sample.json")
	const newer = `{"version":3,"items":["a"],"future":1}`
	write(t, p, newer)
	d, err := k.Load(p)
	if err != nil || !d.ReadOnly || string(d.Data) != newer || d.Warning == nil || !strings.Contains(d.Warning.Message, "更新版本") {
		t.Fatalf("%+v %v", d, err)
	}
	err = k.Write(p, sampleDoc{Version: 2})
	var ro *ReadOnlyError
	if !errors.As(err, &ro) || ro.Version != 3 || !strings.Contains(err.Error(), "升级") {
		t.Fatalf("write: %v", err)
	}
	if read(t, p) != newer {
		t.Fatal("newer file overwritten")
	}
}

func TestCorruptFileIsQuarantinedAndReported(t *testing.T) {
	k := sampleKind()
	p := filepath.Join(t.TempDir(), "sample.json")
	write(t, p, `{"version":2,"items":[`)
	d, err := k.Load(p)
	if err != nil || d.Data != nil || d.Warning == nil || d.Warning.Backup == "" {
		t.Fatalf("%+v %v", d, err)
	}
	if !strings.Contains(d.Warning.Message, "已隔离") || !strings.Contains(d.Warning.Message, "argo state restore sample --at") || strings.Contains(d.Warning.Message, "删除") {
		t.Fatalf("message %q", d.Warning.Message)
	}
	if read(t, d.Warning.Backup) != `{"version":2,"items":[` {
		t.Fatal("quarantine changed bytes")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("corrupt file left in place")
	}
	found := false
	for _, w := range Warnings() {
		found = found || w == *d.Warning
	}
	if !found {
		t.Fatal("not reported for /api/health")
	}
	// A non-integer version is not a document either.
	write(t, p, `{"version":"2"}`)
	if d, _ := k.Load(p); d.Warning == nil || d.Warning.Backup == "" {
		t.Fatalf("string version: %+v", d)
	}
}

func TestWriteQuarantinesGarbageAndRefusesWrongVersion(t *testing.T) {
	k := sampleKind()
	p := filepath.Join(t.TempDir(), "sample.json")
	write(t, p, "garbage")
	if err := k.Write(p, sampleDoc{Version: 2, Items: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	if q := siblings(t, p, ".invalid-"); len(q) != 1 || read(t, q[0]) != "garbage" {
		t.Fatalf("garbage not kept: %v", q)
	}
	if err := k.Write(p, sampleDoc{Version: 1}); err == nil {
		t.Fatal("wrote a document at another version")
	}
	if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v %v", info, err)
	}
}

func TestFailedStepQuarantinesAndFailedBackupStaysReadOnly(t *testing.T) {
	k := sampleKind()
	p := filepath.Join(t.TempDir(), "sample.json")
	write(t, p, `{"version":0}`) // an object where step 0 wants an array
	d, err := k.Load(p)
	if err != nil || d.ReadOnly || d.Data != nil || d.Warning == nil || !strings.Contains(d.Warning.Message, "按版本 0 的格式升级失败") {
		t.Fatalf("%+v %v", d, err)
	}
	if read(t, d.Warning.Backup) != `{"version":0}` {
		t.Fatal("quarantine changed bytes")
	}
	if err := k.Write(p, sampleDoc{Version: 2}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	p = filepath.Join(dir, "sample.json")
	write(t, p, `["a"]`)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	d, err = k.Load(p)
	if err != nil || !d.ReadOnly || d.Data == nil || !strings.Contains(d.Warning.Message, "备份失败") {
		t.Fatalf("%+v %v", d, err)
	}
	if got := decodeSample(t, d); strings.Join(got.Items, ",") != "a" {
		t.Fatalf("in-memory upgrade %+v", got)
	}
	if read(t, p) != `["a"]` {
		t.Fatal("file changed without a backup")
	}
}

func TestQuarantineItemsKeepsTheDroppedEntries(t *testing.T) {
	k := sampleKind()
	p := filepath.Join(t.TempDir(), "sample.json")
	w, err := k.QuarantineItems(p, []json.RawMessage{json.RawMessage(`{"bad":1}`)}, "名称重复")
	if err != nil {
		t.Fatal(err)
	}
	var kept struct {
		Kind  string            `json:"kind"`
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(read(t, w.Backup)), &kept); err != nil || kept.Kind != "sample" || len(kept.Items) != 1 || strings.Join(strings.Fields(string(kept.Items[0])), "") != `{"bad":1}` {
		t.Fatalf("%s %v", read(t, w.Backup), err)
	}
	if !strings.Contains(w.Message, "1 项") || !strings.Contains(w.Message, "其余项照常") {
		t.Fatal(w.Message)
	}
}

func TestRegisterRejectsAGapInTheSteps(t *testing.T) {
	k := sampleKind()
	k.Steps = []Step{k.Steps[0]} // 0→1 but current is 2
	if err := k.check(); err == nil {
		t.Fatal("accepted steps that stop short of current")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("Register accepted an invalid kind")
		}
	}()
	Register(*k)
}

func TestLazyKindUpgradesInMemoryAndBacksUpOnFirstWrite(t *testing.T) {
	k := sampleKind()
	k.Lazy = true
	p := filepath.Join(t.TempDir(), "sample.json")
	write(t, p, `["a"]`)
	d, err := k.Load(p)
	if err != nil || d.ReadOnly || decodeSample(t, d).Items[0] != "a" {
		t.Fatalf("%+v %v", d, err)
	}
	if read(t, p) != `["a"]` || len(siblings(t, p, ".pre-v2-")) != 0 {
		t.Fatal("lazy load wrote")
	}
	if err := k.Write(p, sampleDoc{Version: 2, Items: []string{"b"}}); err != nil {
		t.Fatal(err)
	}
	if b := siblings(t, p, ".pre-v2-"); len(b) != 1 || read(t, b[0]) != `["a"]` {
		t.Fatalf("first write backup %v", b)
	}
	write(t, p, `{"version":3}`)
	var ro *ReadOnlyError
	if err := k.Write(p, sampleDoc{Version: 2}); !errors.As(err, &ro) {
		t.Fatalf("lazy kind overwrote a newer file: %v", err)
	}
}

// A Passthrough kind reads and writes back a newer document as that version
// and still never replaces it with its own (older) version.
func TestPassthroughKeepsTheNewerVersion(t *testing.T) {
	k := sampleKind()
	k.Passthrough = true
	p := filepath.Join(t.TempDir(), "sample.json")
	write(t, p, `{"version":3,"items":["a"],"future":1}`)
	if d, err := k.Load(p); err != nil || d.ReadOnly || d.Warning != nil {
		t.Fatalf("%+v %v", d, err)
	}
	if err := k.WriteRaw(p, []byte(`{"version":3,"items":["a","b"],"future":1}`)); err != nil {
		t.Fatal(err)
	}
	var ro *ReadOnlyError
	if err := k.Write(p, sampleDoc{Version: 2}); !errors.As(err, &ro) {
		t.Fatalf("older version over a newer file: %v", err)
	}
	if !strings.Contains(read(t, p), `"future":1`) {
		t.Fatal("newer member lost")
	}
}

// BG123-01: a kind that does not say whether it holds message text, and a
// cache with such text but no way to drop it, are build bugs.
func TestRegisterRejectsAnUndeclaredText(t *testing.T) {
	for name, k := range map[string]Kind{
		"no Text":           {Name: "t-undeclared", Class: "tu", Label: "未声明", Root: StateRoot, Glob: "tu.json", Current: 1},
		"text cache, no fn": {Name: "t-textcache", Label: "缓存", Current: 1, Cache: true, Text: UserText},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: registered", name)
				}
			}()
			Register(k)
		}()
	}
}

// A cache is never backed up, so its unreadable-file message must not send
// the user to a restore command (`loomd state restore  --at`, no class).
func TestCacheHintSaysItIsRebuilt(t *testing.T) {
	k := &Kind{Name: "c", Label: "某缓存", Current: 1, Cache: true, Text: NoText}
	h := k.RestoreHint(filepath.Join(t.TempDir(), "c.json"))
	if strings.Contains(h, "restore") || !strings.Contains(h, "缓存") {
		t.Fatalf("hint = %q", h)
	}
}

func referenceVersionOf(b []byte) (int, error) {
	if !json.Valid(b) {
		var v any
		err := json.Unmarshal(b, &v)
		return 0, errCorrupt{err}
	}
	switch b[0] {
	case '[':
		return 0, nil
	case '{':
	default:
		return 0, errCorrupt{errors.New("not object")}
	}
	var head struct {
		Version json.RawMessage `json:"version"`
	}
	if err := json.Unmarshal(b, &head); err != nil {
		return 0, errCorrupt{err}
	}
	if len(head.Version) == 0 || string(head.Version) == "null" {
		return 0, nil
	}
	v, err := json.Number(string(head.Version)).Int64()
	if err != nil || v < 0 || string(head.Version) != strings.TrimSpace(string(head.Version)) {
		return 0, errCorrupt{errors.New("bad version")}
	}
	// Match strconv.Atoi strictness.
	if _, err := json.Marshal(head.Version); err != nil {
		return 0, errCorrupt{err}
	}
	return int(v), nil
}

func TestVersionOfParityWithEncodingJSON(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    int
		wantErr bool
	}{
		{"empty", "", 0, true},
		{"invalid json", `{"version":1`, 0, true},
		{"scalar number", `42`, 0, true},
		{"scalar string", `"hello"`, 0, true},
		{"scalar bool", `true`, 0, true},
		{"scalar null", `null`, 0, true},
		{"legacy array", `[{"version":9}]`, 0, false},
		{"empty object", `{}`, 0, false},
		{"absent version", `{"items":[1,2,3]}`, 0, false},
		{"simple version", `{"version":2,"items":[]}`, 2, false},
		{"zero version", `{"version":0}`, 0, false},
		{"null version", `{"version":null}`, 0, false},
		{"case fold upper", `{"VERSION":3}`, 3, false},
		{"case fold mixed", `{"Version":4}`, 4, false},
		{"case fold unicode long-s literal", "{\"ver\u017fion\":5}", 5, false},
		{"escaped key", `{"ver\u0073ion":6}`, 6, false},
		{"escaped unicode long-s key", `{"ver\u017fion":7}`, 7, false},
		{"duplicate last key wins", `{"version":1,"other":"x","Version":2,"VERSION":3}`, 3, false},
		{"duplicate last null wins", `{"version":2,"Version":null}`, 0, false},
		{"duplicate bad then good", `{"version":"bad","version":4}`, 4, false},
		{"duplicate good then bad", `{"version":4,"version":"bad"}`, 0, true},
		{"nested object ignored", `{"nested":{"version":9},"items":[{"version":8}]}`, 0, false},
		{"nested before top-level", `{"nested":{"version":9,"arr":[{"version":8}]},"version":2}`, 2, false},
		{"nested after top-level", `{"version":2,"nested":{"version":9}}`, 2, false},
		{"escaped quotes and backslashes in strings", `{"a":"\"version\":9,\\","b":"\\","version":3,"c":"{\"version\":7}"}`, 3, false},
		{"whitespace everywhere", "{\n\t \"a\" : [ 1 , { \"version\" : 9 } ] ,\r\n \"version\" : \t 5 \n}", 5, false},
		{"negative version", `{"version":-1}`, 0, true},
		{"float version", `{"version":1.5}`, 0, true},
		{"float zero", `{"version":1.0}`, 0, true},
		{"exponent version", `{"version":1e2}`, 0, true},
		{"string version", `{"version":"2"}`, 0, true},
		{"bool version", `{"version":true}`, 0, true},
		{"object version", `{"version":{}}`, 0, true},
		{"array version", `{"version":[1]}`, 0, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := []byte(tc.input)
			got, err := versionOf(b)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("versionOf(%q) = %d, nil; want error", tc.input, got)
				}
				var corrupt errCorrupt
				if !errors.As(err, &corrupt) {
					t.Fatalf("versionOf(%q) err = %T (%v); want errCorrupt", tc.input, err, err)
				}
			} else {
				if err != nil {
					t.Fatalf("versionOf(%q) err = %v; want %d", tc.input, err, tc.want)
				}
				if got != tc.want {
					t.Fatalf("versionOf(%q) = %d; want %d", tc.input, got, tc.want)
				}
			}

			// Verify parity with reference encoding/json implementation.
			refGot, refErr := referenceVersionOf(b)
			if (refErr != nil) != tc.wantErr {
				t.Fatalf("referenceVersionOf(%q) err = %v; wantErr = %v", tc.input, refErr, tc.wantErr)
			}
			if !tc.wantErr && refGot != got {
				t.Fatalf("parity mismatch for %q: got=%d ref=%d", tc.input, got, refGot)
			}
		})
	}
}

func TestWriteModePreservationAndQuarantineReset(t *testing.T) {
	k := sampleKind()
	p := filepath.Join(t.TempDir(), "sample.json")

	// Existing valid file with 0640 preserves its permission bits.
	if err := os.WriteFile(p, []byte(`{"version":2,"items":["a"]}`), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0640); err != nil {
		t.Fatal(err)
	}
	if err := k.Write(p, sampleDoc{Version: 2, Items: []string{"b"}}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("existing file mode = %v, err = %v; want 0640", info.Mode().Perm(), err)
	}

	// Corrupt file with 0644 gets quarantined and replaced with fresh 0600 file.
	if err := os.WriteFile(p, []byte("not-json"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0644); err != nil {
		t.Fatal(err)
	}
	if err := k.Write(p, sampleDoc{Version: 2, Items: []string{"c"}}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("quarantined replacement mode = %v, err = %v; want 0600", info.Mode().Perm(), err)
	}
}
