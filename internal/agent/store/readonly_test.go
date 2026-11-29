package store

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/statefile"
)

func TestManifestReadModesSeparateCacheHealthAndMigration(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := Create(model.Manifest{ID: "seed", Version: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := List(); err != nil { // seed the ordinary cache/health reading
		t.Fatal(err)
	}
	listed.Lock()
	cache := maps.Clone(listed.runs)
	listed.Unlock()
	unreadable.Lock()
	scanned, broken := unreadable.scanned, unreadable.runs
	unreadable.Unlock()
	warnings := statefile.Warnings()
	inputs := map[string]string{
		"legacy":   ` {"id":"legacy"} `,
		"future":   `{"version":999,"id":"future"}`,
		"wrong":    `{"version":1,"id":"different-run"}`,
		"snapshot": `{"version":2,"id":"snapshot","lead_prompt":{"text":"private saved LD","source":"custom"}}`,
	}
	files := map[string]os.FileInfo{}
	for id, input := range inputs {
		dir, err := Dir(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "manifest.json")
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		files[id], err = os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
	}
	runs, problems, err := ListReadOnly()
	if err != nil || len(runs) != 4 || len(problems) != 1 || problems[0].Run != "wrong" {
		t.Fatalf("quiet identity checks: %d %+v %v", len(runs), problems, err)
	}
	legacy, n, err := ManifestLimited("legacy", int64(len(inputs["legacy"])))
	if err != nil || legacy.Version != manifestKind.Current || legacy.LeadPrompt != nil || n != int64(len(inputs["legacy"])) {
		t.Fatalf("bounded shared decode: %+v %d %v", legacy, n, err)
	}
	snapshot, n, err := ManifestLimited("snapshot", int64(len(inputs["snapshot"])))
	if err != nil || snapshot.Version != 2 || snapshot.LeadPrompt == nil || snapshot.LeadPrompt.Text != "private saved LD" || snapshot.LeadPrompt.Source != "custom" || n != int64(len(inputs["snapshot"])) {
		t.Fatalf("bounded snapshot decode: %+v %d %v", snapshot, n, err)
	}
	if quiet, err := ManifestReadOnly("snapshot"); err != nil || !reflect.DeepEqual(quiet, snapshot) {
		t.Fatalf("quiet snapshot decode differs: %+v %v", quiet, err)
	}
	for id, input := range inputs {
		dir, _ := Dir(id)
		path := filepath.Join(dir, "manifest.json")
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		entries, dirErr := os.ReadDir(dir)
		if err != nil || dirErr != nil || string(data) != input || !os.SameFile(files[id], after) || !files[id].ModTime().Equal(after.ModTime()) || len(entries) != 1 {
			t.Fatalf("quiet/bounded read changed %s", id)
		}
	}
	listed.Lock()
	sameCache := reflect.DeepEqual(cache, listed.runs)
	listed.Unlock()
	unreadable.Lock()
	sameHealth := scanned == unreadable.scanned && reflect.DeepEqual(broken, unreadable.runs)
	unreadable.Unlock()
	if !sameCache || !sameHealth || !reflect.DeepEqual(warnings, statefile.Warnings()) {
		t.Fatal("quiet reads changed cache, health, or published warnings")
	}
	legacy, err = Manifest("legacy")
	if err != nil || legacy.Version != manifestKind.Current || legacy.LeadPrompt != nil {
		t.Fatalf("ordinary shared decode: %+v %v", legacy, err)
	}
	dir, _ := Dir("legacy")
	backups, err := filepath.Glob(filepath.Join(dir, "manifest.json.pre-v*"))
	data, readErr := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil || readErr != nil || len(backups) != 0 || string(data) != inputs["legacy"] {
		t.Fatalf("ordinary lazy read changed historical input: %v %v", backups, err)
	}
	legacy.Title = "updated after observation"
	if err := Write(legacy.ID, "manifest.json", legacy); err != nil {
		t.Fatal(err)
	}
	backups, err = filepath.Glob(filepath.Join(dir, "manifest.json.pre-v2-*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("first write lost migration backup: %v %v", backups, err)
	}
	if data, err := os.ReadFile(backups[0]); err != nil || string(data) != inputs["legacy"] {
		t.Fatalf("migration backup lost original bytes: %s %v", data, err)
	}
	if _, err := Manifest("future"); err != nil || len(statefile.Warnings()) != len(warnings)+1 {
		t.Fatalf("ordinary future warning lost: %v", err)
	}
}
