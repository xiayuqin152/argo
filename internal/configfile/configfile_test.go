package configfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/statefile/statefiletest"
)

func isolate(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	return base
}

func raw(v string) json.RawMessage { return json.RawMessage(v) }

func TestUpdateKeepsLockedDirectory(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	path := filepath.Join(first, "loom", "config.json")
	statefiletest.Write(t, path, []byte(`{"version":1,"keep":true}`))
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(first, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(second, alias+".next"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", alias)
	if err := Update(func(cfg map[string]json.RawMessage) error {
		cfg["gateway"] = raw(`{"listen":"127.0.0.1:6779"}`)
		return os.Rename(alias+".next", alias)
	}); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := Read(); err != nil || exists {
		t.Fatalf("wrote to the other config: exists=%v err=%v", exists, err)
	}
	if after, err := os.Stat(path); err != nil || os.SameFile(before, after) {
		t.Fatalf("locked config was not atomically replaced: %v", err)
	}
	if cfg, _, err := readMap(path); err != nil || cfg["gateway"] == nil || string(cfg["keep"]) != "true" {
		t.Fatalf("wrong contents in locked config: %s, %v", cfg, err)
	}
}

func TestUpdateKeepsConcurrentGoroutineKeys(t *testing.T) {
	isolate(t)
	const writers = 16
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := "k" + time.Unix(int64(i), 0).UTC().Format("05")
			errs <- Update(func(cfg map[string]json.RawMessage) error {
				cfg[key] = raw(`true`)
				return nil
			})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg, exists, err := Read()
	if err != nil || !exists {
		t.Fatalf("Read: %v exists=%v", err, exists)
	}
	if len(cfg) != writers {
		t.Fatalf("lost updates: got %d keys, want %d: %v", len(cfg), writers, cfg)
	}
	for i := 0; i < writers; i++ {
		key := "k" + time.Unix(int64(i), 0).UTC().Format("05")
		if string(cfg[key]) != `true` {
			t.Fatalf("key %s = %q", key, cfg[key])
		}
	}
}

// TestConfigfileHelperProcess is the second process of the test below. It
// holds the config lock while its change waits for the gate file.
func TestConfigfileHelperProcess(t *testing.T) {
	if os.Getenv("LOOM_CONFIGFILE_HELPER") != "1" {
		return
	}
	// TestMain gives this process its own private tree; join the parent's.
	if dir := os.Getenv("CONFIG_HOME"); dir != "" {
		if err := os.Setenv("XDG_CONFIG_HOME", dir); err != nil {
			t.Fatal(err)
		}
	}
	ready, gate := os.Getenv("READY_FILE"), os.Getenv("GATE_FILE")
	err := Update(func(cfg map[string]json.RawMessage) error {
		cfg["fromCLI"] = raw(`"cli"`)
		if err := os.WriteFile(ready, []byte("ready"), 0600); err != nil {
			return err
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Stat(gate); err == nil {
				return nil
			}
			if time.Now().After(deadline) {
				return errors.New("gate timeout")
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestUpdateAcrossProcessesKeepsBothKeys(t *testing.T) {
	base := isolate(t)
	ready := filepath.Join(base, "ready")
	gate := filepath.Join(base, "gate")
	cmd := exec.Command(os.Args[0], "-test.run=^TestConfigfileHelperProcess$")
	cmd.Env = append(os.Environ(), "LOOM_CONFIGFILE_HELPER=1", "CONFIG_HOME="+base, "READY_FILE="+ready, "GATE_FILE="+gate)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	waitFile(t, ready)

	parentIn := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Update(func(cfg map[string]json.RawMessage) error {
			cfg["fromServe"] = raw(`"serve"`)
			close(parentIn)
			return nil
		})
	}()
	// With the cross-process lock the parent blocks until the child finishes.
	select {
	case <-parentIn:
	case <-time.After(200 * time.Millisecond):
	}
	if err := os.WriteFile(gate, []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper: %v\n%s", err, stderr.String())
	}
	cfg, _, err := Read()
	if err != nil {
		t.Fatal(err)
	}
	if string(cfg["fromCLI"]) != `"cli"` || string(cfg["fromServe"]) != `"serve"` {
		t.Fatalf("one process overwrote the other's key: %v", cfg)
	}
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("helper did not take the config lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReadTreatsMissingAndEmptyFileAsEmpty(t *testing.T) {
	isolate(t)
	cfg, exists, err := Read()
	if err != nil || exists || len(cfg) != 0 {
		t.Fatalf("missing: %v %v %v", cfg, exists, err)
	}
	path, _ := Path()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, exists, err = Read()
	if err != nil || !exists || len(cfg) != 0 {
		t.Fatalf("empty: %v %v %v", cfg, exists, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	// D68: broken bytes stay in place and are an error naming the restore
	// command; defaults would move the gateway and drop the proxy.
	if _, _, err := Read(); err == nil || !strings.Contains(err.Error(), "argo state restore config") {
		t.Fatalf("invalid JSON accepted: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "{" {
		t.Fatalf("invalid JSON moved: %q", b)
	}
}
