package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"loom/internal/fetch"
	"loom/internal/procid"
)

func TestForegroundServeAfterLinkSwitch(t *testing.T) {
	if isolate(t) {
		return
	}
	m := newOldMachine(t, false)
	// Use a real process image without opening a listener.
	old := filepath.Join(m.version, "argo")
	src := filepath.Join(m.base, "serve.go")
	m.write(src, `package main
import ("os"; "time")
func main() {
	if os.Args[1] == "serve" {
		time.Sleep(time.Hour)
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "version" && os.Args[2] == "--json" {
		os.Stdout.WriteString("{\"version\":\"1.0.9\",\"commit\":\"old\",\"build\":109,\"ptyd\":1}")
	}
}
`, 0600)
	if out, err := exec.Command(goTool(t), "build", "-o", old, src).CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v %s", err, out)
	}
	m.symlink(old, m.layout.Link)
	pid := startFakeLoomd(t, m.layout.Link, "serve").Process.Pid
	start := procid.Start(pid)
	pidPath, err := pidFile()
	if err != nil {
		t.Fatal(err)
	}
	m.write(pidPath, fmt.Sprintln(pid, defaultPort, start), 0600)
	m.write(filepath.Join(m.state, "loomd.exec"), old+"\n", 0600)
	next := updateBuild("1.0.10", 110, updateCommit)
	binary := updateFile(t, next)
	// Both argv[0] and the recorded path now name the newer build.
	m.symlink(binary, m.layout.Link)
	m.symlink(binary, old)

	t.Run("explicit link", func(t *testing.T) {
		// Two links to the same image switch independently. Only a parent
		// directory alias still names the supervisor's rollback entry.
		alias := filepath.Join(m.base, "bin-alias")
		m.symlink(filepath.Dir(m.layout.Link), alias)
		r := updateJSON(t, "--check", "--binary", binary, "--link", filepath.Join(alias, "argo"))
		if r.Status != "available" || r.Link != m.layout.Link || r.Current.Build != 109 {
			t.Fatalf("lost the running instance: %+v", r)
		}
		other := filepath.Join(m.base, "private", "argo")
		m.symlink(binary, other)
		for _, check := range []bool{true, false} {
			_, err := updateArgo(t.Context(), binary, other, check)
			if err == nil || !strings.Contains(err.Error(), other) || !strings.Contains(err.Error(), m.layout.Link) {
				t.Fatalf("wrong link diagnostic (check=%v): %v", check, err)
			}
		}
	})

	t.Run("status", func(t *testing.T) {
		out, err := capture(t, func() error { return statusCommand([]string{"--json"}) })
		var v statusView
		if err != nil || json.Unmarshal([]byte(out), &v) != nil || !v.Serve.Verified || !v.Serve.Running ||
			v.Serve.Mode != "default" || v.Serve.PID != pid || v.Serve.Version != "1.0.9" || v.Serve.Build != 109 || v.Serve.Commit != "old" {
			t.Errorf("status --json: %s %v", out, err)
		}
		out, err = capture(t, func() error { return statusCommand(nil) })
		if err != nil || !strings.Contains(out, "1.0.9") || !strings.Contains(out, "build 109") || strings.Contains(out, next.Version) {
			t.Errorf("status: %s %v", out, err)
		}
	})
	t.Run("check only", func(t *testing.T) {
		manifest := fmt.Sprintf(`{"version":"%s","build":%d,"commit":"%s","sha256":{"%s":"%s"}}`,
			next.Version, next.Build, next.Commit, runtime.GOARCH, strings.Repeat("a", 64))
		client := fetch.Client
		t.Cleanup(func() { fetch.Client = client })
		requests := 0
		fetch.Client = func(func(*http.Request) (*url.URL, error)) *http.Client {
			return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.Method != "GET" || filepath.Base(req.URL.Path) != "argo-linux.json" {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(manifest))}, nil
			})}
		}
		r := updateJSON(t, "--check")
		if requests != 1 || r.Status != "available" || !r.Available || r.Restarted || r.Current.Build != 109 || r.Target != versionOf(next) {
			t.Fatalf("check: %+v, requests=%d", r, requests)
		}
		if _, err := updateArgo(t.Context(), binary, "", false); err == nil || !strings.Contains(err.Error(), "未受看护") {
			t.Fatalf("foreground update: %v", err)
		}
		if !sameFile(m.layout.Link, binary) || processGone(pid, start) {
			t.Fatal("changed link or running serve")
		}
	})
	for name, record := range map[string]string{
		"stale identity": fmt.Sprintf("%d %d stale\n", pid, defaultPort),
		"invalid port":   fmt.Sprintf("%d 0 %s\n", pid, start),
	} {
		t.Run(name, func(t *testing.T) {
			m.write(pidPath, record, 0600)
			if v := buildStatus().Serve; v.Verified || v.Version != "" || v.Build != 0 {
				t.Errorf("reported version for invalid record: %+v", v)
			}
			if _, err := updateArgo(t.Context(), binary, "", true); err == nil {
				t.Fatal("check accepted an invalid record")
			}
		})
	}
}
