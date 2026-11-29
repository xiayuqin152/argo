package providers

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestTaskMetadataCacheChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	m, task := metadataReuseFixture(t)
	meta, err := ReadTask("worker")
	if err != nil {
		t.Fatal(err)
	}
	meta.Name, meta.Profile = "aaaa", "profile-one"
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	var loader Loader
	loader.Load(m)
	path := filepath.Join(task, "meta.json")
	check := func(name, profile string) {
		t.Helper()
		s, ok := loader.Refresh(m)
		got, present := loader.TaskMetadata()["worker"]
		if !ok || !present || got.Name != name || got.Profile != profile || len(s.Warnings) != 0 || lastAssistant(metadataReuseAgent(t, s)) != "generation 0" {
			t.Fatalf("metadata update or unchanged transcript lost: name=%q profile=%q warnings=%v", got.Name, got.Profile, s.Warnings)
		}
		if a := metadataReuseAgent(t, s); a.Profile != profile || a.Name != name+" · "+got.CLI {
			t.Fatalf("cached agent kept an old name/profile: %q %q", a.Name, a.Profile)
		}
	}
	check("aaaa", "profile-one")
	// A same-inode, same-size rewrite with its old mtime restored is still a
	// change. Reading the file itself may change atime, which is not identity.
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(data, []byte(`"aaaa"`)) != 1 {
		t.Fatal("fixture name is not unique")
	}
	updated := bytes.ReplaceAll(data, []byte(`"aaaa"`), []byte(`"bbbb"`))
	if bytes.Equal(data, updated) || len(updated) != len(data) {
		t.Fatal("fixture did not make a same-size name change")
	}
	if err := os.WriteFile(path, updated, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("fixture changed more than contents/ctime", err)
	}
	check("bbbb", "profile-one")

	meta, err = ReadTask("worker")
	if err != nil {
		t.Fatal(err)
	}
	meta.Name, meta.Profile = "cccc", "profile-two"
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	after, err = os.Stat(path)
	if err != nil || os.SameFile(before, after) {
		t.Fatal("fixture did not atomically replace metadata", err)
	}
	check("cccc", "profile-two")

	// A cached member moved out of this run must not retain membership or a
	// last-load TaskMetadata entry after the updated record is observed.
	meta.Run = "another-team"
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	s, ok := loader.Refresh(m)
	if !ok || len(s.Agents) != 1 || len(loader.TaskMetadata()) != 0 {
		t.Fatal("cached metadata retained a foreign-run member")
	}
}

func TestTaskMetadataCacheFailedReads(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, failure := range []string{"deleted", "io-error", "incomplete"} {
		t.Run(failure, func(t *testing.T) {
			m, task := metadataReuseFixture(t)
			path := filepath.Join(task, "meta.json")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var loader Loader
			loader.Load(m)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			switch failure {
			case "io-error":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			case "incomplete":
				if err := os.WriteFile(path, []byte(`{"version":2,"id":"worker",`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				s, ok := loader.Refresh(m)
				if !ok || len(s.Warnings) == 0 || len(loader.TaskMetadata()) != 0 || loader.state.tasks.tasks["worker"].stamp != "" {
					t.Fatal("failed/incomplete metadata was reused as a successful read")
				}
			}
			if failure != "deleted" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			s, ok := loader.Refresh(m)
			if !ok || len(s.Warnings) != 0 || len(loader.TaskMetadata()) != 1 || lastAssistant(metadataReuseAgent(t, s)) != "generation 0" || len(metadataReuseAgent(t, s).Entries) != 1 {
				t.Fatal("a failed read poisoned recovery or duplicated the transcript")
			}
		})
	}
}
