package checkpoints

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// After a rollback this loomd reads checkpoints a newer one wrote (BG21-03).
// A pinned checkpoint is kept and takes no slot, and a file of a newer
// schema version is not pruned at all; a member this loomd does not know is
// written back but says nothing about retention, so an old record that still
// carries a since-deleted field is pruned as usual (BG48-01). pinned and
// addedBytes are what fix/ckpt-more really writes
// (upgrade_rollback-evidence/repro-pinned.sh).
func TestCheckpointFromANewerLoomdIsKept(t *testing.T) {
	for _, c := range []struct {
		name          string
		version       int
		member, value string // added to the oldest checkpoint
		kept          string // besides the newest, under keep 1
	}{
		{"pinned", 1, "pinned", "true", "oldest"},
		{"unknown member", 1, "removedField", "7", ""},
		{"newer schema", 2, "removedField", "7", "middle,oldest"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, Options{})
			repo := f.repos[0]
			oldest := f.create(TriggerManual)
			writeFile(t, filepath.Join(repo, "a.txt"), "two\n")
			middle := f.create(TriggerManual)

			path, err := f.svc.statePath(f.ws.ID)
			if err != nil {
				t.Fatal(err)
			}
			var raw struct {
				Version     int                          `json:"version"`
				Checkpoints []map[string]json.RawMessage `json:"checkpoints"`
			}
			if err := json.Unmarshal([]byte(readFile(t, path)), &raw); err != nil {
				t.Fatal(err)
			}
			raw.Version = c.version
			for _, cp := range raw.Checkpoints {
				if string(cp["id"]) == `"`+oldest.ID+`"` {
					cp[c.member] = json.RawMessage(c.value)
					var repos []map[string]json.RawMessage
					json.Unmarshal(cp["repos"], &repos)
					repos[0]["addedBytes"] = json.RawMessage(`8192`)
					cp["repos"], _ = json.Marshal(repos)
				}
			}
			b, _ := json.Marshal(raw)
			writeFile(t, path, string(b))

			one := 1
			if _, err := f.svc.UpdateSettings(nil, &one, false); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(repo, "a.txt"), "three\n")
			newest := f.create(TriggerManual)
			names := map[string]string{oldest.ID: "oldest", middle.ID: "middle", newest.ID: "newest"}
			list, err := f.svc.List(f.ws.ID)
			if err != nil {
				t.Fatal(err)
			}
			var kept []string
			for _, cp := range list {
				kept = append(kept, names[cp.ID])
			}
			want := strings.TrimSuffix("newest,"+c.kept, ",")
			if strings.Join(kept, ",") != want {
				t.Fatalf("kept %v, want %s", kept, want)
			}
			for id, name := range names {
				_, err := gitTry(t, repo, "rev-parse", "--verify", refName(f.ws.ID, id))
				if (err == nil) != strings.Contains(want, name) {
					t.Fatalf("%s: ref present %v, listed %v", name, err == nil, strings.Contains(want, name))
				}
			}
			on := readFile(t, path)
			if c.kept != "" && (!strings.Contains(on, `"`+c.member+`": `+c.value) || !strings.Contains(on, `"addedBytes": 8192`)) {
				t.Fatalf("members dropped on rewrite:\n%s", on)
			}
			if v := `"version": ` + strconv.Itoa(c.version); !strings.Contains(on, v) {
				t.Fatalf("schema version not kept (%s):\n%s", v, on)
			}
			if c.version > stateVersion {
				// 「清理旧检查点」 also sweeps refs its metadata does not name;
				// in a newer file those may be the newer loomd's.
				if plan, err := f.svc.PlanPrune(f.ws.ID, 1); err != nil || len(plan.Remove) != 0 {
					t.Fatalf("cleanup preview of a newer file: %+v %v", plan.Remove, err)
				}
				orphan := refName(f.ws.ID, "newer-naming")
				gitRun(t, repo, "update-ref", orphan, "HEAD")
				if _, err := f.svc.Prune(f.ws.ID, 1, []string{}, false); err != nil {
					t.Fatal(err)
				}
				if _, err := gitTry(t, repo, "rev-parse", "--verify", orphan); err != nil {
					t.Fatalf("cleanup removed a ref of the newer file: %v", err)
				}
			}
		})
	}
}
