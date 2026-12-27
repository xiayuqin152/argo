package userscope

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Scope observes an exact, already-created user scope. Its cgroup survives the
// original process, without proving exclusive ownership of every member.
// Callers must establish the recorded unit identity before opening it.
type Scope struct {
	dir          string
	unit         string
	controlGroup string
	invocationID string
}

// scopeControl is replaced only by offline tests. Every real command has a
// deadline and is waited for, including a failed or unavailable user manager.
var scopeControl = func(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", append([]string{"--user", "--no-pager"}, args...)...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("systemctl: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func validScopeUnit(unit string) bool {
	return strings.HasSuffix(unit, ".scope") && !strings.ContainsAny(unit, "/\\*?[]\n\r\t ") && !strings.HasPrefix(unit, "-")
}

func scopeProperties(out []byte) map[string]string {
	properties := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			properties[key] = value
		}
	}
	return properties
}

// UnitExists reports whether the literal scope unit is currently loaded in the
// user manager. A manager failure is an error and never proof that the unit is
// new; callers use this before starting their own transient scope and must not
// claim exclusive ownership when the answer is unknown.
func UnitExists(ctx context.Context, unit string) (bool, error) {
	if runtime.GOOS != "linux" {
		return false, nil
	}
	if !validScopeUnit(unit) {
		return false, fmt.Errorf("not a literal scope unit: %q", unit)
	}
	out, err := scopeControl(ctx, "show", "--property=LoadState", "--", unit)
	if err != nil {
		return false, err
	}
	state := scopeProperties(out)["LoadState"]
	if state == "" {
		return false, fmt.Errorf("cannot resolve scope %s state", unit)
	}
	return state != "not-found", nil
}

// Open resolves one literal scope through the user manager and the existing
// mountinfo mapping. A collected scope is empty; an unavailable manager is an
// error, not evidence that its processes have gone away. No probe is started.
func Open(ctx context.Context, unit string) (*Scope, error) {
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	if !validScopeUnit(unit) {
		return nil, fmt.Errorf("not a literal scope unit: %q", unit)
	}
	out, err := scopeControl(ctx, "show", "--property=LoadState,ActiveState,ControlGroup,InvocationID", "--", unit)
	if err != nil {
		return nil, err
	}
	properties := scopeProperties(out)
	if properties["LoadState"] == "not-found" {
		return nil, nil
	}
	cg := properties["ControlGroup"]
	if properties["LoadState"] == "loaded" && cg == "" && (properties["ActiveState"] == "inactive" || properties["ActiveState"] == "failed") {
		return nil, nil
	}
	if properties["LoadState"] != "loaded" || !filepath.IsAbs(cg) || filepath.Clean(cg) != cg || Unit(cg) != unit {
		return nil, fmt.Errorf("cannot resolve scope %s: %s", unit, strings.TrimSpace(string(out)))
	}
	b, err := os.ReadFile(procDir + "/self/cgroup")
	if err != nil {
		return nil, err
	}
	hierarchy, _, ok := SystemdCgroup(b)
	if !ok {
		return nil, errors.New("no systemd cgroup hierarchy")
	}
	mi, err := os.ReadFile(procDir + "/self/mountinfo")
	if err != nil {
		return nil, err
	}
	dir, ok := cgroupDir(mi, hierarchy, cg)
	if !ok {
		return nil, fmt.Errorf("cannot find scope %s cgroup mount", unit)
	}
	return &Scope{
		dir:          dir,
		unit:         unit,
		controlGroup: cg,
		invocationID: properties["InvocationID"],
	}, nil
}

// Unit is the literal scope unit this handle was opened for.
func (s *Scope) Unit() string {
	if s == nil {
		return ""
	}
	return s.unit
}

// ControlGroup is the unit's cgroup path recorded when it was opened.
func (s *Scope) ControlGroup() string {
	if s == nil {
		return ""
	}
	return s.controlGroup
}

// InvocationID is the unit invocation observed when it was opened. An empty
// value cannot prove that the current unit is the one originally created.
func (s *Scope) InvocationID() string {
	if s == nil {
		return ""
	}
	return s.invocationID
}

// LivePresent re-reads the unit from the user manager and reports whether it
// is still the exact invocation and cgroup observed when this handle was
// opened. False means the original scope already disappeared, or the unit name
// now belongs to another invocation; callers must not signal it.
func (s *Scope) LivePresent(ctx context.Context) (bool, error) {
	if s == nil || s.unit == "" {
		return false, errors.New("empty scope")
	}
	out, err := scopeControl(ctx, "show", "--property=LoadState,ControlGroup,InvocationID", "--", s.unit)
	if err != nil {
		return false, err
	}
	properties := scopeProperties(out)
	if properties["LoadState"] == "not-found" {
		return false, nil
	}
	if properties["LoadState"] != "loaded" {
		return false, fmt.Errorf("cannot verify scope %s: %s", s.unit, strings.TrimSpace(string(out)))
	}
	if properties["InvocationID"] == "" || properties["InvocationID"] != s.invocationID ||
		properties["ControlGroup"] != s.controlGroup {
		return false, nil
	}
	return true, nil
}

// Signal sends sig to every process in this exact scope through the user
// manager. Callers must have verified exclusive ownership first. The live
// identity is re-checked before every signal so a recreated same-name unit is
// never signalled; a vanished or replaced original scope is already clean.
func (s *Scope) Signal(ctx context.Context, sig syscall.Signal) error {
	if s == nil || s.unit == "" {
		return errors.New("empty scope")
	}
	var name string
	switch sig {
	case syscall.SIGTERM:
		name = "SIGTERM"
	case syscall.SIGKILL:
		name = "SIGKILL"
	default:
		return fmt.Errorf("unsupported scope signal: %v", sig)
	}
	present, err := s.LivePresent(ctx)
	if err != nil || !present {
		return err
	}
	_, err = scopeControl(ctx, "kill", "--kill-whom=all", "--signal="+name, "--", s.unit)
	return err
}

// Stop asks the user manager to stop this exact scope after re-checking its
// live invocation identity.
func (s *Scope) Stop(ctx context.Context) error {
	if s == nil || s.unit == "" {
		return errors.New("empty scope")
	}
	present, err := s.LivePresent(ctx)
	if err != nil || !present {
		return err
	}
	_, err = scopeControl(ctx, "stop", "--", s.unit)
	return err
}

// Populated includes nested cgroups, on both v1 and v2. Polling reads only
// this scope's files, without spawning systemctl or scanning the process table.
func (s *Scope) Populated() (bool, error) {
	found := errors.New("populated")
	err := filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil // the scope/subgroup was collected during the read
		}
		if err != nil || !d.IsDir() {
			return err
		}
		b, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(strings.Fields(string(b))) != 0 {
			return found
		}
		return nil
	})
	if errors.Is(err, found) {
		return true, nil
	}
	return false, err
}
