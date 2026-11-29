package providers

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestCurrentReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	if root == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh --only providers")
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "providers-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "providers-state"))
	tiers := []ModelTier{{ID: "engineering", CLI: "Codex", Model: "gpt-6.1-sol", Rank: 2, Quota: "unlimited", Speed: "medium"}}
	path, _ := ModelTiersPath()
	metaPath, err := TaskFile("tier-downgrade", "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("ARGO_DOWNGRADE_PHASE") == "write" {
		if err := SaveModelTiers(tiers); err != nil {
			t.Fatal(err)
		}
		if err := SaveRoles([]Role{{Name: "reviewer", CLI: "Codex", Autonomy: AutonomyReadonly, Desc: "new"}}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(metaPath), 0700); err != nil {
			t.Fatal(err)
		}
		if err := writeTask(TaskMeta{ID: "tier-downgrade", CLI: "codex", Engine: "codex", Profile: "Codex", Model: "gpt-6.1-sol", Autonomy: AutonomyReadonly, Status: TaskDone}); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{path, metaPath} {
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p+".before", b, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	for _, p := range []string{path, metaPath} {
		before, err := os.ReadFile(p + ".before")
		if err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("previous writer changed new data %s: %v", p, err)
		}
	}
	got, custom, err := LoadModelTiers()
	if err != nil || !custom || len(got) != 1 || got[0] != tiers[0] {
		t.Fatalf("current reader lost tiers: %+v %v %v", got, custom, err)
	}
	meta, err := ReadTask("tier-downgrade")
	if err != nil || meta.Model != "gpt-6.1-sol" {
		t.Fatalf("current reader lost task model: %+v %v", meta, err)
	}
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	roles, _, err := LoadRoles()
	if err != nil || roles[0].Desc != "previous edited" {
		t.Fatalf("old roles writer stopped working: %+v %v", roles, err)
	}
	t.Log("task-meta v2 retained read-only; independent model tiers retained; roles v1 still writable")
}
