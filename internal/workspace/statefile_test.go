package workspace

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

func TestWorkspaceDetailsRequireVersion4AndSurviveDowngrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	prior := a2Workspaces(t)
	// Development builds already saved details at v3. Upgrading those files
	// must preserve the existing text as well as protect subsequent edits.
	prior.Workspaces[0].Notes = "已有的备注"
	prior.Workspaces[0].Links = []Link{{ID: "existing-link", Kind: LinkDoc, Title: "已有文档", URL: "https://example.com/doc"}}
	raw, err := json.Marshal(prior)
	if err != nil {
		t.Fatal(err)
	}
	statefiletest.Write(t, path, raw)
	s := OpenAt(path)
	w := prior.Workspaces[0]
	upgraded, err := s.Get(w.ID)
	if err != nil || upgraded.Notes != w.Notes || !reflect.DeepEqual(upgraded.Links, w.Links) {
		t.Fatalf("v3 details after upgrade: %+v, %v", upgraded, err)
	}
	notes := "# 需求背景\n- 用户写的备注"
	noted, err := s.SetNotes(w.ID, notes, DetailsRevision(upgraded))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := s.AddLink(w.ID, Link{Kind: LinkMR, Title: "MR !42", URL: "https://example.com/mr/42"}, DetailsRevision(noted))
	if err != nil {
		t.Fatal(err)
	}
	before := statefiletest.Read(t, path)
	var disk file
	if err := json.Unmarshal(before, &disk); err != nil || disk.Version != 5 {
		t.Fatalf("notes/links preserved at current version 5: version=%d, %v", disk.Version, err)
	}
	backups := statefiletest.Siblings(t, path, ".pre-v5-")
	if len(backups) != 1 || !bytes.Equal(statefiletest.Read(t, backups[0]), raw) {
		t.Fatalf("v3 upgrade did not preserve the original: %v", backups)
	}
	old := *stateKind
	old.Current, old.Steps = 3, nil // 1.0.10's version declaration
	doc, err := old.Load(path)
	if err != nil || !doc.ReadOnly {
		t.Fatalf("old reader must be read-only: %+v, %v", doc, err)
	}
	var ro *statefile.ReadOnlyError
	if err := old.Write(path, struct {
		Version int `json:"version"`
	}{3}); !errors.As(err, &ro) {
		t.Fatalf("old writer must refuse a v4 file: %v", err)
	}
	if !bytes.Equal(statefiletest.Read(t, path), before) {
		t.Fatal("old writer changed the file")
	}
	again, err := OpenAt(path).Get(w.ID)
	if err != nil || again.Notes != notes || !reflect.DeepEqual(again.Links, saved.Links) {
		t.Fatalf("details after downgrade: %+v, %v", again, err)
	}
}

func TestProjectGroupsPinsRequireV5AndSurviveDowngrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	s := OpenAt(path)
	p, w, err := s.CreateProject("项目", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	v4 := statefiletest.WithVersion(t, statefiletest.Read(t, path), 4)
	statefiletest.Write(t, path, v4)

	upgraded := OpenAt(path)
	if _, err := upgraded.Get(w.ID); err != nil {
		t.Fatal(err)
	}
	var head struct{ Version int }
	if err := json.Unmarshal(statefiletest.Read(t, path), &head); err != nil || head.Version != 5 {
		t.Fatalf("v4→v5 upgrade: %+v %v", head, err)
	}
	backups := statefiletest.Siblings(t, path, ".pre-v5-")
	if len(backups) != 1 || !bytes.Equal(statefiletest.Read(t, backups[0]), v4) {
		t.Fatalf("v4 backup: %v", backups)
	}
	layout, err := upgraded.CreateProjectGroup("平台", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	layout, err = upgraded.SetWorkspacePinned(w.ID, true, "")
	if err != nil || len(layout.Groups) != 1 || !reflect.DeepEqual(layout.PinnedWorkspaces, []string{w.ID}) {
		t.Fatalf("groups/pins: %+v %v", layout, err)
	}
	before := statefiletest.Read(t, path)

	// Argo 1.0.11 understands v4. It can display v5 records but every write is
	// refused, so its next save cannot erase the groups or pins it does not know.
	oldKind := *stateKind
	oldKind.Current = 4
	oldKind.Steps = []statefile.Step{{From: 3, Up: statefile.SameShape}}
	doc, err := oldKind.Load(path)
	if err != nil || !doc.ReadOnly {
		t.Fatalf("1.0.11 reader: %+v %v", doc, err)
	}
	old := &Store{path: path, kind: &oldKind}
	if _, err := old.Get(w.ID); err != nil {
		t.Fatalf("1.0.11 cannot display v5 Workspace: %v", err)
	}
	_, err = old.SetNotify(w.ID, "all")
	var ro *statefile.ReadOnlyError
	if !errors.As(err, &ro) || ro.Version != 5 {
		t.Fatalf("1.0.11 writer over v5: %v", err)
	}
	if after := statefiletest.Read(t, path); !bytes.Equal(after, before) {
		t.Fatal("1.0.11 changed v5 bytes")
	}
	after, err := upgraded.ProjectLayout()
	if err != nil || !reflect.DeepEqual(after, layout) {
		t.Fatalf("layout after downgrade: %+v %+v %v", after, layout, err)
	}
	if _, err := upgraded.SetNotify(w.ID, "all"); err != nil {
		t.Fatalf("current writer after downgrade: %v", err)
	}
}

// a2Workspaces is what the A2 sample holds, read through A2's own types.
func a2Workspaces(t *testing.T) file {
	t.Helper()
	var f file
	if err := json.Unmarshal(statefiletest.A2(t, "config/workspaces.json"), &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func sameView(t *testing.T, s *Store, want file) {
	t.Helper()
	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != len(want.Workspaces) {
		t.Fatalf("workspaces %d, want %d", len(list), len(want.Workspaces))
	}
	for i, w := range list {
		e := want.Workspaces[i]
		if w.ID != e.ID || w.Name != e.Name || w.ProjectID != e.ProjectID || !w.Updated.Equal(e.Updated) {
			t.Fatalf("workspace %d: %+v, want %+v", i, w, e)
		}
		if len(w.Roots) != len(want.Projects[0].Roots) || w.Roots[0].Path != want.Projects[0].Roots[0].Path {
			t.Fatalf("roots %+v", w.Roots)
		}
	}
	projects, err := s.Projects()
	if err != nil || len(projects) != 1 || projects[0].ID != want.Projects[0].ID || projects[0].Name != want.Projects[0].Name {
		t.Fatalf("projects %+v %v", projects, err)
	}
}

func TestA2WorkspacesUpgradeAndStayWritable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	raw := statefiletest.Install(t, "config/workspaces.json", path)
	s := OpenAt(path)
	sameView(t, s, a2Workspaces(t))
	var head struct{ Version int }
	if err := json.Unmarshal(statefiletest.Read(t, path), &head); err != nil || head.Version != 5 {
		t.Fatalf("upgraded version: %+v %v", head, err)
	}
	backups := statefiletest.Siblings(t, path, ".pre-v5-")
	if len(backups) != 1 || !bytes.Equal(statefiletest.Read(t, backups[0]), raw) {
		t.Fatalf("upgrade backup: %v", backups)
	}
	if _, err := s.Create("第三个", a2Workspaces(t).Projects[0].ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.List(); len(got) != 3 {
		t.Fatalf("after create: %d", len(got))
	}
}

func TestWorkspaceUpgradeRereadsAfterConcurrentUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	raw := []byte(`{"version":3,"projects":[{"id":"p"}],"workspaces":[{"id":"w","projectId":"p","name":"original"}]}`)
	statefiletest.Write(t, path, raw)

	// Pause the query during its in-memory upgrade of the original bytes.
	// A second Store can then migrate those bytes and save a new name.
	stale, resume := make(chan struct{}), make(chan struct{})
	k := *stateKind
	k.Steps = []statefile.Step{
		{From: 3, Up: func(b []byte) ([]byte, error) {
			close(stale)
			<-resume
			return statefile.SameShape(b)
		}},
		{From: 4, Up: statefile.SameShape},
	}
	reader := &Store{path: path, kind: &k}
	type result struct {
		name string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		w, err := reader.Get("w")
		got <- result{w.Name, err}
	}()
	select {
	case <-stale:
	case r := <-got:
		t.Fatalf("read did not start the upgrade: %+v", r)
	}
	_, updateErr := OpenAt(path).Update("w", ptr("renamed"), nil)
	close(resume)
	if r := <-got; r.err != nil || updateErr != nil || r.name != "renamed" {
		t.Fatalf("read = %+v, update error = %v", r, updateErr)
	}
	w, err := OpenAt(path).GetReadOnly("w")
	if err != nil || w.Name != "renamed" {
		t.Fatalf("saved workspace = %q, %v", w.Name, err)
	}
	if backups := statefiletest.Siblings(t, path, ".pre-v5-"); len(backups) != 1 || !bytes.Equal(statefiletest.Read(t, backups[0]), raw) {
		t.Fatalf("expected exactly one backup of the original document: %v", backups)
	}
}

// sampleStep3to4 is the sample upgrade D68 asks for: version 4 has no real
// format change yet, so the step only records where the document came from.
// It proves the path old file → backup → step → atomic write → read back.
func sampleStep3to4(b []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	m["upgradedFrom"] = json.RawMessage("3")
	return json.Marshal(m)
}

func kindV4(steps ...statefile.Step) *statefile.Kind {
	k := *stateKind
	k.Current = 4
	k.Steps = steps
	return &k
}

func TestWorkspacesUpgradeFrom3To4ThroughTheSampleStep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	raw := statefiletest.Install(t, "config/workspaces.json", path)
	s := &Store{path: path, kind: kindV4(statefile.Step{From: 3, Up: sampleStep3to4})}
	sameView(t, s, a2Workspaces(t))
	var disk map[string]json.RawMessage
	if err := json.Unmarshal(statefiletest.Read(t, path), &disk); err != nil {
		t.Fatal(err)
	}
	if string(disk["version"]) != "4" || string(disk["upgradedFrom"]) != "3" {
		t.Fatalf("on disk: version %s upgradedFrom %s", disk["version"], disk["upgradedFrom"])
	}
	backups := statefiletest.Siblings(t, path, ".pre-v4-")
	if len(backups) != 1 || !bytes.Equal(statefiletest.Read(t, backups[0]), raw) {
		t.Fatalf("pre-upgrade backup %v", backups)
	}
	if _, err := s.Create("升级后新建", a2Workspaces(t).Projects[0].ID); err != nil {
		t.Fatal(err)
	}
	// Without the step the same build cannot read version 3: nothing is
	// shown and nothing is written, instead of a reset.
	path2 := filepath.Join(t.TempDir(), "workspaces.json")
	statefiletest.Install(t, "config/workspaces.json", path2)
	s2 := &Store{path: path2, kind: kindV4()}
	if list, err := s2.List(); err != nil || len(list) != 0 {
		t.Fatalf("no step: %v %v", list, err)
	}
	var ro *statefile.ReadOnlyError
	if _, _, err := s2.CreateProject("x", t.TempDir()); !errors.As(err, &ro) {
		t.Fatalf("no step, write: %v", err)
	}
	if !bytes.Equal(statefiletest.Read(t, path2), statefiletest.A2(t, "config/workspaces.json")) {
		t.Fatal("no step: file changed")
	}
}

func TestNewerWorkspacesFileIsReadOnlyNotRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	newer := statefiletest.WithVersion(t, statefiletest.A2(t, "config/workspaces.json"), 6)
	statefiletest.Write(t, path, newer)
	s := OpenAt(path)
	sameView(t, s, a2Workspaces(t))
	_, err := s.Create("x", a2Workspaces(t).Projects[0].ID)
	var ro *statefile.ReadOnlyError
	if !errors.As(err, &ro) || !strings.Contains(err.Error(), "升级") {
		t.Fatalf("write over newer: %v", err)
	}
	if !bytes.Equal(statefiletest.Read(t, path), newer) {
		t.Fatal("newer file changed")
	}
	// A development-era version 2 is shown as nothing, kept, and explained.
	statefiletest.Write(t, path, statefiletest.WithVersion(t, statefiletest.A2(t, "config/workspaces.json"), 2))
	if list, err := s.List(); err != nil || len(list) != 0 {
		t.Fatalf("v2: %v %v", list, err)
	}
}

func TestWorkspaceDetailsSurviveV4UpgradeAndOldWriterRefusal(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "workspaces.json")
	s := OpenAt(path)
	_, w, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	noted, err := s.SetNotes(w.ID, "# 不能丢的备注", DetailsRevision(w))
	if err != nil {
		t.Fatal(err)
	}
	linked, err := s.AddLink(w.ID, Link{Kind: LinkDoc, Title: "设计", URL: "https://example.com/design"}, DetailsRevision(noted))
	if err != nil {
		t.Fatal(err)
	}
	statused, err := s.SetStatus(w.ID, StatusInReview)
	if err != nil {
		t.Fatal(err)
	}
	// Builds that already had notes wrote them into a v3 document. The shape-
	// preserving upgrade must keep those fields and leave a byte-for-byte backup.
	v3 := statefiletest.WithVersion(t, statefiletest.Read(t, path), 3)
	statefiletest.Write(t, path, v3)
	upgraded := OpenAt(path)
	got, err := upgraded.Get(w.ID)
	if err != nil || got.Notes != noted.Notes || len(got.Links) != 1 || got.Links[0].ID != linked.Links[0].ID || got.Status != statused.Status {
		t.Fatalf("upgraded details/status: %+v %v", got, err)
	}
	var head struct{ Version int }
	if err := json.Unmarshal(statefiletest.Read(t, path), &head); err != nil || head.Version != 5 {
		t.Fatalf("upgraded version: %+v %v", head, err)
	}
	backups := statefiletest.Siblings(t, path, ".pre-v5-")
	if len(backups) != 1 || !bytes.Equal(statefiletest.Read(t, backups[0]), v3) {
		t.Fatalf("details upgrade backup: %v", backups)
	}

	// A rollback that only understands v3 can inspect the record, but its next
	// rename/write must not erase the v4 details it does not understand.
	oldKind := *stateKind
	oldKind.Current = 3
	oldKind.Steps = nil
	old := &Store{path: path, kind: &oldKind}
	before := statefiletest.Read(t, path)
	name := "旧版改名"
	_, err = old.Update(w.ID, &name, nil)
	var ro *statefile.ReadOnlyError
	if !errors.As(err, &ro) || ro.Version != 5 {
		t.Fatalf("v3 writer over current details: %v", err)
	}
	if after := statefiletest.Read(t, path); !bytes.Equal(after, before) || !bytes.Contains(after, []byte("不能丢的备注")) || !bytes.Contains(after, []byte(StatusInReview)) {
		t.Fatalf("old writer changed v4 details/status: %s", after)
	}
}

func TestCorruptWorkspacesFileIsQuarantined(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	statefiletest.Write(t, path, []byte(`{"version":3,"projects":[`))
	s := OpenAt(path)
	if list, err := s.List(); err != nil || len(list) != 0 {
		t.Fatalf("%v %v", list, err)
	}
	q := statefiletest.Siblings(t, path, ".invalid-")
	if len(q) != 1 || string(statefiletest.Read(t, q[0])) != `{"version":3,"projects":[` {
		t.Fatalf("quarantine %v", q)
	}
	if _, _, err := s.CreateProject("新项目", dir); err != nil {
		t.Fatal(err)
	}
}

func TestOneBadWorkspaceRecordIsIsolated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.json")
	want := a2Workspaces(t)
	f := a2Workspaces(t)
	f.Workspaces = append(f.Workspaces, Workspace{ID: "orphan", ProjectID: "gone", Name: "孤儿"}, Workspace{ID: f.Workspaces[0].ID, ProjectID: f.Projects[0].ID, Name: "重复"})
	b, _ := json.Marshal(f)
	statefiletest.Write(t, path, b)
	s := OpenAt(path)
	sameView(t, s, want)
	q := statefiletest.Siblings(t, path, ".invalid-items-")
	if len(q) != 1 || !strings.Contains(string(statefiletest.Read(t, q[0])), "孤儿") || !strings.Contains(string(statefiletest.Read(t, q[0])), "重复") {
		t.Fatalf("isolated %v", q)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	// Written back without them: the next read does not isolate again.
	sameView(t, s, want)
	if q2 := statefiletest.Siblings(t, path, ".invalid-items-"); len(q2) != 1 {
		t.Fatalf("isolated again: %v", q2)
	}
}

func TestA2RetiredTasksReadBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "retired-tasks.json")
	statefiletest.Install(t, "config/retired-tasks.json", path)
	r := OpenRetiredAt(path)
	if ok, err := r.Has("old-task"); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if err := r.Add("new-task"); err != nil {
		t.Fatal(err)
	}
	statefiletest.Write(t, path, []byte("{"))
	if ok, err := r.Has("old-task"); err != nil || ok {
		t.Fatalf("corrupt: %v %v", ok, err)
	}
	if q := statefiletest.Siblings(t, path, ".invalid-"); len(q) != 1 {
		t.Fatalf("not quarantined: %v", q)
	}
}
