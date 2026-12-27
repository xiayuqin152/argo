//go:build linux

package testisolate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type resourceCase struct {
	Root      string
	Processes []processIdentity
}

func TestLiveProcessScanOnlySkipsOlderIdentities(t *testing.T) {
	if newLiveProcessScan(processIdentity{Start: "unknown"}) != nil {
		t.Fatal("unknown owner start must leave the full scan enabled")
	}
	scan := newLiveProcessScan(processIdentity{Start: "100"})
	scan.advance(200, true)
	for _, tc := range []struct {
		pid           int
		start         string
		older, cached bool
	}{
		{101, "99", true, true},
		{102, "100", false, false}, // child born in the owner's tick
		{103, "101", false, false},
		{104, "unknown", false, false},
		{201, "99", true, false}, // ahead of the allocation cursor
	} {
		id := processIdentity{PID: tc.pid, Start: tc.start}
		if older := scan.predatesOwner(id); older != tc.older || scan.older[tc.pid] != tc.cached {
			t.Errorf("pid %d start %q: older=%t cached=%t", tc.pid, tc.start, older, scan.older[tc.pid])
		}
	}
	scan.advance(220, true)
	if !scan.older[101] {
		t.Fatal("stable older process would be read again")
	}
	scan.advance(110, true)
	if scan.older[101] || scan.predatesOwner(processIdentity{PID: 101, Start: "150"}) {
		t.Fatal("skipped a new incarnation after PID wrap")
	}
	old := processIdentity{PID: 105, Start: "99"}
	scan.predatesOwner(old)
	scan.advance(0, false)
	if len(scan.older) != 0 || !scan.predatesOwner(old) || scan.older[old.PID] {
		t.Fatal("without a cursor, age must be checked again on each scan")
	}
}

// The subprocess owns only these private fake children. The ready receipt is
// written after both the shell and its setsid descendant have been observed.
func TestResourceOwnerChild(t *testing.T) {
	mode := os.Getenv("ARGO_RESOURCE_CHILD_CASE")
	if mode == "" {
		t.Skip("subprocess fixture")
	}
	dir := os.Getenv("ARGO_RESOURCE_CASE_DIR")
	base := filepath.Join(dir, "fixture")
	if err := os.Mkdir(base, 0700); err != nil {
		t.Fatal(err)
	}
	env, _, err := TrackEnv(os.Environ(), base)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", "setsid sleep 60 & wait")
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	var found map[int]processIdentity
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		found, err = ownedProcesses(resourceScopeEnv, base, map[int]bool{os.Getpid(): true})
		if err != nil {
			t.Fatal(err)
		}
		if len(found) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake setsid descendants never became ready")
		}
	}
	ready := resourceCase{Root: base}
	for _, identity := range found {
		ready.Processes = append(ready.Processes, identity)
	}
	if mode == "nested" {
		nestedDir := filepath.Join(dir, "nested")
		if err := os.Mkdir(nestedDir, 0700); err != nil {
			t.Fatal(err)
		}
		child := exec.Command(os.Args[0], "-test.run=^TestResourceOwnerChild$", "-test.count=1")
		child.Env = append(os.Environ(), "ARGO_RESOURCE_CHILD_CASE=hang", "ARGO_RESOURCE_CASE_DIR="+nestedDir, resourceReceiptEnv+"="+filepath.Join(nestedDir, "exit.json"))
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		go child.Wait()
		ready.Processes = append(ready.Processes, identify(child.Process.Pid))
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if b, err := os.ReadFile(filepath.Join(nestedDir, "ready.json")); err == nil {
				var nested resourceCase
				if err := json.Unmarshal(b, &nested); err != nil {
					t.Fatal(err)
				}
				ready.Processes = append(ready.Processes, nested.Processes...)
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("nested owner did not become ready")
			}
		}
	}
	if err := writeJSON(filepath.Join(dir, "ready.json"), ready); err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "normal":
		return
	case "failure":
		t.Fatal("injected assertion failure after resources ready")
	case "initialization":
		t.Fatal("injected initialization failure after child creation")
	default:
		select {}
	}
}

func TestResourceOwnerReapsEveryExitPath(t *testing.T) {
	for _, mode := range []string{"normal", "failure", "initialization", "TERM", "KILL", "timeout", "cancel", "nested"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			receipt := filepath.Join(dir, "exit.json")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			args := []string{"-test.run=^TestResourceOwnerChild$", "-test.count=1"}
			if mode == "timeout" {
				args = append(args, "-test.timeout=2s")
			}
			cmd := exec.CommandContext(ctx, os.Args[0], args...)
			cmd.Env = append(os.Environ(), "ARGO_RESOURCE_CHILD_CASE="+mode, "ARGO_RESOURCE_CASE_DIR="+dir, resourceReceiptEnv+"="+receipt)
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			owner := identify(cmd.Process.Pid)
			cmd.Cancel = func() error { return signalProcess(owner, syscall.SIGKILL) }
			var ready resourceCase
			defer func() {
				_ = signalProcess(owner, syscall.SIGKILL)
				for _, p := range ready.Processes {
					_ = signalProcess(p, syscall.SIGKILL)
				}
			}()
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if b, err := os.ReadFile(filepath.Join(dir, "ready.json")); err == nil {
					if err = json.Unmarshal(b, &ready); err != nil {
						t.Fatal(err)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("resource fixture failed before its ready checkpoint")
				}
			}
			// An approximate marker and a separate private fixture must survive.
			other := exec.Command("sleep", "60")
			other.Env = append(os.Environ(), resourceOwnerEnv+"="+ready.Root+"-near", resourceScopeEnv+"="+ready.Root+"-near")
			if err := other.Start(); err != nil {
				t.Fatal(err)
			}
			otherID := identify(other.Process.Pid)
			defer func() { _ = signalProcess(otherID, syscall.SIGKILL); _ = other.Wait() }()
			switch mode {
			case "TERM":
				_ = signalProcess(owner, syscall.SIGTERM)
			case "KILL", "nested":
				_ = signalProcess(owner, syscall.SIGKILL)
			case "cancel":
				cancel()
			}
			err := cmd.Wait()
			if mode == "normal" && err != nil {
				t.Fatalf("normal owner: %v\n%s", err, output.String())
			}
			if mode != "normal" && err == nil {
				t.Fatalf("%s did not fail", mode)
			}
			if mode == "timeout" && !bytes.Contains(output.Bytes(), []byte("test timed out")) {
				t.Fatalf("timeout failed for another reason: %s", output.String())
			}
			if err := waitResourceReport(receipt, owner); err != nil {
				t.Fatalf("%s cleanup: %v\n%s", mode, err, output.String())
			}
			for _, p := range ready.Processes {
				if identify(p.PID) == p {
					t.Errorf("registered fake process left alive: %+v", p)
				}
			}
			if _, err := os.Stat(ready.Root); !os.IsNotExist(err) {
				t.Errorf("private fixture HOME not removed: %v", err)
			}
			if identify(otherID.PID) != otherID {
				t.Fatal("another fixture or approximate marker was signalled")
			}
		})
	}
}

func TestResourceSignalsRejectChangedIdentity(t *testing.T) {
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	id := identify(child.Process.Pid)
	defer func() { _ = signalProcess(id, syscall.SIGKILL); _ = child.Wait() }()
	for _, edit := range []func(*processIdentity){func(p *processIdentity) { p.Start += "-reused" }, func(p *processIdentity) { p.UID++ }, func(p *processIdentity) { p.Boot += "-old-boot" }} {
		changed := id
		edit(&changed)
		if err := signalProcess(changed, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		if identify(id.PID) != id {
			t.Fatal("changed identity signalled the live replacement")
		}
	}
}

func TestNestedCleanupRetainsFailedScopes(t *testing.T) {
	for _, mode := range []string{"stop", "wait"} {
		t.Run(mode, func(t *testing.T) {
			failed, healthy := t.TempDir(), t.TempDir()
			evidence := filepath.Join(failed, "owner.json")
			if err := os.WriteFile(evidence, []byte("recoverable"), 0600); err != nil {
				t.Fatal(err)
			}
			nested := []nestedWatcher{
				{Process: processIdentity{PID: 101}, Journal: resourceJournal{Root: failed, Paths: []string{failed}}},
				{Process: processIdentity{PID: 102}, Journal: resourceJournal{Root: healthy, Paths: []string{healthy}}},
			}
			stopped, waited := []string{}, []int{}
			failures := cleanupNested(nested, nestedCleanupOps{
				stop: func(root string) error {
					stopped = append(stopped, root)
					if root == failed && mode == "stop" {
						return errors.New("controlled stop failure")
					}
					return nil
				},
				wait: func(p processIdentity) error {
					waited = append(waited, p.PID)
					if p.PID == 101 && mode == "wait" {
						return errors.New("controlled watcher timeout")
					}
					return nil
				},
				remove: os.RemoveAll,
			})
			if len(failures) != 1 || !strings.Contains(failures[0].Error(), "controlled") {
				t.Fatalf("failures=%v", failures)
			}
			if len(stopped) != 2 || len(waited) != 2 {
				t.Fatalf("independent scopes skipped: stop=%v wait=%v", stopped, waited)
			}
			if b, err := os.ReadFile(evidence); err != nil || string(b) != "recoverable" {
				t.Fatalf("failed scope evidence removed: %q %v", b, err)
			}
			if _, err := os.Stat(healthy); !os.IsNotExist(err) {
				t.Fatalf("healthy scope not reclaimed: %v", err)
			}
		})
	}
}

func TestScopeCloseStopsHerdrCoreAndEnvScrubbedChildren(t *testing.T) {
	hcBin := HerdrCorePath()
	if hcBin == "" {
		t.Skip("no host herdr-core seed available")
	}
	base, err := os.MkdirTemp("", "hc-scope-test-")
	if err != nil {
		t.Fatal(err)
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	env, scope, err := TrackEnv(os.Environ(), base)
	if err != nil {
		_ = os.RemoveAll(base)
		t.Fatal(err)
	}
	defer scope.Close()

	sock, _ := envLookup(env, "ARGO_HC_SOCKET")
	if sock == "" || len(sock) > maxTestHCSocketLen {
		t.Fatalf("ARGO_HC_SOCKET=%q (len=%d), want non-empty <= %d", sock, len(sock), maxTestHCSocketLen)
	}

	hcEnv := append([]string(nil), env...)
	for _, pair := range [][2]string{
		{"HOME", filepath.Join(base, "home")},
		{"XDG_CONFIG_HOME", filepath.Join(base, "config")},
		{"XDG_STATE_HOME", filepath.Join(base, "state")},
		{"XDG_DATA_HOME", filepath.Join(base, "data")},
		{"XDG_RUNTIME_DIR", filepath.Join(base, "run")},
	} {
		if err := os.MkdirAll(pair[1], 0700); err != nil {
			t.Fatal(err)
		}
		hcEnv = envWithKV(hcEnv, pair[0], pair[1])
	}
	hcEnv = envWithKV(hcEnv, "HC_SOCKET", sock)
	hcEnv = envWithKV(hcEnv, "HC_SESSION", "argo")

	startCmd := exec.Command(hcBin, "server", "start", "--json")
	startCmd.Env = hcEnv
	startOut, err := startCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("herdr-core server start: %v\n%s", err, startOut)
	}

	runCmd := exec.Command(hcBin, "run", "--bg", "--no-parent", "env -i /bin/sleep 60")
	runCmd.Env = hcEnv
	if out, err := runCmd.CombinedOutput(); err != nil {
		t.Fatalf("herdr-core run: %v\n%s", err, out)
	}

	statusCmd := exec.Command(hcBin, "server", "status", "--json")
	statusCmd.Env = hcEnv
	statusOut, err := statusCmd.Output()
	if err != nil {
		t.Fatalf("herdr-core server status: %v", err)
	}
	var st struct {
		PID     int `json:"pid"`
		Holders []struct {
			PID int `json:"pid"`
		} `json:"holders"`
	}
	if err := json.Unmarshal(statusOut, &st); err != nil || st.PID <= 0 || len(st.Holders) == 0 {
		t.Fatalf("unexpected status JSON: %s (%v)", statusOut, err)
	}
	coreID := identify(st.PID)
	holderID := identify(st.Holders[0].PID)
	if coreID.Start == "" || holderID.Start == "" {
		t.Fatalf("failed to capture core (%d) / holder (%d) identities", st.PID, st.Holders[0].PID)
	}

	if err := scope.Close(); err != nil {
		t.Fatalf("scope.Close: %v", err)
	}
	if identify(coreID.PID) == coreID {
		t.Fatalf("herdr-core serve pid %d survived Scope.Close", coreID.PID)
	}
	if identify(holderID.PID) == holderID {
		t.Fatalf("herdr-core hold pid %d survived Scope.Close", holderID.PID)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("socket %s still exists after Scope.Close: %v", sock, err)
	}
}
