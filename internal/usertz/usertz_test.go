package usertz

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// Regression tests for usertz-onchange-out-of-order-desyncs-usagestats:
// verifies OnChange callbacks execute synchronously in state order without
// holding z.mu (preventing digest.Relocate deadlocks), wait for in-flight
// notifications on same-value SetManual, handle A->B->A oscillation and IANA
// aliases, and converge under concurrent stress.
func TestConcurrentOnChangeOrderingAndConvergence(t *testing.T) {
	t.Run("callback reads Zone without deadlock, same-value SetManual waits, and A->B->A converges", func(t *testing.T) {
		z, err := Open(filepath.Join(t.TempDir(), "timezone.json"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := z.SetManual("Asia/Shanghai"); err != nil {
			t.Fatal(err)
		}

		var (
			mu       sync.Mutex
			history  []string
			enteredB = make(chan struct{})
			releaseB = make(chan struct{})
			onceB    sync.Once
		)
		z.OnChange(func(name string, loc *time.Location) {
			// Simulate digest.Relocate() calling z.Location()/z.Name()/z.Info() from inside OnChange.
			_ = z.Location()
			_ = z.Name()
			_ = z.Info()
			if name == "UTC" {
				onceB.Do(func() {
					close(enteredB)
					<-releaseB
				})
			}
			mu.Lock()
			history = append(history, name+"="+loc.String())
			mu.Unlock()
		})

		// Start A ("Asia/Shanghai") -> B ("UTC") and pause inside B's callback.
		done1 := make(chan error, 1)
		go func() {
			_, err := z.SetManual("UTC")
			done1 <- err
		}()
		select {
		case <-enteredB:
		case <-time.After(5 * time.Second):
			t.Fatal("OnChange for UTC never entered")
		}

		// Same-value SetManual("UTC") must block until the in-flight UTC callback completes.
		doneSame := make(chan error, 1)
		go func() {
			_, err := z.SetManual("UTC")
			doneSame <- err
		}()
		select {
		case <-doneSame:
			t.Fatal("same-value SetManual returned while earlier OnChange was still in flight")
		case <-time.After(60 * time.Millisecond):
		}

		// Switch B ("UTC") -> A ("Asia/Shanghai") while B's callback is still in flight.
		doneBack := make(chan error, 1)
		go func() {
			_, err := z.SetManual("Asia/Shanghai")
			doneBack <- err
		}()
		// Ensure z.Name() updated without blocking on notifyMu.
		deadline := time.Now().Add(2 * time.Second)
		for z.Name() != "Asia/Shanghai" {
			if time.Now().After(deadline) {
				t.Fatalf("z.Name() = %q, want Asia/Shanghai while B callback held notifyMu", z.Name())
			}
			time.Sleep(5 * time.Millisecond)
		}

		close(releaseB)
		for _, ch := range []chan error{done1, doneSame, doneBack} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("SetManual did not complete after releasing callback")
			}
		}

		mu.Lock()
		got := append([]string(nil), history...)
		mu.Unlock()
		want := "UTC=UTC,Asia/Shanghai=Asia/Shanghai"
		if strings.Join(got, ",") != want {
			t.Fatalf("history = %v, want %s", got, want)
		}

		// Alias switch (Asia/Shanghai -> PRC) must still fire OnChange by name.
		if _, err := z.SetManual("PRC"); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		last := history[len(history)-1]
		mu.Unlock()
		if last != "PRC=PRC" {
			t.Fatalf("alias switch last callback = %q, want PRC=PRC", last)
		}
	})

	t.Run("concurrent Observe and SetManual stress always converges", func(t *testing.T) {
		z, err := Open(filepath.Join(t.TempDir(), "timezone.json"))
		if err != nil {
			t.Fatal(err)
		}
		var (
			mu   sync.Mutex
			last = z.Name()
		)
		z.OnChange(func(name string, loc *time.Location) {
			// Exercise concurrent read under callback + brief jitter to expose races.
			_ = z.Location()
			time.Sleep(time.Millisecond)
			mu.Lock()
			last = name
			mu.Unlock()
		})

		zones := []string{"UTC", "America/New_York", "Asia/Tokyo", "Europe/London", "Asia/Shanghai"}
		var wg sync.WaitGroup
		for g := range 6 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := range 25 {
					tz := zones[(id+i)%len(zones)]
					if (id+i)%2 == 0 {
						z.Observe(tz)
					} else if i%5 == 0 {
						if _, err := z.SetManual(""); err != nil {
							t.Errorf("SetManual clear: %v", err)
						}
					} else {
						if _, err := z.SetManual(tz); err != nil {
							t.Errorf("SetManual(%s): %v", tz, err)
						}
					}
				}
			}(g)
		}
		wg.Wait()

		mu.Lock()
		gotLast := last
		mu.Unlock()
		if want := z.Name(); gotLast != want {
			t.Fatalf("last OnChange zone = %q, z.Name() = %q (desynced)", gotLast, want)
		}
	})
}
