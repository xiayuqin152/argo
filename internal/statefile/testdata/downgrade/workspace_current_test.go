package workspace

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestCurrentReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	if root == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	path := filepath.Join(root, "workspaces.json")
	idPath := filepath.Join(root, "workspace-id")
	s := OpenAt(path)
	const notes = "# 需求背景\n- 用户写的备注\n- keep `\\` and 中文"
	link := Link{Kind: LinkMR, Title: "MR !42", URL: "https://example.com/mr/42?a=1&b=2"}
	if os.Getenv("ARGO_DOWNGRADE_PHASE") == "write" {
		_, w, err := s.CreateProject("降级测试", root)
		if err != nil {
			t.Fatal(err)
		}
		noted, err := s.SetNotes(w.ID, notes, DetailsRevision(w))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddLink(w.ID, link, DetailsRevision(noted)); err != nil {
			t.Fatal(err)
		}
		// Persist the external-worktree selections in the same v5 document.
		// The storage check needs no Git discovery or real checkout mutation.
		f, err := s.read()
		if err != nil {
			t.Fatal(err)
		}
		f.Projects[0].ScanRoots = []string{root}
		f.Projects[0].ExternalWorktrees = []ExternalWorktree{{Path: filepath.Join(root, "external"), Adopted: true}}
		// Consultation questions, evidence and answers are user content, also
		// protected by v4 against the previous release's v3 writer.
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		f.Workspaces[0].Consults = []Consultation{{ID: "consult-1", Question: "如何修复？", Evidence: "用户提供的证据", Created: now,
			Targets: []ConsultTarget{{Run: "run-a", Name: "Codex", Engine: "codex", Autonomy: "readonly",
				Replies: []ConsultReply{{ID: "reply-1", Question: "请说明依据", Status: ConsultAnswered, FromTurn: 3,
					Prompt: "prompt-1", Answer: "保留这份回答", Created: now, Updated: now.Add(time.Minute), AnsweredAt: now.Add(time.Minute)}}},
				{Run: "run-b", Name: "Claude", Engine: "claude", Replies: []ConsultReply{{ID: "reply-2", Status: ConsultError, Error: "等待用户重试", Created: now, Updated: now}}}}}}
		if err := s.write(f); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateProjectGroup("降级项目组", w.ProjectID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetWorkspacePinned(w.ID, true, ""); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(idPath, []byte(w.ID), 0600); err != nil {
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
	id, err := os.ReadFile(idPath)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path + ".before")
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("old release changed workspace bytes: %v", err)
	}
	var original file
	if err := json.Unmarshal(before, &original); err != nil || original.Version != 5 {
		t.Fatalf("expected v5: %+v, %v", original, err)
	}
	w, err := s.Get(string(id))
	if err != nil || w.Notes != notes || !reflect.DeepEqual(w.Links, original.Workspaces[0].Links) || len(w.Links) != 1 || w.Links[0].Title != link.Title || w.Links[0].URL != link.URL {
		t.Fatalf("workspace details after downgrade: %+v, %v", w, err)
	}
	if !reflect.DeepEqual(w.Consults, original.Workspaces[0].Consults) || len(w.Consults) != 1 || len(w.Consults[0].Targets) != 2 {
		t.Fatalf("workspace consultations after downgrade: %+v", w.Consults)
	}
	p, err := s.GetProject(w.ProjectID)
	if err != nil || !reflect.DeepEqual(p.ScanRoots, []string{root}) || !reflect.DeepEqual(p.ExternalWorktrees, []ExternalWorktree{{Path: filepath.Join(root, "external"), Adopted: true}}) {
		t.Fatalf("external worktree selections after downgrade: %+v, %v", p, err)
	}
	layout, err := s.ProjectLayout()
	if err != nil || len(layout.Groups) != 1 || layout.Groups[0].Name != "降级项目组" || !reflect.DeepEqual(layout.Groups[0].ProjectIDs, []string{w.ProjectID}) || !reflect.DeepEqual(layout.PinnedWorkspaces, []string{w.ID}) {
		t.Fatalf("groups/pins after downgrade: %+v, %v", layout, err)
	}
	if _, err := s.SetNotify(w.ID, "all"); err != nil {
		t.Fatal("current release cannot write after downgrade:", err)
	}
	t.Log("workspace details, external selections, Project group and pin survived; current writer works")
}
