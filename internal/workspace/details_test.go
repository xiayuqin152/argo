package workspace

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestCleanNotes(t *testing.T) {
	got, err := CleanNotes("  # 结论\r\n- 等 **SCM**\r\n")
	if err != nil || got != "# 结论\n- 等 **SCM**" {
		t.Fatalf("CleanNotes = %q, %v", got, err)
	}
	if got, err := CleanNotes("  \n\t "); err != nil || got != "" {
		t.Fatalf("empty note = %q, %v", got, err)
	}
	if _, err := CleanNotes(strings.Repeat("字", maxNotesRunes+1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversize note: %v", err)
	}
	if _, err := CleanNotes("a\x07b"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("control character: %v", err)
	}
	// A lone carriage return is a control character; CRLF was normalized.
	if _, err := CleanNotes("a\rb"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("lone CR: %v", err)
	}
}

func TestCleanLink(t *testing.T) {
	got, err := CleanLink(Link{ID: "given", Kind: LinkMR, Title: "  账单 MR ", URL: " https://code.example.com/a/b/merge_requests/1 "})
	if err != nil || got != (Link{Kind: LinkMR, Title: "账单 MR", URL: "https://code.example.com/a/b/merge_requests/1"}) {
		t.Fatalf("CleanLink = %+v, %v", got, err)
	}
	for _, l := range []Link{
		{Kind: "issue", Title: "t", URL: "https://example.com"},
		{Kind: LinkDoc, Title: " ", URL: "https://example.com"},
		{Kind: LinkDoc, Title: strings.Repeat("字", maxLinkTitleRunes+1), URL: "https://example.com"},
		{Kind: LinkDoc, Title: "a\x00", URL: "https://example.com"},
		{Kind: LinkDoc, Title: "t", URL: "ftp://example.com/x"},
		{Kind: LinkDoc, Title: "t", URL: "/relative"},
		{Kind: LinkDoc, Title: "t", URL: "https://example.com/a b"},
		{Kind: LinkDoc, Title: "t", URL: "https:///no-host"},
		{Kind: LinkDoc, Title: "t", URL: "https://example.com/" + strings.Repeat("x", maxLinkURLBytes)},
	} {
		if _, err := CleanLink(l); !errors.Is(err, ErrInvalid) {
			t.Errorf("CleanLink(%+v) = %v, want ErrInvalid", l, err)
		}
	}
}

func TestWorkspaceDetailsFollowTheRecord(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "store", "workspaces.json")
	s := OpenAt(path)
	p, first, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := s.Create("另一个需求", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.Notes != "" || len(first.Links) != 0 {
		t.Fatalf("new workspace has details: %+v", first)
	}

	note, err := CleanNotes("# 结论\n- 等 SCM")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := s.SetNotes(first.ID, note, DetailsRevision(first))
	if err != nil || saved.Notes != note || saved.Updated.IsZero() {
		t.Fatalf("SetNotes: %+v %v", saved, err)
	}
	link, err := CleanLink(Link{Kind: LinkRequirement, Title: "账单 PRD", URL: "https://examplecorp.docs.example.com/docx/prd"})
	if err != nil {
		t.Fatal(err)
	}
	saved, err = s.AddLink(first.ID, link, DetailsRevision(saved))
	if err != nil || len(saved.Links) != 1 || saved.Links[0].ID == "" || saved.Links[0].Title != "账单 PRD" {
		t.Fatalf("AddLink: %+v %v", saved, err)
	}
	linkID := saved.Links[0].ID
	// The sibling never sees the first workspace's details.
	other, err := s.Get(sibling.ID)
	if err != nil || other.Notes != "" || len(other.Links) != 0 {
		t.Fatalf("sibling details: %+v %v", other, err)
	}
	// A reopened store reads them back.
	again, err := OpenAt(path).Get(first.ID)
	if err != nil || again.Notes != note || len(again.Links) != 1 || again.Links[0].ID != linkID {
		t.Fatalf("reopened details: %+v %v", again, err)
	}

	// Remove by id; a second removal (or a link of another workspace) is not found.
	if _, err := s.RemoveLink(first.ID, linkID, DetailsRevision(saved)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveLink(first.ID, linkID, DetailsForce); !errors.Is(err, ErrLinkNotFound) {
		t.Fatalf("remove again: %v", err)
	}
	if _, err := s.RemoveLink("missing-ws", linkID, DetailsForce); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove from unknown workspace: %v", err)
	}
	if _, err := s.AddLink("missing-ws", link, DetailsForce); !errors.Is(err, ErrNotFound) {
		t.Fatalf("add to unknown workspace: %v", err)
	}
	// The cap is the server's, enforced by the store so no caller can grow it.
	for i := 0; i < maxLinks; i++ {
		if _, err := s.AddLink(first.ID, link, DetailsForce); err != nil {
			t.Fatalf("link %d: %v", i, err)
		}
	}
	if _, err := s.AddLink(first.ID, link, DetailsForce); !errors.Is(err, ErrInvalid) {
		t.Fatalf("link over the cap: %v", err)
	}

	// Deleting the workspace takes the details with it; Restore brings them back.
	record, err := s.Get(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted workspace still readable: %v", err)
	}
	restored, err := s.Restore(record)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Notes != note || len(restored.Links) != maxLinks {
		t.Fatalf("restored details: notes %q links %d", restored.Notes, len(restored.Links))
	}
	// Clearing the note keeps the links.
	cleared, err := s.SetNotes(first.ID, "", DetailsRevision(restored))
	if err != nil || cleared.Notes != "" || len(cleared.Links) != maxLinks {
		t.Fatalf("clear note: %+v %v", cleared, err)
	}
}

func TestWorkspaceDetailsRevisionConflicts(t *testing.T) {
	base := t.TempDir()
	s := OpenAt(filepath.Join(base, "store", "workspaces.json"))
	_, w, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.SetNotes(w.ID, "# 起点", DetailsRevision(w))
	if err != nil {
		t.Fatal(err)
	}
	stale := DetailsRevision(first)
	agent, err := s.SetNotes(w.ID, "# 起点\n- Agent：MR 已合并", stale)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.SetNotes(w.ID, "# 起点\n- 用户：补充排期", stale)
	var conflict *DetailsConflictError
	if !errors.As(err, &conflict) || conflict.Current.Notes != agent.Notes {
		t.Fatalf("stale note write: %+v %v", conflict, err)
	}
	current, err := s.Get(w.ID)
	if err != nil || current.Notes != agent.Notes {
		t.Fatalf("conflict changed the note: %+v %v", current, err)
	}
	forced, err := s.SetNotes(w.ID, "# 起点\n- 用户：补充排期", DetailsForce)
	if err != nil || forced.Notes != "# 起点\n- 用户：补充排期" {
		t.Fatalf("forced note: %+v %v", forced, err)
	}

	link := Link{Kind: LinkDoc, Title: "技术方案", URL: "https://example.com/design"}
	if _, err := s.AddLink(w.ID, link, stale); !errors.As(err, &conflict) {
		t.Fatalf("stale link add: %v", err)
	}
	linked, err := s.AddLink(w.ID, link, DetailsRevision(forced))
	if err != nil || len(linked.Links) != 1 {
		t.Fatalf("add link: %+v %v", linked, err)
	}
	linkID := linked.Links[0].ID

	// The revision covers details, not unrelated workspace metadata.
	name := "改名"
	renamed, err := s.Update(w.ID, &name, nil)
	if err != nil || DetailsRevision(renamed) != DetailsRevision(linked) {
		t.Fatalf("rename invented a details conflict: %+v %v", renamed, err)
	}
	changed, err := s.SetNotes(w.ID, "链接期间备注也变了", DetailsRevision(linked))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveLink(w.ID, linkID, DetailsRevision(linked)); !errors.As(err, &conflict) {
		t.Fatalf("stale link removal: %v", err)
	}
	removed, err := s.RemoveLink(w.ID, linkID, DetailsRevision(changed))
	if err != nil || len(removed.Links) != 0 {
		t.Fatalf("remove with shared revision: %+v %v", removed, err)
	}
}
