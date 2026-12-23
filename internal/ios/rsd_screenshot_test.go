package ios

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"howett.net/plist"
	"loom/internal/configfile"
	"loom/internal/devicetools"
	"loom/internal/iosscreenshottools"
	"loom/internal/procid"
)

type rsdProcessRecord struct {
	Args  []string
	Env   []string
	Dir   string
	PID   int
	UID   int
	Start string
}

// Runs before TestMain's resource owner: this is the single process that the
// production runner owns, without another test watcher masquerading as a tool.
func rsdScreenshotTestProcess(args []string) int {
	if len(args) != 8 {
		return 91
	}
	mode, recordPath, call := args[0], args[1], args[2:]
	dir, _ := os.Getwd()
	record, _ := json.Marshal(rsdProcessRecord{Args: call, Env: os.Environ(), Dir: dir, PID: os.Getpid(), UID: os.Getuid(), Start: procid.Start(os.Getpid())})
	if mode == "hang-ignore" {
		signal.Ignore(os.Interrupt)
	}
	tmpPath := recordPath + ".tmp"
	if err := os.WriteFile(tmpPath, record, 0600); err != nil {
		return 92
	}
	if err := os.Rename(tmpPath, recordPath); err != nil {
		return 92
	}
	output := call[len(call)-1]
	switch mode {
	case "hang", "hang-ignore":
		time.Sleep(time.Hour)
	case "fail":
		fmt.Fprintln(os.Stderr, "DeveloperModeIsNotEnabledError")
		return 3
	case "stderr":
		fmt.Fprint(os.Stderr, strings.Repeat("x", 1<<20))
		return 4
	case "nooutput":
		return 0
	case "symlink":
		if err := os.Symlink(recordPath, output); err != nil {
			return 93
		}
	case "large":
		f, err := os.Create(output)
		if err != nil {
			return 94
		}
		err = f.Truncate((16 << 20) + 1)
		f.Close()
		if err != nil {
			return 95
		}
	case "bad":
		returnCode := os.WriteFile(output, []byte("not png"), 0600)
		if returnCode != nil {
			return 96
		}
	default:
		var data bytes.Buffer
		if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
			return 97
		}
		if err := os.WriteFile(output, data.Bytes(), 0600); err != nil {
			return 98
		}
	}
	return 0
}

func fakeRSDScreenshotPython(t *testing.T, mode string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	record := filepath.Join(dir, "process.json")
	path := filepath.Join(dir, "python3")
	text := "#!/bin/sh\nexec " + quote(exe) + " ios-rsd-test-helper " + quote(mode) + " " + quote(record) + " \"$@\"\n"
	if err := os.WriteFile(path, []byte(text), 0700); err != nil {
		t.Fatal(err)
	}
	return path, record
}

func configureRSDScreenshotTest(t *testing.T, python string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	if err := devicetools.Configure("ios-screenshot", true, python); err != nil {
		t.Fatal(err)
	}
}

func readRSDProcessRecord(t *testing.T, path string) rsdProcessRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record rsdProcessRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if record.UID != os.Getuid() || (procid.Supported() && record.Start == "") {
		t.Fatalf("missing owned helper identity: uid=%d pid=%d start=%q", record.UID, record.PID, record.Start)
	}
	t.Logf("RSD helper identity: uid=%d pid=%d start=%s scratch=%s", record.UID, record.PID, record.Start, record.Dir)
	return record
}

func TestRSDScreenshotVersion(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"17.4", true}, {"17.4.1", true}, {"26.6", true}, {"18.0", true},
		{"17.0", false}, {"17.3.9", false}, {"16.7", false}, {"", false},
		{"17", false}, {"17.4beta", false}, {"17.-4", false}, {"26.6.", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			if got := rsdScreenshotVersion(tc.value); got != tc.want {
				t.Fatalf("supported(%q)=%v want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestRSDScreenshotPython(t *testing.T) {
	t.Run("missing is actionable and does not install", func(t *testing.T) {
		configureRSDScreenshotTest(t, "")
		_, err := iosscreenshottools.Resolve()
		if err == nil || !strings.Contains(err.Error(), "11.52.1") || !strings.Contains(err.Error(), "不会自动安装") {
			t.Fatalf("missing dependency: %v", err)
		}
		dir, _ := iosscreenshottools.Spec().InstallDir()
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing tool was modified: %v", err)
		}
	})
	t.Run("configured and disabled", func(t *testing.T) {
		path, _ := fakeRSDScreenshotPython(t, "png")
		configureRSDScreenshotTest(t, path)
		if got, err := iosscreenshottools.Resolve(); err != nil || got != path {
			t.Fatalf("configured: %s %v", got, err)
		}
		if err := devicetools.Configure("ios-screenshot", false, path); err != nil {
			t.Fatal(err)
		}
		if _, err := iosscreenshottools.Resolve(); err == nil || !strings.Contains(err.Error(), "禁用") {
			t.Fatalf("disabled: %v", err)
		}
	})
	t.Run("managed version and stale configured path", func(t *testing.T) {
		configureRSDScreenshotTest(t, "")
		dir, err := iosscreenshottools.Spec().InstallDir()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "bin"), 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "bin", "python3")
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if got, err := iosscreenshottools.Resolve(); err != nil || got != path {
			t.Fatalf("managed: %s %v", got, err)
		}
		if err := devicetools.Configure("ios-screenshot", true, path); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := iosscreenshottools.Resolve(); err == nil {
			t.Fatal("nonexecutable configured path accepted")
		}
	})
	t.Run("explicit version has no silent fallback", func(t *testing.T) {
		configureRSDScreenshotTest(t, "")
		if err := configfile.Update(func(cfg map[string]json.RawMessage) error {
			cfg["deviceTools"] = json.RawMessage(`{"ios-screenshot":{"version":"1.0"}}`)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := iosscreenshottools.Resolve(); err == nil || !strings.Contains(err.Error(), "当前配置版本") {
			t.Fatalf("wrong version: %v", err)
		}
	})
}

func TestCaptureRSDScreenshot(t *testing.T) {
	device := Device{UDID: "selected-phone", Connection: "USB"}
	t.Run("PNG and exact authorized arguments", func(t *testing.T) {
		path, recordFile := fakeRSDScreenshotPython(t, "png")
		configureRSDScreenshotTest(t, path)
		t.Setenv("PYMOBILEDEVICE3_TUNNEL", "foreign-tunneld")
		t.Setenv("PYMOBILEDEVICE3_DEFAULT_FALLBACK", "native")
		t.Setenv("USBMUXD_SOCKET_ADDRESS", "/foreign.sock")
		t.Setenv("PYTHONPATH", "/foreign-python")
		socket := filepath.Join(t.TempDir(), "authorized.sock")
		data, err := captureRSDScreenshot(context.Background(), socket, device)
		if err != nil {
			t.Fatal(err)
		}
		_, _, w, h, err := NormalizeScreenshot(data)
		if err != nil || w != 2 || h != 3 {
			t.Fatalf("PNG: %dx%d %v", w, h, err)
		}
		record := readRSDProcessRecord(t, recordFile)
		if len(record.Args) != 6 || record.Args[0] != "-I" || record.Args[1] != "-c" || record.Args[2] != rsdScreenshotAdapter || record.Args[3] != device.UDID || record.Args[4] != socket {
			t.Fatalf("wrong arguments: %+v", record.Args)
		}
		env := strings.Join(record.Env, "\n")
		if !strings.Contains(env, "USBMUXD_SOCKET_ADDRESS="+socket) || strings.Contains(env, "foreign") || strings.Contains(env, "PYMOBILEDEVICE3_") || strings.Contains(env, "PYTHONPATH=") {
			t.Fatalf("unexpected transport environment: %s", env)
		}
		if _, err := os.Stat(record.Dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("screenshot scratch remains: %s %v", record.Dir, err)
		}
		if err := syscall.Kill(record.PID, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("helper not reaped: %d %v", record.PID, err)
		}
	})
	for _, mode := range []string{"bad", "symlink", "large", "nooutput", "fail", "stderr"} {
		t.Run(mode, func(t *testing.T) {
			path, recordFile := fakeRSDScreenshotPython(t, mode)
			configureRSDScreenshotTest(t, path)
			_, err := captureRSDScreenshot(context.Background(), "/authorized.sock", device)
			if err == nil {
				t.Fatal("invalid backend result accepted")
			}
			if mode == "stderr" && len(err.Error()) > 6000 {
				t.Fatalf("unbounded diagnostics: %d bytes", len(err.Error()))
			}
			record := readRSDProcessRecord(t, recordFile)
			if _, err := os.Stat(record.Dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed screenshot scratch remains: %v", err)
			}
		})
	}
	for _, mode := range []string{"hang", "hang-ignore"} {
		t.Run(mode, func(t *testing.T) {
			path, recordFile := fakeRSDScreenshotPython(t, mode)
			configureRSDScreenshotTest(t, path)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := captureRSDScreenshot(ctx, "/authorized.sock", device); done <- err }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(recordFile); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("helper did not start")
				}
				time.Sleep(5 * time.Millisecond)
			}
			record := readRSDProcessRecord(t, recordFile)
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel error: %v", err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("canceled helper was not waited")
			}
			if err := syscall.Kill(record.PID, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("canceled helper not reaped: %d %v", record.PID, err)
			}
			if _, err := os.Stat(record.Dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("canceled screenshot scratch remains: %v", err)
			}
		})
	}
	t.Run("reject network and ambiguous socket without spawning", func(t *testing.T) {
		path, recordFile := fakeRSDScreenshotPython(t, "png")
		configureRSDScreenshotTest(t, path)
		for _, tc := range []struct{ socket, connection string }{{"/authorized.sock", "Network"}, {"localhost:1234", "USB"}, {"relative.sock", "USB"}, {"/name:123", "USB"}} {
			_, err := captureRSDScreenshot(context.Background(), tc.socket, Device{UDID: "selected", Connection: tc.connection})
			if err == nil {
				t.Fatalf("accepted %+v", tc)
			}
		}
		if _, err := os.Stat(recordFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("helper spawned for invalid transport: %v", err)
		}
	})
}

// The real plist/usbmux and paired TLS path remains in front of the helper.
// The fake never substitutes Capture, StartSession or StartService.
func rsdScreenshotMux(t *testing.T, version, serviceError, sessionError string) (string, <-chan struct{}) {
	t.Helper()
	pair, identity := testPair(t)
	pairData, err := plist.Marshal(pair, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "mux.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	failures := make(chan error, 16)
	var workers sync.WaitGroup
	serve := func(conn net.Conn) error {
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		tag, body, err := readMuxMessage(conn)
		if err != nil {
			return err
		}
		req, err := parsePlist(body)
		if err != nil {
			return err
		}
		send := func(value PlistDict) error {
			body, err := marshalPlist(value)
			if err == nil {
				_, err = conn.Write(frameUsbmux(body, tag))
			}
			return err
		}
		switch req["MessageType"] {
		case "ListDevices":
			return send(PlistDict{"DeviceList": []any{PlistDict{"DeviceID": uint64(42), "Properties": PlistDict{"SerialNumber": "selected-phone", "ConnectionType": "USB"}}}})
		case "ReadPairRecord":
			if req["PairRecordID"] != "selected-phone" {
				return fmt.Errorf("wrong pair record")
			}
			return send(PlistDict{"PairRecordData": pairData})
		case "Connect":
			port := int(plistInt(req, "PortNumber"))
			if plistInt(req, "DeviceID") != 42 || ((port&255)<<8|port>>8) != lockdownPort {
				return fmt.Errorf("wrong selected device/port")
			}
			if err := send(PlistDict{"Number": uint64(0)}); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected mux operation: %v", req["MessageType"])
		}
		for _, response := range []PlistDict{{"Type": "com.apple.mobile.lockdown"}, {"SessionID": "session", "EnableSessionSSL": true}} {
			value, err := readServicePlist(conn)
			if err != nil {
				return err
			}
			request := value.(map[string]any)
			if response["Type"] != nil && request["Request"] != "QueryType" {
				return fmt.Errorf("missing QueryType")
			}
			if response["SessionID"] != nil {
				if request["Request"] != "StartSession" || request["HostID"] != "host-id" || request["SystemBUID"] != "system-buid" {
					return fmt.Errorf("missing paired session")
				}
				if sessionError != "" {
					return writeServicePlist(conn, PlistDict{"Error": sessionError})
				}
			}
			if err := writeServicePlist(conn, response); err != nil {
				return err
			}
		}
		secure := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{identity}, MinVersion: tls.VersionTLS12})
		if err := secure.Handshake(); err != nil {
			return err
		}
		value, err := readServicePlist(secure)
		if err != nil {
			return err
		}
		if value.(map[string]any)["Service"] != screenshotrService {
			return fmt.Errorf("wrong legacy service")
		}
		if err := writeServicePlist(secure, PlistDict{"Error": serviceError}); err != nil {
			return err
		}
		if serviceError == "InvalidService" {
			value, err = readServicePlist(secure)
			if err != nil {
				return err
			}
			if value.(map[string]any)["Request"] != "GetValue" {
				return fmt.Errorf("missing ProductVersion lookup")
			}
			if err := writeServicePlist(secure, PlistDict{"Value": PlistDict{"ProductVersion": version}}); err != nil {
				return err
			}
		}
		_, err = io.Copy(io.Discard, secure)
		close(closed)
		return err
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				if err := serve(conn); err != nil {
					failures <- err
				}
			}()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		workers.Wait()
		close(failures)
		for err := range failures {
			t.Error(err)
		}
	})
	return socket, closed
}

func TestScreenshotCaptureRSD(t *testing.T) {
	for _, version := range []string{"17.4", "26.6"} {
		t.Run(version, func(t *testing.T) {
			python, recordFile := fakeRSDScreenshotPython(t, "png")
			configureRSDScreenshotTest(t, python)
			socket, closed := rsdScreenshotMux(t, version, "InvalidService", "")
			data, err := NewScreenshotClient(socket).Capture(context.Background(), "selected-phone")
			if err != nil {
				t.Fatal(err)
			}
			_, _, w, h, err := NormalizeScreenshot(data)
			if err != nil || w != 2 || h != 3 {
				t.Fatalf("modern screenshot: %dx%d %v", w, h, err)
			}
			record := readRSDProcessRecord(t, recordFile)
			if record.Args[3] != "selected-phone" || record.Args[4] != socket {
				t.Fatalf("selected device changed: %+v", record.Args)
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("old paired session not closed")
			}
		})
	}
	for _, tc := range []struct{ name, version, serviceError, sessionError string }{
		{"old iOS", "16.7", "InvalidService", ""}, {"pre17.4", "17.3", "InvalidService", ""},
		{"unknown version", "", "InvalidService", ""}, {"locked", "26.6", "PasswordProtected", ""},
		{"invalid pairing", "26.6", "InvalidService", "InvalidHostID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			python, recordFile := fakeRSDScreenshotPython(t, "png")
			configureRSDScreenshotTest(t, python)
			socket, _ := rsdScreenshotMux(t, tc.version, tc.serviceError, tc.sessionError)
			if _, err := NewScreenshotClient(socket).Capture(context.Background(), "selected-phone"); err == nil {
				t.Fatal("unsupported or unauthorized capture succeeded")
			}
			if _, err := os.Stat(recordFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("backend started after blocked legacy session: %v", err)
			}
		})
	}
}
