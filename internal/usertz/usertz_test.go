package usertz

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile"
)

func TestEffectiveZoneOrderAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "loom", "timezone.json")
	z, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if info := z.Info(); info.Source != SourceHost || info.Timezone != HostName() {
		t.Fatalf("fresh zone: %+v", info)
	}
	var changes []string
	z.OnChange(func(name string, loc *time.Location) { changes = append(changes, name+"="+loc.String()) })

	// The page's zone wins over the host; invalid names are ignored.
	for _, bad := range []string{"", "Local", "Mars/Olympus"} {
		z.Observe(bad)
	}
	z.Observe("Asia/Kolkata")
	z.Observe("Asia/Kolkata")
	if info := z.Info(); info.Source != SourcePage || info.Timezone != "Asia/Kolkata" || z.Location().String() != "Asia/Kolkata" {
		t.Fatalf("observed: %+v", info)
	}
	// A manual zone wins over the page; the page's report is still kept.
	if _, err := z.SetManual("UTC"); err != nil {
		t.Fatal(err)
	}
	z.Observe("Asia/Tokyo")
	if info := z.Info(); info.Source != SourceManual || info.Timezone != "UTC" || info.Observed != "Asia/Tokyo" {
		t.Fatalf("manual: %+v", info)
	}
	if _, err := z.SetManual("Nowhere/City"); err == nil {
		t.Fatal("unknown manual zone accepted")
	}
	// Survives a restart.
	z2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if info := z2.Info(); info.Timezone != "UTC" || info.Observed != "Asia/Tokyo" {
		t.Fatalf("reopened: %+v", info)
	}
	// Clearing the manual zone follows the page again.
	if _, err := z.SetManual(""); err != nil {
		t.Fatal(err)
	}
	if z.Name() != "Asia/Tokyo" {
		t.Fatalf("after clear: %s", z.Name())
	}
	want := "Asia/Kolkata=Asia/Kolkata,UTC=UTC,Asia/Tokyo=Asia/Tokyo"
	if strings.Join(changes, ",") != want {
		t.Fatalf("changes %v, want %s", changes, want)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("file mode: %v %v", st, err)
	}
}

// BG49-01 / D68: an unusable timezone file never stops loomd. Broken or
// empty bytes are set aside and the zone follows the page, then the host; a
// zone name this build does not know is skipped and the file kept as is; a
// newer build's file is read but never replaced.
func TestUnusableFileDoesNotStopLoomd(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		kept bool
	}{
		"truncated":    {`{"version":1,"man`, false},
		"empty":        {``, false},
		"wrong type":   {`{"version":1,"manual":5}`, false},
		"unknown zone": {`{"version":1,"manual":"Nowhere/City","observed":"Asia/Tokyo"}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "timezone.json")
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			z, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(path)
			set, _ := filepath.Glob(path + ".invalid-*")
			if tc.kept && (string(b) != tc.body || z.Name() != "Asia/Tokyo" || len(set) != 0) {
				t.Fatalf("kept file: %q %s %v", b, z.Name(), set)
			}
			if !tc.kept {
				found := false
				for _, w := range statefile.Warnings() {
					found = found || w.Component == "timezone" && len(set) == 1 && w.Backup == set[0] && !strings.Contains(w.Message, "删除")
				}
				if z.Info().Source != SourceHost || !found {
					t.Fatalf("set aside: %+v %v %+v", z.Info(), set, statefile.Warnings())
				}
			}
			if _, err := z.SetManual("Europe/Paris"); err != nil {
				t.Fatal(err)
			}
		})
	}
	path := filepath.Join(t.TempDir(), "timezone.json")
	newer := `{"version":2,"manual":"Asia/Tokyo","extra":1}`
	if err := os.WriteFile(path, []byte(newer), 0600); err != nil {
		t.Fatal(err)
	}
	z, err := Open(path)
	if err != nil || z.Name() != "Asia/Tokyo" {
		t.Fatalf("newer: %v %v", z, err)
	}
	var ro *statefile.ReadOnlyError
	if _, err := z.SetManual("Europe/Paris"); !errors.As(err, &ro) {
		t.Fatalf("newer write: %v", err)
	}
	z.Observe("Europe/Paris")
	if b, _ := os.ReadFile(path); string(b) != newer {
		t.Fatalf("newer file replaced: %s", b)
	}
}

func TestHTTP(t *testing.T) {
	z, err := Open(filepath.Join(t.TempDir(), "timezone.json"))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	z.Register(mux)
	do := func(method, target, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
		return rec
	}
	if rec := do("GET", "/api/timezone?tz=Asia/Shanghai", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"timezone":"Asia/Shanghai","source":"page"`) {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	if rec := do("PUT", "/api/timezone", `{"manual":"Europe/Berlin"}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"source":"manual"`) {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{`{"manual":"Nowhere/City"}`, `{}`, `{"tz":"UTC"}`} {
		if rec := do("PUT", "/api/timezone", body); rec.Code != 400 {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
}

func TestHostNameReadsTZ(t *testing.T) {
	t.Setenv("TZ", "America/New_York")
	if got := HostName(); got != "America/New_York" {
		t.Fatalf("TZ: %s", got)
	}
	t.Setenv("TZ", "")
	if got := HostName(); got != "UTC" {
		t.Fatalf("empty TZ: %s", got)
	}
}

// TestWriteFailureKeepsTheOldZoneAndRetries: a failed write of the choice
// leaves the effective zone and the file as they were, leaves no temp file,
// and the next page report tries again.
func TestWriteFailureKeepsTheOldZoneAndRetries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "loom")
	path := filepath.Join(dir, "timezone.json")
	z, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	host := z.Name()
	if _, err := z.SetManual("Asia/Kolkata"); err == nil {
		t.Fatal("manual zone saved into a read-only directory")
	}
	z.Observe("Asia/Kolkata")
	if z.Name() != host || z.Info().Source != SourceHost {
		t.Fatalf("zone changed without being saved: %+v", z.Info())
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left behind: %v", entries)
	}
	z.Observe("Asia/Kolkata")
	if z.Name() != "Asia/Kolkata" {
		t.Fatalf("retry: %+v", z.Info())
	}
}
