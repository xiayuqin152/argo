package usagestats

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// The command-only write targets the first file profile. Another profile of
// the same file can have a different home and must keep its own model rules.
func TestClaimSameCommandDifferentHomes(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("XDG_CACHE_HOME", base)
	t.Setenv("XDG_STATE_HOME", base)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PATH", base)
	t.Setenv("LOOM_CLI_PATH", base)
	t.Setenv("SHELL", "/bin/false")
	cli := filepath.Join(base, "persona")
	writeFile(t, cli, "#!/bin/sh\nexec claude \"$@\"\n")
	if err := os.Chmod(cli, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "loom", "config.json")
	own := `{"name":"Own","engine":"claude","command":"persona","native_home":"` + base + `/private","models":["old"]}`
	shared := `{"name":"Shared","engine":"claude","command":"persona"}`
	writeFile(t, config, `{"profiles":[`+own+`,`+shared+`]}`)
	providers.DetectCLIsNow()
	defer providers.WaitDetectedCLIs()
	homes, _, warnings := discoverHomes()
	if len(warnings) != 0 {
		t.Fatal(warnings)
	}
	var found bool
	for _, h := range homes {
		for _, w := range h.Wrappers {
			if w.Name == "Shared" {
				found = true
				if w.Command != "" {
					t.Errorf("shared profile offers a write to the private profile: %+v", w)
				}
			}
		}
	}
	if !found {
		t.Fatalf("shared profile missing from %+v", homes)
	}
	if err := providers.SetModels("persona", []string{"new"}); !errors.Is(err, providers.ErrInvalidModels) {
		t.Errorf("private profile accepted shared models: %v", err)
	}
	writeFile(t, config, `{"profiles":[`+shared+`,`+own+`]}`)
	if err := providers.SetModels("persona", []string{"old", "new"}); err != nil {
		t.Fatal("private profile blocked shared claim:", err)
	}
	profiles, err := providers.ConfiguredProfiles()
	if err != nil || len(profiles) != 2 || profiles[0].Name != "Shared" || !slices.Equal(profiles[0].Models, []string{"old", "new"}) ||
		profiles[1].Name != "Own" || !slices.Equal(profiles[1].Models, []string{"old"}) {
		t.Fatalf("claim changed the wrong profile: %+v, %v", profiles, err)
	}
}

// A wrapper with its own home is already a separate CLI bucket. It cannot
// receive shared-home attribution, and a declaration left by an older version
// cannot block the wrapper that actually shares the default home.
func TestClaimRejectsOwnHomeAndRemovesSharedAttribution(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PATH", filepath.Join(base, "bin"))
	t.Setenv("LOOM_CLI_PATH", filepath.Join(base, "noci"))
	for _, p := range []string{"bin", "noci", "home/.claude/projects/-w", "home/.homecc", "config/loom"} {
		if err := os.MkdirAll(filepath.Join(base, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	script := func(name, body string) {
		writeFile(t, filepath.Join(base, "bin", name), "#!/bin/sh\n"+body)
		if err := os.Chmod(filepath.Join(base, "bin", name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	script("sharedcc", "exec claude \"$@\"\n")
	script("homecc", "export CLAUDE_CONFIG_DIR=\"$HOME/.homecc\"\nexec claude \"$@\"\n")
	writeFile(t, filepath.Join(base, "config", "loom", "config.json"), `{"profiles":[`+
		`{"name":"Shared CC","engine":"claude","command":"sharedcc"},`+
		// Simulate the ineffective declaration written by the old bug.
		`{"name":"Home CC","engine":"claude","command":"homecc","models":["vendor/m1"]}]}`)
	providers.DetectCLIsNow()
	t.Cleanup(providers.DetectCLIsNow)

	claude := filepath.Join(base, "home", ".claude")
	writeFile(t, filepath.Join(claude, "projects", "-w", "bbbbbbbb-0000-0000-0000-000000000002.jsonl"),
		claudeRecord("e1", "2026-11-02T11:00:00+08:00", "/work/other", "vendor/m1", 40, 4, 0, 0))
	homes, _, warnings := discoverHomes()
	if len(warnings) != 0 {
		t.Fatalf("discover homes: %v", warnings)
	}
	svc, err := New(Options{StateFile: filepath.Join(t.TempDir(), "usage.json"), Location: fixedNow().Location(), Now: fixedNow, Homes: homes})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	byName := func(sum Summary) map[string]Rank {
		out := map[string]Rank{}
		for _, row := range sum.ByCLI {
			out[row.Name] = row
		}
		return out
	}
	before := byName(svc.Summary(1))
	unclassified := before["Claude 系（未区分）"]
	if unclassified.Input != 40 || unclassified.Claim == nil {
		t.Fatalf("before claim: %+v", before)
	}
	candidates := unclassified.Claim.Candidates
	if len(candidates) != 1 || candidates[0].Name != "Shared CC" || candidates[0].Command != "sharedcc" {
		t.Fatalf("candidates include a non-shared wrapper: %+v", candidates)
	}

	if err := providers.SetModels("homecc", []string{"vendor/m2"}); !errors.Is(err, providers.ErrInvalidModels) || !strings.Contains(err.Error(), "自己的目录") {
		t.Fatalf("own-home claim = %v", err)
	}
	profiles, err := providers.ConfiguredProfiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range profiles {
		if p.Command == "homecc" && len(p.Models) != 1 {
			t.Fatalf("refused own-home write changed config: %+v", p)
		}
	}

	// The old Home CC declaration is inert and must not block Shared CC.
	if err := providers.SetModels("sharedcc", []string{"vendor/m1"}); err != nil {
		t.Fatalf("shared claim blocked by legacy own-home rule: %v", err)
	}
	if err := svc.ProfilesChanged(); err != nil {
		t.Fatal(err)
	}
	after := byName(svc.Summary(1))
	shared := after["Shared CC"]
	if shared.Input != 40 || shared.Output != 4 || !shared.Declared || shared.Owner == nil || shared.Owner.Command != "sharedcc" || len(shared.Owner.Models) != 1 || shared.Owner.Models[0] != "vendor/m1" {
		t.Fatalf("claimed summary: %+v", after)
	}
	if _, ok := after["Claude 系（未区分）"]; ok {
		t.Fatalf("claimed model remains unclassified: %+v", after)
	}

	if err := providers.SetModels("sharedcc", nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.ProfilesChanged(); err != nil {
		t.Fatal(err)
	}
	removed := byName(svc.Summary(1))
	if got := removed["Claude 系（未区分）"]; got.Input != 40 || got.Claim == nil || len(got.Claim.Candidates) != 1 {
		t.Fatalf("removing attribution did not restore the bucket: %+v", removed)
	}
	// Clearing is also the migration path for any legacy own-home rule.
	if err := providers.SetModels("homecc", nil); err != nil {
		t.Fatalf("clear legacy own-home rule: %v", err)
	}
}

func TestScanPreservesConcurrentModelClaim(t *testing.T) {
	base := t.TempDir()
	claude := filepath.Join(base, "claude")
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("CODEX_HOME", filepath.Join(base, "codex"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Cleanup(providers.WaitDetectedCLIs)
	wrapper := filepath.Join(base, "sharedcc")
	writeFile(t, wrapper, "#!/bin/sh\nexec claude \"$@\"\n")
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "config", "loom", "config.json")
	writeFile(t, config, `{"profiles":[{"name":"Shared CC","engine":"claude","command":"`+wrapper+`"}]}`)
	path := filepath.Join(claude, "projects", "-w", "test.jsonl")
	writeFile(t, path, claudeRecord("e1", "2026-11-02T11:00:00+08:00", "/work/other", "vendor/m1", 40, 4, 0, 0))
	svc, err := New(Options{StateFile: filepath.Join(base, "usage.json"), ConfigFile: config, Location: fixedNow().Location(), Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	assertCLI := func(stage, want string, declared bool) {
		t.Helper()
		rows := svc.Summary(1).ByCLI
		if len(rows) != 1 || rows[0].Name != want || rows[0].Input != 40 || rows[0].Declared != declared {
			t.Fatalf("%s: got %+v, want %q with input=40 declared=%t", stage, rows, want, declared)
		}
	}
	assertCLI("before claim", "Claude 系（未区分）", false)
	applyDuringScan := func(models []string, want string, declared bool) {
		t.Helper()
		snapshot, resume := make(chan struct{}), make(chan struct{})
		unpause := sync.OnceFunc(func() { close(resume) })
		svc.now = func() time.Time {
			select {
			case <-snapshot:
			default:
				// scanOnce first reads the clock after discovering its homes.
				close(snapshot)
				<-resume
			}
			return fixedNow()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			defer close(done)
			done <- svc.Scan(ctx)
		}()
		defer func() {
			unpause()
			<-done
		}()
		select {
		case <-snapshot:
		case <-ctx.Done():
			t.Fatal("scan did not reach the profile snapshot")
		}
		if err := providers.SetModels(wrapper, models); err != nil {
			t.Fatal(err)
		}
		if err := svc.ProfilesChanged(); err != nil {
			t.Fatal(err)
		}
		assertCLI("while old scan is paused", want, declared)
		unpause()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		assertCLI("after old scan publishes", want, declared)
	}
	applyDuringScan([]string{"vendor/m1"}, "Shared CC", true)
	applyDuringScan(nil, "Claude 系（未区分）", false)
}
