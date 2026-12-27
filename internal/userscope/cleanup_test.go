package userscope

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestScopeCleanupOffline(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux cgroup fixtures")
	}
	const unit = "argo-task-fixture-r0.scope"
	for _, v1 := range []bool{false, true} {
		t.Run(fmt.Sprintf("v1=%v", v1), func(t *testing.T) {
			base := t.TempDir()
			write := func(path, value string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			mnt := filepath.Join(base, "cg space")
			cg := user + unit
			dir := filepath.Join(mnt, cg)
			oldProc, oldControl := procDir, scopeControl
			procDir = filepath.Join(base, "proc")
			t.Cleanup(func() { procDir, scopeControl = oldProc, oldControl })
			fsType, super, line := "cgroup2", "rw", "0::"+user+"observer.scope\n"
			if v1 {
				fsType, super, line = "cgroup", "rw,name=systemd", "1:name=systemd:"+user+"observer.scope\n0::/\n"
			}
			write(procDir+"/self/cgroup", line)
			write(procDir+"/self/mountinfo", fmt.Sprintf("30 29 0:26 / %s rw - %s cgroup %s\n", strings.ReplaceAll(mnt, " ", `\040`), fsType, super))
			write(dir+"/cgroup.procs", "")
			write(dir+"/nested/cgroup.procs", "200\n") // original PID/PGID is already gone
			write(filepath.Join(mnt, user, "argo-task-other-r0.scope/cgroup.procs"), "300\n")
			var calls [][]string
			scopeControl = func(_ context.Context, args ...string) ([]byte, error) {
				calls = append(calls, args)
				return []byte("LoadState=loaded\nActiveState=active\nControlGroup=" + cg + "\nInvocationID=fixture-invocation\n"), nil
			}
			s, err := Open(context.Background(), unit)
			if err != nil || s == nil {
				t.Fatalf("Open = %v, %v", s, err)
			}
			if s.Unit() != unit || s.ControlGroup() != cg || s.InvocationID() != "fixture-invocation" {
				t.Fatalf("scope identity = unit %q control %q invocation %q", s.Unit(), s.ControlGroup(), s.InvocationID())
			}
			if alive, err := s.Populated(); err != nil || !alive {
				t.Fatalf("nested population = %v, %v", alive, err)
			}
			want := [][]string{
				{"show", "--property=LoadState,ActiveState,ControlGroup,InvocationID", "--", unit},
			}
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("scope targets = %v", calls)
			}
			scopeControl = func(context.Context, ...string) ([]byte, error) {
				t.Fatal("population observation contacted the manager again")
				return nil, nil
			}
			write(dir+"/nested/cgroup.procs", "")
			if alive, err := s.Populated(); err != nil || alive {
				t.Fatalf("empty scope included another task: %v, %v", alive, err)
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if alive, err := s.Populated(); err != nil || alive {
				t.Fatalf("collection race = %v, %v", alive, err)
			}
		})
	}
}

func TestScopeCleanupResolutionOffline(t *testing.T) {
	old := scopeControl
	t.Cleanup(func() { scopeControl = old })
	if runtime.GOOS != "linux" {
		scopeControl = func(context.Context, ...string) ([]byte, error) {
			t.Fatal("non-Linux invoked systemctl")
			return nil, nil
		}
		if s, err := Open(context.Background(), "argo-task-fixture-r0.scope"); err != nil || s != nil {
			t.Fatalf("non-Linux = %v, %v", s, err)
		}
		return
	}
	for _, tc := range []struct {
		name, unit, output string
		commandErr         error
		wantError          bool
		wantCalls          int
	}{
		{"missing", "argo-task-fixture-r0.scope", "LoadState=not-found\nActiveState=inactive\nControlGroup=\n", nil, false, 1},
		{"inactive", "argo-task-fixture-r0.scope", "LoadState=loaded\nActiveState=inactive\nControlGroup=\n", nil, false, 1},
		{"unavailable", "argo-task-fixture-r0.scope", "", errors.New("no bus"), true, 1},
		{"empty reply", "argo-task-fixture-r0.scope", "", nil, true, 1},
		{"wrong cgroup", "argo-task-fixture-r0.scope", "LoadState=loaded\nActiveState=active\nControlGroup=" + user + "argo-task-other-r0.scope\n", nil, true, 1},
		{"active without cgroup", "argo-task-fixture-r0.scope", "LoadState=loaded\nActiveState=active\nControlGroup=\n", nil, true, 1},
		{"glob", "argo-task-*.scope", "", nil, true, 0},
		{"path", "../argo-task-fixture-r0.scope", "", nil, true, 0},
		{"option", "--all.scope", "", nil, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			scopeControl = func(context.Context, ...string) ([]byte, error) { calls++; return []byte(tc.output), tc.commandErr }
			s, err := Open(context.Background(), tc.unit)
			if (err != nil) != tc.wantError || s != nil || calls != tc.wantCalls {
				t.Fatalf("Open = %v, %v, %d calls", s, err, calls)
			}
		})
	}
}
