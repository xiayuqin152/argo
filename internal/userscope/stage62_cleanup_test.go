package userscope

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"syscall"
	"testing"
)

func TestStage62UnitExistsOffline(t *testing.T) {
	old := scopeControl
	t.Cleanup(func() { scopeControl = old })
	if runtime.GOOS != "linux" {
		scopeControl = func(context.Context, ...string) ([]byte, error) {
			t.Fatal("non-Linux queried systemctl")
			return nil, nil
		}
		if exists, err := UnitExists(context.Background(), "argo-task-fixture-r0.scope"); err != nil || exists {
			t.Fatalf("non-Linux UnitExists = %v, %v", exists, err)
		}
		return
	}
	for _, tc := range []struct {
		name    string
		unit    string
		output  string
		cmdErr  error
		want    bool
		wantErr bool
		calls   int
	}{
		{"missing", "argo-task-fixture-r0.scope", "LoadState=not-found\n", nil, false, false, 1},
		{"loaded", "argo-task-fixture-r0.scope", "LoadState=loaded\n", nil, true, false, 1},
		{"inactive still loaded", "argo-task-fixture-r0.scope", "LoadState=loaded\nActiveState=inactive\n", nil, true, false, 1},
		{"unavailable", "argo-task-fixture-r0.scope", "", errors.New("no bus"), false, true, 1},
		{"empty reply", "argo-task-fixture-r0.scope", "", nil, false, true, 1},
		{"glob", "argo-task-*.scope", "", nil, false, true, 0},
		{"path", "../argo-task-fixture-r0.scope", "", nil, false, true, 0},
		{"option", "--all.scope", "", nil, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			scopeControl = func(_ context.Context, args ...string) ([]byte, error) {
				calls++
				want := []string{"show", "--property=LoadState", "--", tc.unit}
				if !reflect.DeepEqual(args, want) {
					t.Fatalf("UnitExists args = %v, want %v", args, want)
				}
				return []byte(tc.output), tc.cmdErr
			}
			exists, err := UnitExists(context.Background(), tc.unit)
			if exists != tc.want || (err != nil) != tc.wantErr || calls != tc.calls {
				t.Fatalf("UnitExists = %v, %v, %d calls", exists, err, calls)
			}
		})
	}
}

func TestStage62ScopeIdentityAndReapCommandsOffline(t *testing.T) {
	old := scopeControl
	t.Cleanup(func() { scopeControl = old })
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope manager commands")
	}
	const unit = "argo-task-fixture-r0.scope"
	const cgroup = "/sys/fs/cgroup/user.slice/" + unit
	var calls [][]string
	live := "LoadState=loaded\nActiveState=active\nControlGroup=" + cgroup + "\nInvocationID=fixture-invocation\n"
	scopeControl = func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		if len(args) > 0 && args[0] == "show" {
			return []byte(live), nil
		}
		return nil, nil
	}
	scope := &Scope{unit: unit, controlGroup: cgroup, invocationID: "fixture-invocation"}
	if scope.Unit() != unit || scope.ControlGroup() != scope.controlGroup || scope.InvocationID() != "fixture-invocation" {
		t.Fatalf("scope identity = %q %q %q", scope.Unit(), scope.ControlGroup(), scope.InvocationID())
	}
	if present, err := scope.LivePresent(context.Background()); err != nil || !present {
		t.Fatalf("LivePresent = %v, %v", present, err)
	}
	if err := scope.Signal(context.Background(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := scope.Signal(context.Background(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := scope.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	show := []string{"show", "--property=LoadState,ControlGroup,InvocationID", "--", unit}
	want := [][]string{
		show,
		show, {"kill", "--kill-whom=all", "--signal=SIGTERM", "--", unit},
		show, {"kill", "--kill-whom=all", "--signal=SIGKILL", "--", unit},
		show, {"stop", "--", unit},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("manager commands = %v, want %v", calls, want)
	}
	if err := scope.Signal(context.Background(), syscall.SIGINT); err == nil {
		t.Fatal("unsupported scope signal accepted")
	}
	if err := (&Scope{}).Signal(context.Background(), syscall.SIGTERM); err == nil {
		t.Fatal("empty scope signal accepted")
	}
	if err := (&Scope{}).Stop(context.Background()); err == nil {
		t.Fatal("empty scope stop accepted")
	}
	var nilScope *Scope
	if nilScope.Unit() != "" || nilScope.ControlGroup() != "" || nilScope.InvocationID() != "" {
		t.Fatal("nil scope identity not empty")
	}
	if err := nilScope.Signal(context.Background(), syscall.SIGTERM); err == nil {
		t.Fatal("nil scope signal accepted")
	}
}

func TestStage62SignalRechecksLiveInvocationOffline(t *testing.T) {
	old := scopeControl
	t.Cleanup(func() { scopeControl = old })
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope manager commands")
	}
	const unit = "argo-task-fixture-r0.scope"
	const cgroup = "/sys/fs/cgroup/user.slice/" + unit
	scope := &Scope{unit: unit, controlGroup: cgroup, invocationID: "inv-1"}
	for _, tc := range []struct {
		name    string
		output  string
		cmdErr  error
		wantErr bool
	}{
		{"vanished", "LoadState=not-found\nActiveState=inactive\nControlGroup=\nInvocationID=\n", nil, false},
		{"recreated", "LoadState=loaded\nActiveState=active\nControlGroup=" + cgroup + "\nInvocationID=inv-2\n", nil, false},
		{"empty_invocation", "LoadState=loaded\nActiveState=active\nControlGroup=" + cgroup + "\nInvocationID=\n", nil, false},
		{"control_group_changed", "LoadState=loaded\nActiveState=active\nControlGroup=/other/" + unit + "\nInvocationID=inv-1\n", nil, false},
		{"unavailable", "", errors.New("no bus"), true},
		{"empty_reply", "", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls [][]string
			scopeControl = func(_ context.Context, args ...string) ([]byte, error) {
				calls = append(calls, args)
				return []byte(tc.output), tc.cmdErr
			}
			termErr := scope.Signal(context.Background(), syscall.SIGTERM)
			killErr := scope.Signal(context.Background(), syscall.SIGKILL)
			stopErr := scope.Stop(context.Background())
			if (termErr != nil) != tc.wantErr || (killErr != nil) != tc.wantErr || (stopErr != nil) != tc.wantErr {
				t.Fatalf("errors = %v, %v, %v", termErr, killErr, stopErr)
			}
			for _, call := range calls {
				if len(call) > 0 && call[0] != "show" {
					t.Fatalf("signalled a vanished/replaced scope: %v", calls)
				}
			}
			if len(calls) != 3 {
				t.Fatalf("live checks = %d, want 3", len(calls))
			}
		})
	}
	t.Run("recreated_after_term", func(t *testing.T) {
		live := "LoadState=loaded\nActiveState=active\nControlGroup=" + cgroup + "\nInvocationID=inv-1\n"
		var calls [][]string
		scopeControl = func(_ context.Context, args ...string) ([]byte, error) {
			calls = append(calls, args)
			if args[0] == "show" && len(calls) > 2 {
				return []byte("LoadState=loaded\nActiveState=active\nControlGroup=" + cgroup + "\nInvocationID=inv-2\n"), nil
			}
			return []byte(live), nil
		}
		if err := scope.Signal(context.Background(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := scope.Signal(context.Background(), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		if err := scope.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := [][]string{
			{"show", "--property=LoadState,ControlGroup,InvocationID", "--", unit},
			{"kill", "--kill-whom=all", "--signal=SIGTERM", "--", unit},
			{"show", "--property=LoadState,ControlGroup,InvocationID", "--", unit},
			{"show", "--property=LoadState,ControlGroup,InvocationID", "--", unit},
		}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("recreated-after-term calls = %v, want %v", calls, want)
		}
	})
}
