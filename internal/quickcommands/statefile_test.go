package quickcommands

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/statefile/statefiletest"
)

func TestA2QuickCommandsReadBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	raw := statefiletest.Install(t, "state/"+FileName, path)
	s := OpenAt(path)
	global, project, err := s.List("proj-1")
	if err != nil || len(global) != 1 || len(project) != 1 {
		t.Fatalf("%+v %+v %v", global, project, err)
	}
	if global[0].Name != "构建" || global[0].Command != "make build" || !global[0].AppendEnter || project[0].CLI != "claude" || project[0].CWD.Path != "/work/repo-a" || project[0].Target != TargetNew {
		t.Fatalf("read back %+v %+v", global[0], project[0])
	}
	// A2 wrote version 1; the 1→2 (message kind) and 2→3 (agent recipes)
	// steps are SameShape and keep every item.
	if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 3`) {
		t.Fatalf("not upgraded: %s", statefiletest.Read(t, path))
	}
	if b := statefiletest.Siblings(t, path, ".pre-v3-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
		t.Fatalf("backup %v", b)
	}
	if _, err := s.Create("", Item{Name: "测试", Kind: KindShell, Command: "go test", CWD: CWD{Kind: CWDProject}, Target: TargetCurrent}); err != nil {
		t.Fatal(err)
	}
}
