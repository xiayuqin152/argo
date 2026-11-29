package diag

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

func isolatedState(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

func client(path string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}, Timeout: 10 * time.Second}
}

func get(t *testing.T, c *http.Client, path string) (int, string) {
	t.Helper()
	resp, err := c.Get("http://diag" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestOffByDefaultCreatesNothing(t *testing.T) {
	isolatedState(t)
	t.Setenv(Env, "")
	stop, err := Start("debug-test.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	path, err := SocketPath("debug-test.sock")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("a diagnostics socket exists although %s is unset: %v", Env, err)
	}
	for _, v := range []string{"0", "true", "yes"} {
		t.Setenv(Env, v)
		if Enabled() {
			t.Fatalf("%s=%q must not enable the diagnostics", Env, v)
		}
	}
}

func TestStatsGCQuery(t *testing.T) {
	isolatedState(t)
	t.Setenv(Env, "1")
	stop, err := Start("debug-test.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	path, _ := SocketPath("debug-test.sock")
	c := client(path)
	t.Cleanup(c.CloseIdleConnections)
	old := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(old)
	runtime.GC()
	garbage := make([]byte, 16<<20)
	runtime.KeepAlive(garbage)
	garbage = nil
	read := func(query string) Stats {
		t.Helper()
		code, body := get(t, c, "/debug/stats"+query)
		var s Stats
		if code != 200 || json.Unmarshal([]byte(body), &s) != nil {
			t.Fatalf("stats%s = %d %q", query, code, body)
		}
		return s
	}
	before := read("")
	if noGC := read("?gc=0"); noGC.NumGC != before.NumGC {
		t.Fatalf("gc=0 collected: %d -> %d", before.NumGC, noGC.NumGC)
	}
	after := read("?gc=1")
	if after.NumGC <= before.NumGC || after.HeapAlloc+8<<20 >= before.HeapAlloc {
		t.Fatalf("gc=1 did not collect discarded data: before=%+v after=%+v", before, after)
	}
}

func TestServesStatsAndProfilesOverAPrivateSocket(t *testing.T) {
	isolatedState(t)
	t.Setenv(Env, "1")
	stop, err := Start("debug-test.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	path, _ := SocketPath("debug-test.sock")
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0600 || st.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket mode %v, want a 0600 socket", st.Mode())
	}
	c := client(path)

	code, body := get(t, c, "/debug/stats")
	var s Stats
	if code != 200 || json.Unmarshal([]byte(body), &s) != nil || s.PID != os.Getpid() || s.Goroutines < 1 || s.HeapAlloc == 0 {
		t.Fatalf("/debug/stats = %d %q", code, body)
	}
	code, body = get(t, c, "/debug/pprof/goroutine?debug=1")
	if code != 200 || !strings.HasPrefix(body, "goroutine profile: total ") {
		t.Fatalf("goroutine profile = %d %.80q", code, body)
	}
	if code, _ = get(t, c, "/debug/pprof/heap?gc=1"); code != 200 {
		t.Fatalf("heap profile = %d", code)
	}
	if code, _ = get(t, c, "/debug/pprof/nope"); code != 404 {
		t.Fatalf("unknown profile = %d, want 404", code)
	}
	if code, _ = get(t, c, "/debug/pprof/profile?seconds=0"); code != 400 {
		t.Fatalf("seconds=0 = %d, want 400", code)
	}
	if code, _ = get(t, c, "/debug/stats/extra"); code != 404 {
		t.Fatalf("other path = %d, want 404", code)
	}

	stop()
	if _, err := c.Get("http://diag/debug/stats"); err == nil {
		t.Fatal("the socket still answers after stop")
	}
}
