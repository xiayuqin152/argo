package quickcommands

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
)

func TestCurrentReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	oldCurrent, envErr := strconv.Atoi(os.Getenv("ARGO_DOWNGRADE_PREV_QUICKCOMMANDS_CURRENT"))
	if root == "" || envErr != nil {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	path := filepath.Join(root, FileName)
	s := OpenAt(path)
	want := Item{ID: "recipe", Name: "检查分支", Kind: KindAgent, CLI: "codex", Prompt: "检查 {workspace} 的 {branch} 与 {file}", CWD: CWD{Kind: CWDCurrent}, Target: TargetNew}
	if os.Getenv("ARGO_DOWNGRADE_PHASE") == "write" {
		global, err := s.Create("", want)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Create("project", want); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".id", []byte(global.ID), 0600); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".before", b, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	before, err := os.ReadFile(path + ".before")
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var original file
	if err := json.Unmarshal(before, &original); err != nil || original.Version != 3 {
		t.Fatalf("expected recipe v3: %+v, %v", original, err)
	}
	global, project, err := s.List("project")
	if err != nil || !reflect.DeepEqual(project, original.Projects["project"]) {
		t.Fatalf("project recipes after downgrade: %+v, want %+v, %v", project, original.Projects["project"], err)
	}
	if oldCurrent >= original.Version {
		// The previous release writes this format, so its ordinary delete
		// must survive the round trip.
		if bytes.Equal(before, after) || len(global) != 0 {
			t.Fatalf("previous release's delete was lost: %+v, changed=%v", global, !bytes.Equal(before, after))
		}
	} else {
		if !bytes.Equal(before, after) || !reflect.DeepEqual(global, original.Global) {
			t.Fatalf("previous release changed v%d recipes: %+v", original.Version, global)
		}
	}
	if _, err := s.Create("", want); err != nil {
		t.Fatal("current release cannot write again:", err)
	}
	t.Logf("v%d recipes survived the previous release; current writer works", original.Version)
}
