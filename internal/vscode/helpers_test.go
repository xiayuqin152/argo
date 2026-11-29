package vscode

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/testisolate"
	"time"
)

// Environment variables that turn the test binary into helper processes.
const fakeServerEnv = "LOOM_VSCODE_TEST_FAKESERVER"

func TestMain(m *testing.M) {
	switch {
	// The supervisor strips supervisorTestEnv from the server it starts.
	case os.Getenv(supervisorTestEnv) == "1":
		l, err := DefaultLayout()
		if err == nil {
			err = Supervise(l)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "supervise:", err)
			os.Exit(1)
		}
		os.Exit(0)
	case os.Getenv(fakeServerEnv) == "1":
		if err := fakeServer(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "fake server:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(testisolate.Main(m.Run))
}

// fakeServer stands in for openvscode-server: it serves HTTP on the
// --socket-path it is given and reports its pid, path and env.
func fakeServer(args []string) error {
	socket := ""
	for i, a := range args {
		if a == "--socket-path" && i+1 < len(args) {
			socket = args[i+1]
		}
	}
	if socket == "" {
		return fmt.Errorf("no --socket-path in %q", args)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/vscode/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "pid=%d path=%s bridge=%s args=%s", os.Getpid(), r.URL.Path, os.Getenv("LOOM_BRIDGE_SOCKET"), strings.Join(args, " "))
	})
	return http.Serve(ln, mux)
}

// testEnv points HOME and the XDG directories at a fresh short temporary
// directory (unix socket paths are limited) and returns the layout.
func testEnv(t *testing.T) Layout {
	t.Helper()
	dir, err := os.MkdirTemp("", "lvs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	for k, v := range map[string]string{
		"HOME":            filepath.Join(dir, "h"),
		"XDG_STATE_HOME":  filepath.Join(dir, "s"),
		"XDG_DATA_HOME":   filepath.Join(dir, "d"),
		"XDG_CONFIG_HOME": filepath.Join(dir, "c"),
		"XDG_CACHE_HOME":  filepath.Join(dir, "k"),
	} {
		if err := os.MkdirAll(v, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(k, v)
	}
	l, err := DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { StopServer(l, 15*time.Second) })
	return l
}

// tarEntry describes one archive member for makeTarGz.
type tarEntry struct {
	name     string
	typ      byte
	body     string
	mode     int64
	linkname string
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.linkname, ModTime: time.Unix(1700000000, 0)}
		if h.Mode == 0 {
			h.Mode = 0644
			if e.typ == tar.TypeDir {
				h.Mode = 0755
			}
		}
		if e.typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// fakeRelease is a minimal release tree under top.
func fakeRelease(top string) []tarEntry {
	return []tarEntry{
		{name: top + "/", typ: tar.TypeDir},
		{name: top + "/bin/", typ: tar.TypeDir},
		{name: top + "/bin/openvscode-server", typ: tar.TypeReg, body: "#!/bin/sh\n", mode: 0755},
		{name: top + "/node", typ: tar.TypeReg, body: "#!/bin/sh\n", mode: 0755},
		{name: top + "/out/", typ: tar.TypeDir},
		{name: top + "/out/server-main.js", typ: tar.TypeReg, body: "//\n"},
	}
}

// allowRelease registers a test tarball as a pinned release.
func allowRelease(t *testing.T, data []byte, arch string) {
	t.Helper()
	sum := sha(data)
	releases[sum] = arch
	t.Cleanup(func() { delete(releases, sum) })
}

func writeTemp(t *testing.T, data []byte) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "pkg.tar.gz")
	if err := os.WriteFile(f, data, 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

func waitFor(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
