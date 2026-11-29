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
	"time"
)

// Scope observes an exact, already-created user scope. Its cgroup survives the
// original process, without proving exclusive ownership of every member.
// Callers must establish the recorded unit identity before opening it.
type Scope struct {
	dir string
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

// Open resolves one literal scope through the user manager and the existing
// mountinfo mapping. A collected scope is empty; an unavailable manager is an
// error, not evidence that its processes have gone away. No probe is started.
func Open(ctx context.Context, unit string) (*Scope, error) {
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	if !strings.HasSuffix(unit, ".scope") || strings.ContainsAny(unit, "/\\*?[]\n\r\t ") || strings.HasPrefix(unit, "-") {
		return nil, fmt.Errorf("not a literal scope unit: %q", unit)
	}
	out, err := scopeControl(ctx, "show", "--property=LoadState,ActiveState,ControlGroup", "--", unit)
	if err != nil {
		return nil, err
	}
	properties := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			properties[key] = value
		}
	}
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
	return &Scope{dir: dir}, nil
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
