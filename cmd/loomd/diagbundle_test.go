package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDiagSince(t *testing.T) {
	now := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		in   string
		want time.Time
		bad  bool
	}{
		{"", now.Add(-30 * time.Minute), false},
		{"1h", now.Add(-time.Hour), false},
		{"2026-11-06T01:15:00Z", now.Add(-45 * time.Minute), false},
		{"2026-11-06T09:15:00+08:00", now.Add(-45 * time.Minute), false},
		{"0s", time.Time{}, true},
		{"200h", time.Time{}, true},
		{"2026-11-06T03:00:00Z", time.Time{}, true}, // future
		{"yesterday", time.Time{}, true},
	} {
		got, err := diagSince(c.in, now)
		if (err != nil) != c.bad || !c.bad && !got.Equal(c.want) {
			t.Errorf("%q: %v %v", c.in, got, err)
		}
	}
}

func TestDiagBundleName(t *testing.T) {
	if got := diagBundleName("dev*?[1]/sg.corp.example", time.Date(2026, 11, 6, 2, 3, 4, 0, time.UTC)); got != "argo-diag-dev___1__sg.corp.example-20261106-020304.zip" {
		t.Fatal(got)
	}
}

// A state directory whose path holds * ? [ still finds its 性能诊断 files;
// inside the window the newest three, otherwise the newest one.
func TestDiagPerfFilesWildcardStatePath(t *testing.T) {
	if isolate(t) {
		return
	}
	state := filepath.Join(t.TempDir(), "st*?[a]")
	t.Setenv("XDG_STATE_HOME", state)
	dir := filepath.Join(state, "loom", "diag")
	os.MkdirAll(dir, 0o700)
	now := time.Now()
	for i, name := range []string{"perf-20261106-010000.json", "perf-20261106-010100.json", "perf-20261106-010200.json", "perf-20261106-010300.json", "perf-20261106-010400.json"} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte("{}"), 0o600)
		at := now.Add(time.Duration(i-5) * time.Hour) // all before the window
		if i >= 1 {
			at = now.Add(time.Duration(i) * time.Second) // four inside it
		}
		os.Chtimes(p, at, at)
	}
	got := diagPerfFiles(now.Add(-time.Minute))
	if len(got) != 3 || filepath.Base(got[0]) != "perf-20261106-010200.json" || filepath.Base(got[2]) != "perf-20261106-010400.json" {
		t.Fatalf("in window: %v", got)
	}
	if got := diagPerfFiles(now.Add(time.Hour)); len(got) != 1 || filepath.Base(got[0]) != "perf-20261106-010400.json" {
		t.Fatalf("none in window: %v", got)
	}
}

// The real daemon's own log lines (their real shape), seeded old and new
// lines carrying credentials and home paths, one unreadable log, and the
// auth guard.
func TestE2EDiagBundle(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	state := filepath.Join(e.state, "loom")
	home := filepath.Join(e.base, "home")
	now := time.Now()
	f, err := os.OpenFile(filepath.Join(state, "loomd.log"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(f, "%s old line outside the window\n", now.Add(-3*time.Hour).Format(time.RFC3339))
	fmt.Fprintf(f, "%s probe Authorization: Bearer %s cookie=loom_x=%s app_secret=feishuS3cret\n", now.Format(time.RFC3339), e.token, e.token)
	fmt.Fprintf(f, "  continued in %s/.config/loom/notify.json\n", home)
	fmt.Fprintf(f, "%s proxy http://alice:S3cretPw@192.0.2.1:3128 refused; retry curl -u admin:Passw0rd123 and mysql -uroot -pDbPassw0rd\n", now.Format(time.RFC3339))
	f.Close()
	perf := filepath.Join(state, "diag")
	os.MkdirAll(perf, 0o700)
	os.WriteFile(filepath.Join(perf, "perf-20261106-010000.json"), []byte(`{"client":{"kind":"page-hang"}}`), 0o600)
	ptydLog := filepath.Join(state, "ptyd.log")
	if err := os.Chmod(ptydLog, 0); err != nil {
		t.Fatal(err)
	}

	get := func(path, token string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", e.port(), path), nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	if resp, _ := get("/api/diag/bundle", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d", resp.StatusCode)
	}
	if resp, b := get("/api/diag/bundle?since=forever", e.token); resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), "since") {
		t.Fatalf("bad since: %d %s", resp.StatusCode, b)
	}
	read := func() map[string]string {
		t.Helper()
		resp, b := get("/api/diag/bundle?since=1h", e.token)
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/zip" || resp.ContentLength != int64(len(b)) ||
			!strings.Contains(resp.Header.Get("Content-Disposition"), "argo-diag-") {
			t.Fatalf("bundle: %d %v", resp.StatusCode, resp.Header)
		}
		z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		for _, zf := range z.File {
			r, _ := zf.Open()
			body, _ := io.ReadAll(r)
			r.Close()
			files[zf.Name] = string(body)
			if strings.Contains(string(body), e.token) || strings.Contains(string(body), "feishuS3cret") || strings.Contains(string(body), "S3cretPw") ||
				strings.Contains(string(body), "Passw0rd123") || strings.Contains(string(body), "DbPassw0rd") || strings.Contains(string(body), home) {
				t.Errorf("%s leaks a credential or the home path:\n%s", zf.Name, body)
			}
		}
		return files
	}
	files := read()
	for _, name := range []string{"README.txt", "doctor.json", "supervise.json", "loomd.log", "perf/perf-20261106-010000.json"} {
		if _, ok := files[name]; !ok {
			t.Errorf("missing %s (have %v)", name, keys(files))
		}
	}
	log := files["loomd.log"]
	if !strings.Contains(log, " pid ") || !strings.Contains(log, "Authorization: Bearer ***") || !strings.Contains(log, "~/.config/loom/notify.json") ||
		strings.Contains(log, "outside the window") {
		t.Errorf("loomd.log window or masking wrong:\n%s", log)
	}
	readme := files["README.txt"]
	if !strings.Contains(readme, "ptyd.log") || !strings.Contains(readme, "读取失败") || !strings.Contains(readme, "不会自动上传") {
		t.Errorf("README does not report the unreadable log:\n%s", readme)
	}
	if _, ok := files["ptyd.log"]; ok {
		t.Error("unreadable ptyd.log packed anyway")
	}
	// Readable again: the next export has it; loomd kept nothing from the failed one.
	if err := os.Chmod(ptydLog, 0o600); err != nil {
		t.Fatal(err)
	}
	if files = read(); !strings.Contains(files["ptyd.log"], "listening on") || strings.Contains(files["README.txt"], "读取失败") {
		t.Errorf("retry after the failure:\n%s\n%s", files["README.txt"], files["ptyd.log"])
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
