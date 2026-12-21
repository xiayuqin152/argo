package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/rgdist/rgtest"
	"loom/internal/sessions"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestVaultMetadataPageSourcesAndOptions(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "parent")
	nested := sessionRoot(t, &env{home: home}, "parent/nested")
	parent, err := workspacetest.Create(s.WS, "parent", []workspace.Root{{Path: root}})
	if err != nil {
		t.Fatal(err)
	}
	child, err := workspacetest.Create(s.WS, "child", []workspace.Root{{Path: nested}})
	if err != nil {
		t.Fatal(err)
	}
	// Only the parent copies match. One shares its native ID with the
	// nested workspace and only one of the two parent copies is starred.
	const id = "shared"
	for _, dir := range []string{root, filepath.Join(root, "src"), nested} {
		path := writeClaudeSession(t, home, dir, id, "First prompt", "native")
		if err := os.Chtimes(path, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	writeClaudeSession(t, home, root, "unrelated", "other", "other")
	writeClaudeSession(t, home, home, "outside", "other", "other")
	run := model.Manifest{Version: 1, ID: store.NewID(), RootSessionID: id, Title: "Manual", Created: time.Now(),
		Profile: model.Profile{Engine: "claude", Name: "missing"}}
	if err := store.Create(run); err != nil {
		t.Fatal(err)
	}
	vaultEndScan(t, s)
	list, _ := s.sessions.Snapshot()
	var sources []string
	for _, sess := range list {
		if sess.ID == id && sess.CWD != nested {
			sources = append(sources, sessions.SessionSource(sess))
		}
	}
	if len(sources) != 2 || sources[0] >= sources[1] {
		t.Fatalf("expected ordered physical sources, got %v", sources)
	}
	if err := s.sessions.SetFavorite(t.Context(), "claude", id, sources[1], true); err != nil {
		t.Fatal(err)
	}
	projects := []vaultOption{{parent.ProjectID, "parent"}, {child.ProjectID, "child"}, {"other", "其他"}}
	workspaces := []vaultOption{{parent.ID, "parent"}, {child.ID, "child"}}
	base := "/api/sessions/vault?ws=" + parent.ID + "&limit=1&q=MANUAL%0Afirst"
	for _, tc := range []struct{ offset, next int }{{0, 1}, {1, 0}, {2, 0}, {1000000, 0}} {
		offset := tc.offset
		w := vaultBodyRequest(s, fmt.Sprintf("%s&offset=%d", base, offset))
		var page struct {
			vaultBodyResponse
			Projects, Workspaces []vaultOption
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK {
			t.Fatalf("offset %d: status %d, error %v", offset, w.Code, err)
		}
		if page.Total != 2 || page.Offset != offset || page.NextOffset != tc.next ||
			!slices.Equal(page.Projects, projects) || !slices.Equal(page.Workspaces, workspaces) {
			t.Fatalf("offset %d lost total or full snapshot options: %+v", offset, page)
		}
		if offset >= 2 {
			if page.Sessions == nil || len(page.Sessions) != 0 {
				t.Fatalf("past-end page: %#v", page.Sessions)
			}
			continue
		}
		if len(page.Sessions) != 1 {
			t.Fatalf("offset %d: %d rows", offset, len(page.Sessions))
		}
		row := page.Sessions[0]
		if row.Source != sources[offset] || row.Favorite != (offset == 1) || row.Title != run.Title ||
			row.ProfileMissing != run.Profile.Name || row.WS != parent.ID || row.Context != "root:"+root {
			t.Fatalf("offset %d: %+v", offset, row)
		}
	}
	got := decodeVaultBody(t, vaultBodyRequest(s, base+"&favorites=1"))
	if got.Total != 1 || len(got.Sessions) != 1 || got.Sessions[0].Source != sources[1] {
		t.Fatalf("favorite must be selected before paging: %+v", got)
	}
}

func TestSessionListSharedAndNestedRoots(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	root := sessionRoot(t, &env{home: home}, "shared")
	child := sessionRoot(t, &env{home: home}, "shared/child")
	project, _, err := s.WS.CreateProject("parent", root)
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.WS.Create("current", project.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, nested, err := s.WS.CreateProject("nested", child)
	if err != nil {
		t.Fatal(err)
	}
	name := "leaf"
	if _, err := s.WS.Update(nested.ID, &name, nil); err != nil {
		t.Fatal(err)
	}
	writeClaudeSession(t, home, root, "same", "parent prompt", "main")
	writeClaudeSession(t, home, child, "same", "child prompt", "nested")
	writeClaudeSession(t, home, home, "same", "outside", "outside")
	get := func(query string) []sessionView {
		t.Helper()
		w := httptest.NewRecorder()
		s.listSessions(w, httptest.NewRequest(http.MethodGet, "/api/sessions?ws="+current.ID+query, nil))
		var rows []sessionView
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || w.Code != http.StatusOK || rows == nil {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body)
		}
		return rows
	}
	own := get("")
	all := get("&all=1")
	if len(own) != 2 || len(all) != 2 || all[0].Source == all[1].Source {
		t.Fatalf("inconsistent sources: own=%+v all=%+v", own, all)
	}
	for i, row := range all {
		if own[i].WS != current.ID || row.Source != own[i].Source || row.ID != "same" {
			t.Fatalf("workspace or order changed: own=%+v all=%+v", own[i], row)
		}
		if row.CWD == child {
			if row.WS != nested.ID || row.WSName != "nested / leaf" || row.Context != "root:"+child {
				t.Fatalf("nested attribution: %+v", row)
			}
		} else if row.CWD != root || row.WS != current.ID || row.WSName != "" {
			t.Fatalf("shared root: %+v", row)
		}
	}
	if rows := get("&all=1&q=CHILD"); len(rows) != 1 || rows[0].Title != "nested" {
		t.Fatalf("first prompt search: %+v", rows)
	}
	if rows := get("&q=outside"); len(rows) != 0 {
		t.Fatalf("outside source escaped scope: %+v", rows)
	}
}

func TestWriteSessionViewsMatchesArrayAndStopsOnError(t *testing.T) {
	rows := make([]sessionView, 100)
	for i := range rows {
		rows[i].ID = fmt.Sprint(i)
		rows[i].Title = strings.Repeat("中文<&>\n", 100)
	}
	for _, n := range []int{0, 1, len(rows)} {
		var got, want bytes.Buffer
		if err := json.NewEncoder(&want).Encode(rows[:n]); err != nil {
			t.Fatal(err)
		}
		if err := writeSessionViews(&got, slices.Values(rows[:n])); err != nil || !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatalf("%d rows: output differs from encoding/json, error %v", n, err)
		}
	}
	w := &failingWriter{}
	visited := 0
	err := writeSessionViews(w, func(yield func(sessionView) bool) {
		for _, row := range rows {
			visited++
			if !yield(row) {
				return
			}
		}
	})
	if err == nil || w.writes != 1 || visited == len(rows) {
		t.Fatalf("write failure: %v, writes=%d visited=%d", err, w.writes, visited)
	}
}

func TestSessionSourcesStayFixedDuringSearchAndStreaming(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, kind := range []string{"vault", "list", "task", "cwd"} {
		t.Run(kind, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			s, home := newVaultBodyCacheServer(t)
			root := sessionRoot(t, &env{home: home}, "alpha")
			ws, err := workspacetest.Create(s.WS, "W", []workspace.Root{{Path: root}})
			must(err)
			alt := filepath.Join(home, "alt")
			a, b := filepath.Join(home, ".claude"), filepath.Join(alt, ".claude")
			s.sessions.AddHome("claude", b)
			cwd := root
			if kind == "cwd" {
				cwd = filepath.Join(home, "launch")
				must(os.Symlink(root, cwd))
			}
			p := writeClaudeSession(t, home, cwd, "shared", "AlphaHit", "native-A")
			must(os.Chtimes(p, vaultEndAt, vaultEndAt))
			writeClaudeSession(t, alt, home, "shared", "outside", "native-B")
			for _, pair := range [][2]string{{a, "A-title"}, {b, "B-title"}} {
				must(store.Create(model.Manifest{
					ID: pair[1], Version: 1, LaunchID: "current", RootSessionID: "shared",
					NativeHome: pair[0], Title: pair[1], Created: vaultEndAt,
					Profile: model.Profile{Name: pair[1], Engine: "claude"},
				}))
			}
			vaultEndScan(t, s)
			if kind == "vault" {
				// Only the unrelated copy in B was submitted automatically.
				must(store.AppendAutoInput("B-title", model.AutoInput{
					At: time.Date(2026, 10, 31, 9, 0, 0, 0, time.UTC), Text: "AlphaHit", Reason: model.AutoErrorResume,
				}))
				writeAdoptProfiles(t,
					model.Profile{Name: "A-title", Engine: "claude", Command: "a-cli"},
					model.Profile{Name: "B-title", Engine: "claude", Command: "b-cli", NativeHome: b})
				s.LoginEnvPeek = func() ([]string, bool) { return []string{"CLAUDE_CONFIG_DIR=" + a}, true }
				rg := filepath.Join(home, "rg-after")
				out := filepath.Join(home, "out")
				script := fmt.Sprintf("#!/bin/sh\nset -eu\n%q \"$@\" > %q\nmv %q %q\nln -s %q %q\ncat %q\n", rgtest.Require(t), out, a, a+".old", b, a, out)
				must(os.WriteFile(rg, []byte(script), 0700))
				s.RG = func() string { return rg }
				page := decodeVaultBody(t, vaultBodyRequest(s, "/api/sessions/vault?body=1&q=AlphaHit&ws="+ws.ID))
				if page.Total != 1 || len(page.Sessions) != 1 || len(page.Sessions[0].Matches) != 1 {
					t.Fatalf("expected one matching source, got %+v", page)
				}
				row := page.Sessions[0]
				want := sessions.SessionSource(sessions.Session{Engine: "claude", ID: "shared", Home: a, Transcript: p})
				if row.Source != want || row.Matches[0].Snippet != "AlphaHit" || row.Title != "A-title" {
					t.Fatalf("source A got %q, snippet %q", row.Title, row.Matches[0].Snippet)
				}
				if !slices.Equal(row.ResumeProfiles, []string{"A-title"}) {
					t.Errorf("resume profiles changed during search: %v", row.ResumeProfiles)
				}
				if row.Matches[0].By != "" {
					t.Errorf("automatic input attributed to wrong home: %+v", row.Matches[0])
				}
				return
			}
			query := "B-title"
			change := func() {
				must(os.Rename(a, a+".old"))
				must(os.Symlink(b, a))
			}
			if kind == "task" {
				link := filepath.Join(home, "task-link")
				must(os.Symlink(b, link))
				rt := vaultEndedRuntime(model.EndExit, new(int), vaultEndAt)
				rt.LaunchID = "current"
				must(store.Write("A-title", "runtime.json", rt))
				protocolTaskFixture(t, providers.TaskMeta{
					ID: "busy", Engine: "claude", SessionID: "shared", NativeHome: link,
					Status: providers.TaskQueued, Name: "busy", Created: vaultEndAt,
				}, "")
				change = func() {
					must(os.Symlink(a, link+".new"))
					must(os.Rename(link+".new", link))
				}
				query = ""
			}
			if kind == "cwd" {
				query = ""
				change = func() {
					must(os.Symlink(alt, cwd+".new"))
					must(os.Rename(cwd+".new", cwd))
				}
			}
			// The handler resolves sources, then yields rows as the client reads.
			rows, _, err := s.sessionViewRows(t.Context(), ws, []workspace.Workspace{ws}, false, query, true)
			must(err)
			change()
			got := slices.Collect(rows)
			if kind == "cwd" {
				if len(got) != 1 || got[0].WS != ws.ID || got[0].Context != "root:"+root {
					t.Fatalf("lost workspace during streaming: %+v", got)
				}
				return
			}
			if kind == "list" {
				if len(got) != 0 {
					t.Fatalf("matched the title of an unrelated home: %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Run != "A-title" || got[0].EndReason != model.EndExit || got[0].ExitCode == nil || *got[0].ExitCode != 0 {
				t.Fatalf("task alias suppressed the original session exit: %+v", got)
			}
		})
	}
}
