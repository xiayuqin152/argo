package iosscreenshottools

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/configfile"
	"loom/internal/devicetools"
	"loom/internal/procid"
)

type toolCall struct {
	Args  []string
	Env   []string
	PID   int
	UID   int
	Start string
}

func toolTestHelper(args []string) int {
	if len(args) < 3 {
		return 90
	}
	log, mode, call := args[0], args[1], args[2:]
	f, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return 91
	}
	json.NewEncoder(f).Encode(toolCall{Args: call, Env: os.Environ(), PID: os.Getpid(), UID: os.Getuid(), Start: procid.Start(os.Getpid())})
	f.Close()
	phase := "probe"
	if len(call) > 2 && call[2] == "venv" {
		phase = "venv"
		root := call[len(call)-1]
		if err := os.MkdirAll(filepath.Join(root, "bin"), 0700); err != nil {
			return 92
		}
		data, err := os.ReadFile(filepath.Join(root, "runtime", "python", "bin", "python3"))
		if err != nil {
			return 93
		}
		if err := os.WriteFile(filepath.Join(root, "bin", "python3"), data, 0700); err != nil {
			return 94
		}
	}
	for _, arg := range call {
		if arg == "download" || arg == "install" {
			phase = arg
		}
	}
	if mode == "hang-"+phase {
		time.Sleep(time.Hour)
	}
	if mode == "fail-"+phase {
		return 3
	}
	return 0
}

func testToolArchive(t *testing.T, mode, log string) []byte {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	script := "#!/bin/sh\nexec " + quote(exe) + " ios-tool-test-helper " + quote(log) + " " + quote(mode) + " \"$@\"\n"
	return testRuntimeTar(t, []tar.Header{{Name: "python/bin/python3", Mode: 0755, Size: int64(len(script))}, {Name: "python/lib/python3.13/LICENSE.txt", Mode: 0644, Size: 7}}, [][]byte{[]byte(script), []byte("license")})
}

func testRuntimeTar(t *testing.T, headers []tar.Header, data [][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for i := range headers {
		if err := tw.WriteHeader(&headers[i]); err != nil {
			t.Fatal(err)
		}
		if len(data) > i {
			if _, err := tw.Write(data[i]); err != nil {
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
	return b.Bytes()
}

func testToolHTTP(t *testing.T, archive []byte) (devicetools.Artifact, *http.Client) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(archive) }))
	t.Cleanup(server.Close)
	sum := sha256.Sum256(archive)
	return devicetools.Artifact{URL: server.URL, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(archive))}, server.Client()
}

func privateToolSettings(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	old := filepath.Join(t.TempDir(), "previous-python")
	if err := os.WriteFile(old, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := devicetools.Configure(ID, true, old); err != nil {
		t.Fatal(err)
	}
	if err := configfile.Update(func(cfg map[string]json.RawMessage) error {
		cfg["unrelated"] = json.RawMessage(`{"keep":true}`)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return old
}

func readToolCalls(t *testing.T, log string) []toolCall {
	t.Helper()
	f, err := os.Open(log)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var calls []toolCall
	dec := json.NewDecoder(f)
	for {
		var c toolCall
		err := dec.Decode(&c)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		calls = append(calls, c)
	}
	return calls
}

func TestRuntimeFor(t *testing.T) {
	for _, platform := range []devicetools.Platform{{GOOS: "linux", GOARCH: "amd64"}, {GOOS: "linux", GOARCH: "arm64"}, {GOOS: "darwin", GOARCH: "arm64"}, {GOOS: "darwin", GOARCH: "amd64"}} {
		artifact, err := RuntimeFor(platform)
		if err != nil || len(artifact.SHA256) != 64 || artifact.Size <= 0 || artifact.Size > 128<<20 {
			t.Fatalf("runtime %v: %+v %v", platform, artifact, err)
		}
	}
	if _, err := RuntimeFor(devicetools.Platform{GOOS: "windows", GOARCH: "amd64"}); err == nil {
		t.Fatal("unsupported platform selected")
	}
}

func TestExtractRuntime(t *testing.T) {
	t.Run("relative links and licenses retained", func(t *testing.T) {
		archive := testRuntimeTar(t, []tar.Header{{Name: "python/bin/python3.13", Mode: 0755, Size: 3}, {Name: "python/bin/python3", Typeflag: tar.TypeSymlink, Linkname: "python3.13"}, {Name: "python/lib/LICENSE.txt", Mode: 0644, Size: 7}}, [][]byte{[]byte("exe"), nil, []byte("license")})
		file := filepath.Join(t.TempDir(), "runtime.tar.gz")
		os.WriteFile(file, archive, 0600)
		dest := t.TempDir()
		if err := extractRuntime(file, dest); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dest, "python/bin/python3"))
		if err != nil || string(data) != "exe" {
			t.Fatalf("runtime link: %q %v", data, err)
		}
		data, err = os.ReadFile(filepath.Join(dest, "python/lib/LICENSE.txt"))
		if err != nil || string(data) != "license" {
			t.Fatalf("license: %q %v", data, err)
		}
	})
	for _, tc := range []struct {
		name    string
		headers []tar.Header
	}{
		{"escape", []tar.Header{{Name: "python/../../outside", Size: 0}}},
		{"absolute", []tar.Header{{Name: "/python/file", Size: 0}}},
		{"link escape", []tar.Header{{Name: "python/link", Typeflag: tar.TypeSymlink, Linkname: "../../outside"}}},
		{"link parent", []tar.Header{{Name: "python/link", Typeflag: tar.TypeSymlink, Linkname: "bin"}, {Name: "python/link/file", Size: 0}}},
		{"fifo", []tar.Header{{Name: "python/fifo", Typeflag: tar.TypeFifo}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "bad.tar.gz")
			os.WriteFile(file, testRuntimeTar(t, tc.headers, nil), 0600)
			if err := extractRuntime(file, t.TempDir()); err == nil {
				t.Fatal("unsafe archive accepted")
			}
		})
	}
}

func TestInstall(t *testing.T) {
	t.Run("complete generation activates at its original absolute path", func(t *testing.T) {
		old := privateToolSettings(t)
		log := filepath.Join(t.TempDir(), "calls.jsonl")
		artifact, client := testToolHTTP(t, testToolArchive(t, "ok", log))
		python, err := install(context.Background(), client, artifact, "fixed==1 --hash=sha256:fixture\n")
		if err != nil {
			t.Fatal(err)
		}
		if resolved, err := Resolve(); err != nil || resolved != python {
			t.Fatalf("active: %s %v", resolved, err)
		}
		settings, err := devicetools.ReadSettings()
		if err != nil {
			t.Fatal(err)
		}
		if settings[ID].Path != "" || !strings.HasPrefix(settings[ID].Version, Version+"+") {
			t.Fatalf("activation: %+v", settings[ID])
		}
		if _, err := os.Stat(old); err != nil {
			t.Fatalf("previous path changed: %v", err)
		}
		cfg, _, err := configfile.Read()
		var unrelated struct{ Keep bool }
		decodeErr := json.Unmarshal(cfg["unrelated"], &unrelated)
		if err != nil || decodeErr != nil || !unrelated.Keep {
			t.Fatalf("unrelated config: %s %v %v", cfg["unrelated"], err, decodeErr)
		}
		root := filepath.Dir(filepath.Dir(python))
		if _, err := os.Stat(filepath.Join(root, ".install")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("install scratch remains: %v", err)
		}
		for _, file := range []string{"runtime/python/lib/python3.13/LICENSE.txt", "THIRD-PARTY-NOTICES.json", "requirements.txt"} {
			if _, err := os.Stat(filepath.Join(root, file)); err != nil {
				t.Fatal(file, err)
			}
		}
		calls := readToolCalls(t, log)
		if len(calls) != 4 {
			t.Fatalf("expected venv/download/offline-install/probe, got %d", len(calls))
		}
		if calls[0].Args[len(calls[0].Args)-1] != root {
			t.Fatal("venv was moved after creation")
		}
		for i, call := range calls {
			args := strings.Join(call.Args, " ")
			if i == 1 && (!strings.Contains(args, "--require-hashes") || !strings.Contains(args, "--only-binary=:all:")) {
				t.Fatal("download omitted package pins")
			}
			if i == 2 && (!strings.Contains(args, "--no-index") || !strings.Contains(args, "--require-hashes")) {
				t.Fatal("install is not offline and hash pinned")
			}
		}
	})
	for _, mode := range []string{"fail-venv", "fail-download", "fail-install", "fail-probe", "corrupt-runtime"} {
		t.Run(mode, func(t *testing.T) {
			old := privateToolSettings(t)
			log := filepath.Join(t.TempDir(), "calls.jsonl")
			artifact, client := testToolHTTP(t, testToolArchive(t, mode, log))
			if mode == "corrupt-runtime" {
				artifact.SHA256 = strings.Repeat("0", 64)
			}
			if _, err := install(context.Background(), client, artifact, "fixture"); err == nil {
				t.Fatal("failed generation activated")
			}
			if path, err := Resolve(); err != nil || path != old {
				t.Fatalf("previous activation lost: %s %v", path, err)
			}
			dir, _ := devicetools.DataDir()
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("failed generation remains: %d entries", len(entries))
			}
		})
	}
	for _, configured := range []bool{false, true} {
		name := "first installation remains invisible until activation"
		if configured {
			name = "cancelled pip preserves previous activation"
		}
		t.Run(name, func(t *testing.T) {
			var old string
			if configured {
				old = privateToolSettings(t)
			} else {
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				t.Setenv("XDG_DATA_HOME", t.TempDir())
			}
			log := filepath.Join(t.TempDir(), "calls.jsonl")
			artifact, client := testToolHTTP(t, testToolArchive(t, "hang-download", log))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := install(ctx, client, artifact, "fixture"); done <- err }()
			var calls []toolCall
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if data, err := os.ReadFile(log); err == nil && bytes.Count(data, []byte("\n")) >= 2 {
					calls = readToolCalls(t, log)
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("download did not start")
				}
			}
			path, resolveErr := Resolve()
			if configured && (resolveErr != nil || path != old) {
				t.Fatalf("incomplete install replaced active path: %q %v", path, resolveErr)
			}
			if !configured && (resolveErr == nil || path != "") {
				t.Fatalf("incomplete first install became visible: %q %v", path, resolveErr)
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled installer did not wait")
			}
			last := calls[len(calls)-1]
			if err := syscall.Kill(last.PID, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("installer process remains uid=%d pid=%d start=%s: %v", last.UID, last.PID, last.Start, err)
			}
			path, resolveErr = Resolve()
			if configured && (resolveErr != nil || path != old) {
				t.Fatalf("cancel replaced previous activation: %q %v", path, resolveErr)
			}
			if !configured && (resolveErr == nil || path != "") {
				t.Fatalf("cancel exposed first install: %q %v", path, resolveErr)
			}
			dir, _ := devicetools.DataDir()
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("cancelled generation remains: %d %v", len(entries), err)
			}
			t.Logf("cancelled installer reaped: uid=%d pid=%d start=%s", last.UID, last.PID, last.Start)
		})
	}
}

func TestValidate(t *testing.T) {
	for _, path := range []string{"relative-python", filepath.Join(t.TempDir(), "missing")} {
		if err := Validate(context.Background(), path); err == nil {
			t.Fatalf("invalid Python accepted: %s", path)
		}
	}
}
