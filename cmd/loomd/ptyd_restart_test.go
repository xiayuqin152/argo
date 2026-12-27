package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"loom/internal/preflight"
	"loom/internal/procid"
	"loom/internal/ptyd"
)

type ptydRestartFixture struct {
	ops     ptydRestartOps
	snap    ptydRestartSnapshot
	winner  ptydRestartSnapshot
	build   ptydRestartBinary
	clock   time.Time
	events  []string
	spawned bool
}

func newPTYDRestartFixture() *ptydRestartFixture {
	f := &ptydRestartFixture{
		snap:   ptydRestartSnapshot{Daemon: ptydRestartIdentity{PID: 101, Start: "old-generation", Image: "/old/argo"}},
		winner: ptydRestartSnapshot{Daemon: ptydRestartIdentity{PID: 202, Start: "new-generation", Image: "/candidate/argo"}},
		build:  ptydRestartBinary{Path: "/candidate/argo", Digest: "candidate-sha256", Target: preflight.Target{Version: "1.0.test", Commit: "candidate", Build: 4433, PTYD: 1}},
		clock:  time.Unix(1800000000, 0),
	}
	f.ops = ptydRestartOps{
		inspect: func() (ptydRestartSnapshot, error) {
			if f.spawned {
				return f.winner, nil
			}
			return f.snap, nil
		},
		binary: func(string) (ptydRestartBinary, error) { return f.build, nil },
		runningBinary: func(d ptydRestartIdentity) (ptydRestartBinary, error) {
			if d != f.winner.Daemon {
				return ptydRestartBinary{}, errors.New("unknown process")
			}
			return f.build, nil
		},
		readable: func(preflight.Target) error { return nil },
		inside:   func(ptydRestartSnapshot) bool { return false },
		stop: func(d ptydRestartIdentity) error {
			f.events = append(f.events, fmt.Sprintf("stop:%d/%s", d.PID, d.Start))
			return nil
		},
		spawn: func(path string) error {
			f.events = append(f.events, "spawn:"+path)
			f.spawned = true
			return nil
		},
		now:   func() time.Time { return f.clock },
		pause: func() { f.clock = f.clock.Add(time.Second) },
	}
	return f
}

func (f *ptydRestartFixture) preview(t *testing.T) string {
	t.Helper()
	var out bytes.Buffer
	if err := restartPTYD(f.build.Path, "", &out, f.ops); err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`--confirm-restart ([0-9]+\.[a-f0-9]{12})`).FindStringSubmatch(out.String())
	if len(m) != 2 || len(f.events) != 0 || !strings.Contains(out.String(), "将结束这个终端服务的全部终端，包括确认期间新建的终端") {
		t.Fatalf("preview effects=%v output=%s", f.events, out.String())
	}
	return m[1]
}

func TestRestartPTYD(t *testing.T) {
	t.Run("empty daemon previews and requires explicit instance confirmation", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		var out bytes.Buffer
		if err := restartPTYD(f.build.Path, code, &out, f.ops); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(f.events, []string{"stop:101/old-generation", "spawn:/candidate/argo"}) || !strings.Contains(out.String(), "ptyd 重启完成") || !strings.Contains(out.String(), "当前终端 0 个") {
			t.Fatalf("events=%v output=%s", f.events, out.String())
		}
	})
	for _, name := range []string{"target_changed_after_stop", "target_unverifiable_after_stop"} {
		t.Run(name, func(t *testing.T) {
			f := newPTYDRestartFixture()
			code := f.preview(t)
			stopped := false
			stop := f.ops.stop
			f.ops.stop = func(d ptydRestartIdentity) error {
				if err := stop(d); err != nil {
					return err
				}
				stopped = true
				return nil
			}
			probeErr := errors.New("candidate cannot be read")
			f.ops.binary = func(string) (ptydRestartBinary, error) {
				b := f.build
				if stopped {
					if name == "target_unverifiable_after_stop" {
						return ptydRestartBinary{}, probeErr
					}
					// Same path/version/build: the full key must also bind bytes.
					b.Digest = "changed-bytes-with-same-version"
				}
				return b, nil
			}
			var out bytes.Buffer
			err := restartPTYD(f.build.Path, code, &out, f.ops)
			if err == nil || !strings.Contains(err.Error(), "旧终端服务已停止") || !strings.Contains(err.Error(), "未启动") || f.spawned ||
				!reflect.DeepEqual(f.events, []string{"stop:101/old-generation"}) || strings.Contains(out.String(), "重启完成") {
				t.Fatalf("err=%v effects=%v output=%s", err, f.events, out.String())
			}
			if name == "target_changed_after_stop" && !strings.Contains(err.Error(), "目标程序已变化") {
				t.Fatalf("missing changed-target explanation: %v", err)
			}
			if name == "target_unverifiable_after_stop" && (!errors.Is(err, probeErr) || !strings.Contains(err.Error(), "目标程序无法核验")) {
				t.Fatalf("missing probe failure: %v", err)
			}
		})
	}
	t.Run("three terminals preview then confirm without task or user-state changes", func(t *testing.T) {
		f := newPTYDRestartFixture()
		for i := 1; i <= 3; i++ {
			f.snap.Terminals = append(f.snap.Terminals, ptyd.Info{ID: fmt.Sprintf("t%d", i), Alive: true})
		}
		root := t.TempDir()
		paths := []string{"tasks/exact-execution/status.json", "ledger/user.json", "tabs/user.json"}
		for _, p := range paths {
			path := filepath.Join(root, p)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("unchanged"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		code := f.preview(t)
		var out bytes.Buffer
		if err := restartPTYD(f.build.Path, code, &out, f.ops); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"t1", "t2", "t3"} {
			if !strings.Contains(out.String(), `id="`+id+`" alive=true`) {
				t.Fatalf("missing %s: %s", id, out.String())
			}
		}
		for _, p := range paths {
			b, err := os.ReadFile(filepath.Join(root, p))
			if err != nil || string(b) != "unchanged" {
				t.Fatalf("changed %s: %s %v", p, b, err)
			}
		}
		if !reflect.DeepEqual(f.events, []string{"stop:101/old-generation", "spawn:/candidate/argo"}) {
			t.Fatal(f.events)
		}
	})
	t.Run("list changes remain inside the explicitly confirmed whole service", func(t *testing.T) {
		f := newPTYDRestartFixture()
		f.snap.Terminals = []ptyd.Info{{ID: "before", Alive: true}}
		code := f.preview(t)
		f.snap.Terminals = append(f.snap.Terminals, ptyd.Info{ID: "created-during-confirmation", Alive: true})
		var out bytes.Buffer
		if err := restartPTYD(f.build.Path, code, &out, f.ops); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), `id="created-during-confirmation"`) || len(f.events) != 2 {
			t.Fatalf("%v %s", f.events, out.String())
		}
	})
	t.Run("changed daemon incarnation rejects preview code", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		f.snap.Daemon.Start = "reused-pid"
		var out bytes.Buffer
		if err := restartPTYD(f.build.Path, code, &out, f.ops); err == nil || !strings.Contains(err.Error(), "确认已失效") || len(f.events) != 0 {
			t.Fatalf("err=%v effects=%v", err, f.events)
		}
	})
	t.Run("daemon changes between confirmation and stop", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		reads := 0
		f.ops.inspect = func() (ptydRestartSnapshot, error) {
			reads++
			s := f.snap
			if reads == 2 {
				s.Daemon.PID++
			}
			return s, nil
		}
		if err := restartPTYD(f.build.Path, code, &bytes.Buffer{}, f.ops); err == nil || !strings.Contains(err.Error(), "实例在确认后改变") || len(f.events) != 0 {
			t.Fatalf("err=%v effects=%v", err, f.events)
		}
	})
	t.Run("unverified pid cannot reach stop", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		f.ops.inspect = func() (ptydRestartSnapshot, error) {
			_, err := checkedPTYDRestartIdentity(101, procid.Info{PID: 101, UID: uint32(os.Getuid()), Start: "s"}, "/usr/bin/sleep", []string{"argo", "ptyd"}, "s")
			return ptydRestartSnapshot{}, err
		}
		if err := restartPTYD(f.build.Path, code, &bytes.Buffer{}, f.ops); err == nil || len(f.events) != 0 {
			t.Fatalf("err=%v effects=%v", err, f.events)
		}
	})
	t.Run("caller inside old service is refused before any stop", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		f.ops.inside = func(ptydRestartSnapshot) bool { return true }
		if err := restartPTYD(f.build.Path, code, &bytes.Buffer{}, f.ops); err == nil || !strings.Contains(err.Error(), "之外") || len(f.events) != 0 {
			t.Fatalf("err=%v effects=%v", err, f.events)
		}
	})
	t.Run("stop failure never starts or reports new build", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		f.ops.stop = func(ptydRestartIdentity) error {
			f.events = append(f.events, "stop-failed")
			return errors.New("30 秒内没有退出")
		}
		var out bytes.Buffer
		if err := restartPTYD(f.build.Path, code, &out, f.ops); err == nil || !strings.Contains(err.Error(), "停止旧 ptyd 失败") || !reflect.DeepEqual(f.events, []string{"stop-failed"}) || strings.Contains(out.String(), "重启完成") {
			t.Fatalf("err=%v effects=%v output=%s", err, f.events, out.String())
		}
	})
	t.Run("spawn failure says old daemon stopped and retains failure", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		f.ops.spawn = func(string) error {
			f.events = append(f.events, "spawn-failed")
			return errors.New("permission denied")
		}
		var out bytes.Buffer
		if err := restartPTYD(f.build.Path, code, &out, f.ops); err == nil || !strings.Contains(err.Error(), "旧 ptyd 已停止，启动目标 binary 失败") || strings.Contains(out.String(), "重启完成") || !reflect.DeepEqual(f.events, []string{"stop:101/old-generation", "spawn-failed"}) {
			t.Fatalf("err=%v effects=%v output=%s", err, f.events, out.String())
		}
	})
	t.Run("readback timeout is failure", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		inspect := f.ops.inspect
		f.ops.inspect = func() (ptydRestartSnapshot, error) {
			if f.spawned {
				return ptydRestartSnapshot{}, errors.New("fake daemon not listening")
			}
			return inspect()
		}
		var out bytes.Buffer
		if err := restartPTYD(f.build.Path, code, &out, f.ops); err == nil || !strings.Contains(err.Error(), "10秒") || strings.Contains(out.String(), "重启完成") {
			t.Fatalf("err=%v output=%s", err, out.String())
		}
	})
	t.Run("unknown actual version is failure", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		f.ops.runningBinary = func(ptydRestartIdentity) (ptydRestartBinary, error) {
			return ptydRestartBinary{}, errors.New("running image no longer matches file")
		}
		var out bytes.Buffer
		if err := restartPTYD(f.build.Path, code, &out, f.ops); err == nil || !strings.Contains(err.Error(), "实际版本无法验证") || strings.Contains(out.String(), "重启完成") || len(f.events) != 2 {
			t.Fatalf("err=%v effects=%v output=%s", err, f.events, out.String())
		}
	})
	t.Run("serve competitor reports its actual binary and is never stopped", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		f.winner.Daemon.Image = "/serve-old/argo"
		f.ops.runningBinary = func(ptydRestartIdentity) (ptydRestartBinary, error) {
			actual := f.build
			actual.Path, actual.Target.Version, actual.Target.Build = "/serve-old/argo", "old", 4429
			return actual, nil
		}
		var out bytes.Buffer
		if err := restartPTYD(f.build.Path, code, &out, f.ops); err == nil || !strings.Contains(err.Error(), `/serve-old/argo`) || !strings.Contains(err.Error(), `version="old"`) || strings.Contains(out.String(), "重启完成") || len(f.events) != 2 {
			t.Fatalf("err=%v effects=%v output=%s", err, f.events, out.String())
		}
	})
	t.Run("unreadable state fails before stopping", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		f.ops.readable = func(preflight.Target) error { return errors.New("unreadable state") }
		if err := restartPTYD(f.build.Path, code, &bytes.Buffer{}, f.ops); err == nil || len(f.events) != 0 {
			t.Fatalf("err=%v effects=%v", err, f.events)
		}
	})
	t.Run("selected binary changes during execution validation", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		reads := 0
		f.ops.binary = func(string) (ptydRestartBinary, error) {
			reads++
			b := f.build
			if reads == 2 {
				b.Digest = "different-file"
			}
			return b, nil
		}
		if err := restartPTYD(f.build.Path, code, &bytes.Buffer{}, f.ops); err == nil || len(f.events) != 0 {
			t.Fatalf("err=%v effects=%v", err, f.events)
		}
	})
	t.Run("confirmation expiring during final state check cannot stop", func(t *testing.T) {
		f := newPTYDRestartFixture()
		code := f.preview(t)
		checks := 0
		f.ops.readable = func(preflight.Target) error {
			checks++
			if checks == 2 {
				f.clock = f.clock.Add(ptydRestartTTL)
			}
			return nil
		}
		if err := restartPTYD(f.build.Path, code, &bytes.Buffer{}, f.ops); err == nil || !strings.Contains(err.Error(), "确认已失效") || len(f.events) != 0 {
			t.Fatalf("err=%v effects=%v", err, f.events)
		}
	})
	t.Run("lossless mode previews detach-shutdown allows inside caller and uses 20s verifyWait", func(t *testing.T) {
		f := newPTYDRestartFixture()
		f.snap.Lossless = true
		f.ops.inside = func(ptydRestartSnapshot) bool { return true }
		var previewOut bytes.Buffer
		if err := restartPTYD(f.build.Path, "", &previewOut, f.ops); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(previewOut.String(), "支持无损热交接（detach-shutdown）") {
			t.Fatalf("missing lossless preview text: %s", previewOut.String())
		}
		m := regexp.MustCompile(`--confirm-restart ([0-9]+\.[a-f0-9]{12})`).FindStringSubmatch(previewOut.String())
		if len(m) != 2 {
			t.Fatalf("missing confirm code: %s", previewOut.String())
		}
		// Succeeds when winner comes up at +15s (> 10s legacy timeout, < 20s lossless timeout).
		waited := 0
		f.ops.inspect = func() (ptydRestartSnapshot, error) {
			if f.spawned {
				waited++
				if waited < 15 {
					return ptydRestartSnapshot{}, errors.New("still readopting 20 terminals")
				}
				return f.winner, nil
			}
			return f.snap, nil
		}
		var runOut bytes.Buffer
		if err := restartPTYD(f.build.Path, m[1], &runOut, f.ops); err != nil {
			t.Fatalf("lossless restart failed at 15s: %v", err)
		}
		if !strings.Contains(runOut.String(), "ptyd 重启完成") {
			t.Fatalf("unexpected lossless output: %s", runOut.String())
		}
	})
}

func TestCheckPTYDRestartCode(t *testing.T) {
	f := newPTYDRestartFixture()
	code := f.preview(t)
	if err := checkPTYDRestartCode(code, f.snap.Daemon, f.build, f.clock); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"expired", "binary", "pid", "start", "image", "force", "long-lived"} {
		t.Run(name, func(t *testing.T) {
			d, b, now, token := f.snap.Daemon, f.build, f.clock, code
			switch name {
			case "expired":
				now = now.Add(ptydRestartTTL)
			case "binary":
				b.Digest = "changed"
			case "pid":
				d.PID++
			case "start":
				d.Start = "changed"
			case "image":
				d.Image = "/changed/argo"
			case "force":
				token = "force"
			case "long-lived":
				token = ptydRestartCode(d, b, now.Add(24*time.Hour).Unix())
			}
			if err := checkPTYDRestartCode(token, d, b, now); err == nil {
				t.Fatalf("accepted %s", name)
			}
		})
	}
}

func TestCheckedPTYDRestartIdentity(t *testing.T) {
	good := procid.Info{PID: 101, UID: uint32(os.Getuid()), Start: "start"}
	if d, err := checkedPTYDRestartIdentity(101, good, "/old/argo", []string{"ignored-argv0", "ptyd"}, "start"); err != nil || d.Start != "start" {
		t.Fatalf("%+v %v", d, err)
	}
	for _, name := range []string{"uid", "pid", "start", "zombie", "not-daemon", "restart-cli"} {
		t.Run(name, func(t *testing.T) {
			st, args, last := good, []string{"argo", "ptyd"}, "start"
			switch name {
			case "uid":
				st.UID++
			case "pid":
				st.PID++
			case "start":
				last = "reused"
			case "zombie":
				st.Zombie = true
			case "not-daemon":
				args[1] = "serve"
			case "restart-cli":
				args = append(args, "restart")
			}
			if _, err := checkedPTYDRestartIdentity(101, st, "/old/argo", args, last); err == nil {
				t.Fatalf("accepted %s", name)
			}
		})
	}
}

func TestPTYDRestartCallerInside(t *testing.T) {
	s := ptydRestartSnapshot{Daemon: ptydRestartIdentity{PID: 101}, Terminals: []ptyd.Info{{ID: "owned", PID: 201, Alive: true}}}
	for _, tc := range []struct {
		name, tid string
		root      int
		want      bool
	}{
		{"daemon ancestry", "", 101, true},
		{"reparented terminal shell", "", 201, true},
		{"terminal environment", "owned", 0, true},
		{"external terminal", "unrelated", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := func(root, caller int) bool { return root == tc.root && caller == 301 }
			if got := ptydRestartCallerInside(s, tc.tid, 301, tree); got != tc.want {
				t.Fatalf("inside=%v want=%v", got, tc.want)
			}
		})
	}
}

func TestProbePTYDRestartBinary(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		want         bool
	}{
		{"valid old version command", `{"version":"fixture","commit":"fake","build":9,"ptyd":1}`, true},
		{"unsupported protocol", `{"version":"fixture","ptyd":2}`, false},
		{"unreported version", `{"ptyd":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "argo")
			body := "#!/bin/sh\n[ \"$1\" = version ] && [ \"$2\" = --json ] || exit 2\nprintf '%s\\n' '" + tc.output + "'\n"
			if err := os.WriteFile(path, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			b, err := probePTYDRestartBinary(path)
			if (err == nil) != tc.want {
				t.Fatalf("got %+v err=%v want success=%v", b, err, tc.want)
			}
			if tc.want {
				digest := sha256.Sum256([]byte(body))
				if b.Digest != fmt.Sprintf("%x", digest) || b.Target.Version != "fixture" {
					t.Fatalf("%+v", b)
				}
			}
		})
	}
}

func TestPTYDCLICommand(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"restart", "--help"}} {
		var out bytes.Buffer
		if err := ptydCLICommand(args, &out); !errors.Is(err, flag.ErrHelp) || !strings.Contains(out.String(), "including every terminal created") {
			t.Fatalf("help=%q err=%v", out.String(), err)
		}
	}
	if err := ptydCLICommand([]string{"unsupported"}, &bytes.Buffer{}); commandExitCode(err) != 2 {
		t.Fatalf("bad command: %v", err)
	}
	if err := ptydCLICommand([]string{"restart", "--force"}, &bytes.Buffer{}); commandExitCode(err) != 2 {
		t.Fatalf("force flag: %v", err)
	}
	t.Run("default dependency construction does not create state", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "absent-state")
		t.Setenv("XDG_STATE_HOME", root)
		ops, err := newPTYDRestartOps()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ops.inspect(); err == nil {
			t.Fatal("missing fixture socket unexpectedly answered")
		}
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preview created state: %v", err)
		}
	})
}
