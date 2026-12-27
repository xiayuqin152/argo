package tailtransport

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestPruneHelpersRemovesStaleBinariesAndProtectsKeepAndConfig(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "tailcat-111111111111111111111111")
	oldBin := filepath.Join(dir, "tailcat-222222222222222222222222")
	cfg := filepath.Join(dir, "identity.json")
	enabled := filepath.Join(dir, "enabled")
	freshTmp := filepath.Join(dir, ".tailcat-fresh")
	staleTmp := filepath.Join(dir, ".tailcat-stale")

	for _, p := range []string{keep, oldBin, cfg, enabled, freshTmp, staleTmp} {
		if err := os.WriteFile(p, []byte("payload"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-20 * time.Minute)
	if err := os.Chtimes(staleTmp, past, past); err != nil {
		t.Fatal(err)
	}

	pruneHelpers(dir, keep)

	for _, mustExist := range []string{keep, cfg, enabled, freshTmp} {
		if _, err := os.Stat(mustExist); err != nil {
			t.Fatalf("expected %s to remain: %v", filepath.Base(mustExist), err)
		}
	}
	for _, mustGone := range []string{oldBin, staleTmp} {
		if _, err := os.Stat(mustGone); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be pruned, stat err=%v", filepath.Base(mustGone), err)
		}
	}

	if runtime.GOOS == "linux" {
		sleepBin, err := exec.LookPath("sleep")
		if err == nil {
			runningBin := filepath.Join(dir, "tailcat-333333333333333333333333")
			if data, rerr := os.ReadFile(sleepBin); rerr == nil {
				if werr := os.WriteFile(runningBin, data, 0o755); werr == nil {
					cmd := exec.Command(runningBin, "30")
					if serr := cmd.Start(); serr == nil {
						t.Cleanup(func() {
							_ = cmd.Process.Kill()
							_ = cmd.Wait()
						})
						pruneHelpers(dir, keep)
						if _, statErr := os.Stat(runningBin); statErr != nil {
							t.Fatalf("running ETXTBSY binary was deleted: %v", statErr)
						}
					}
				}
			}
		}
	}
}
