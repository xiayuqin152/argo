package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/agent/providers"
	"loom/internal/sessions"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// All records are synthetic, and handlers run without a listener or PTY.
func writeSessionReadOutput(t *testing.T, engine, home, cwd, id, first, recent, answer string) string {
	t.Helper()
	var content strings.Builder
	add := func(record map[string]any) {
		t.Helper()
		if err := json.NewEncoder(&content).Encode(record); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(home, "projects", providers.ClaudeProjectPath(cwd), id+".jsonl")
	if engine == "codex" {
		path = filepath.Join(home, "sessions", "2026", "11", "17", "rollout-"+id+".jsonl")
		add(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": cwd}})
	}
	for i, text := range []string{first, recent, answer} {
		role := "user"
		if i == 2 {
			role = "assistant"
		}
		at := fmt.Sprintf("2026-11-17T00:00:0%dZ", i)
		if engine == "claude" {
			add(map[string]any{"type": role, "sessionId": id, "cwd": cwd, "uuid": fmt.Sprintf("m%d", i), "timestamp": at,
				"message": map[string]any{"role": role, "content": text}})
		} else {
			kind := "input_text"
			if role == "assistant" {
				kind = "output_text"
			}
			add(map[string]any{"type": "response_item", "timestamp": at, "payload": map[string]any{"type": "message", "id": fmt.Sprintf("m%d", i), "role": role,
				"content": []any{map[string]any{"type": kind, "text": text}}}})
		}
	}
	write(t, path, content.String())
	return path
}

func sessionReadOutputRequest(s *Server, id, action string, query url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/sessions/"+id+"/"+action+"?"+query.Encode(), nil)
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	switch action {
	case "details":
		s.sessionDetails(w, r)
	case "transcript":
		s.sessionPage(w, r)
	case "handoff":
		s.sessionHandoffPreview(w, r)
	}
	return w
}

func TestSessionReadOutputPromptTruncation(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, length := range []int{11999, 12000, 12001, 16385, 90000} {
			t.Run(fmt.Sprintf("%s/%d", engine, length), func(t *testing.T) {
				s, home := newVaultBodyCacheServer(t)
				root := sessionRoot(t, &env{home: home}, "output")
				first := strings.Repeat("界", length-1) + "…"
				recent := strings.Repeat("😀", length-1) + "尾"
				id := "synthetic-output"
				writeSessionReadOutput(t, engine, filepath.Join(home, "."+engine), root, id, first, recent, "已完成")
				if err := s.sessions.Scan(context.Background()); err != nil {
					t.Fatal(err)
				}
				w := sessionReadOutputRequest(s, id, "details", url.Values{"engine": {engine}})
				var got vaultDetails
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
					t.Fatalf("details failed: %d %s", w.Code, w.Body.String())
				}
				truncated := length > 12000
				if got.FirstPromptTruncated != truncated || got.RecentPromptTruncated != truncated {
					t.Fatalf("prompt truncation flags: first=%v recent=%v want=%v; input=%d output=%d/%d runes", got.FirstPromptTruncated, got.RecentPromptTruncated, truncated, length, utf8.RuneCountInString(got.FirstPrompt), utf8.RuneCountInString(got.RecentPrompt))
				}
				if !utf8.ValidString(got.FirstPrompt) || !utf8.ValidString(got.RecentPrompt) {
					t.Fatal("invalid UTF-8 in prompt output")
				}
				if !truncated && (got.FirstPrompt != first || got.RecentPrompt != recent) {
					t.Fatal("complete prompt text changed")
				}
			})
		}
	}
}

func TestSessionReadOutputPreviewTruncation(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, length := range []int{1999, 2000, 2001} {
		t.Run(fmt.Sprint(length), func(t *testing.T) {
			s, home := newVaultBodyCacheServer(t)
			root := sessionRoot(t, &env{home: home}, "preview")
			id := "synthetic-preview"
			writeSessionReadOutput(t, "claude", filepath.Join(home, ".claude"), root, id, "首条", "最近", strings.Repeat("文", length-1)+"…")
			if err := s.sessions.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			w := sessionReadOutputRequest(s, id, "details", url.Values{"engine": {"claude"}})
			var got vaultDetails
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
				t.Fatalf("details failed: %d %s", w.Code, w.Body.String())
			}
			if got.PreviewTruncated != (length > 2000) {
				t.Fatalf("previewTruncated=%v for %d-rune answer", got.PreviewTruncated, length)
			}
		})
	}
	t.Run("skipped oversized record", func(t *testing.T) {
		s, home := newVaultBodyCacheServer(t)
		root := sessionRoot(t, &env{home: home}, "skipped")
		id := "synthetic-skipped"
		writeSessionReadOutput(t, "claude", filepath.Join(home, ".claude"), root, id, "首条", "最近", strings.Repeat("x", (8<<20)+1))
		if err := s.sessions.Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
		w := sessionReadOutputRequest(s, id, "details", url.Values{"engine": {"claude"}})
		var got vaultDetails
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || !got.PreviewTruncated || len(got.LatestTurns) != 2 {
			t.Fatalf("skipped record not reported as an incomplete preview: %d %s", w.Code, w.Body.String())
		}
	})
}

func TestSessionReadOutputSourceIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, home := newVaultBodyCacheServer(t)
			root := sessionRoot(t, &env{home: home}, "identity")
			ws, err := workspacetest.Create(s.WS, "synthetic", []workspace.Root{{Path: root}})
			if err != nil {
				t.Fatal(err)
			}
			id := "11111111-2222-4333-8444-555555555555"
			homeA, homeB := filepath.Join(home, "."+engine), filepath.Join(home, "other-"+engine)
			markers := []string{"来源甲", "来源副本", "来源乙"}
			if err := os.MkdirAll(filepath.Join(root, "copy"), 0700); err != nil {
				t.Fatal(err)
			}
			copyPath := writeSessionReadOutput(t, engine, homeA, filepath.Join(root, "copy"), id, markers[1]+" 首条", markers[1]+" 最近", markers[1]+" 回复")
			if engine == "codex" {
				otherPath := filepath.Join(homeA, "sessions", "2026", "11", "18", filepath.Base(copyPath))
				if err := os.MkdirAll(filepath.Dir(otherPath), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(copyPath, otherPath); err != nil {
					t.Fatal(err)
				}
			}
			writeSessionReadOutput(t, engine, homeA, root, id, markers[0]+" 首条", markers[0]+" 最近", markers[0]+" 回复")
			writeSessionReadOutput(t, engine, homeB, root, id, markers[2]+" 首条", markers[2]+" 最近", markers[2]+" 回复")
			s.sessions = sessions.New(sessions.Options{ClaudeHomes: []string{homeA, homeB}, CodexHomes: []string{homeA, homeB}, CacheDir: t.TempDir()})
			config, err := json.Marshal(map[string]any{"profiles": []map[string]string{
				{"name": "Fixture A", "engine": engine, "command": "fixture-a", "native_home": homeA},
				{"name": "Fixture B", "engine": engine, "command": "fixture-b", "native_home": homeB},
			}})
			if err != nil {
				t.Fatal(err)
			}
			configPath, err := providers.ConfigPath()
			if err != nil {
				t.Fatal(err)
			}
			write(t, configPath, string(config))
			if err := s.sessions.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			rows, _ := s.sessions.Snapshot()
			if len(rows) != 3 {
				t.Fatalf("physical records collapsed: %d", len(rows))
			}
			// Watch the actual records, configuration and runtime state. The
			// history index's existing derived-cache refresh stays outside this check.
			state := os.Getenv("XDG_STATE_HOME")
			if err := os.MkdirAll(state, 0700); err != nil {
				t.Fatal(err)
			}
			before := previewFixtureFiles(t, homeA, homeB, state)
			for _, row := range rows {
				marker, profile := markers[0], "Fixture A"
				if row.Home == homeB {
					marker, profile = markers[2], "Fixture B"
				} else if row.CWD != root {
					marker = markers[1]
				}
				for _, action := range []string{"details", "transcript", "handoff"} {
					query := url.Values{"engine": {engine}, "ws": {ws.ID}, "source": {sessions.SessionSource(row)}, "profile": {"Fixture B"}}
					w := sessionReadOutputRequest(s, id, action, query)
					if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), marker) {
						t.Fatalf("%s lost selected source: %d %s", action, w.Code, w.Body.String())
					}
					for _, other := range markers {
						if other != marker && strings.Contains(w.Body.String(), other) {
							t.Fatalf("%s merged another physical record: %s", action, other)
						}
					}
					if action == "handoff" {
						var got handoffPreview
						if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Source != sessions.SessionSource(row) || !got.HasTranscript || got.Chars != utf8.RuneCountInString(got.Text) {
							t.Fatalf("handoff lost exact source or Unicode character count: source=%q chars=%d runes=%d error=%v", got.Source, got.Chars, utf8.RuneCountInString(got.Text), err)
						}
					} else {
						var got struct{ Source, Profile string }
						if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Source != sessions.SessionSource(row) || got.Profile != profile {
							t.Fatalf("%s source/profile mismatch: %+v %v", action, got, err)
						}
					}
				}
			}
			for _, action := range []string{"details", "transcript", "handoff"} {
				for _, selection := range []url.Values{
					{"engine": {engine}, "ws": {ws.ID}},
					{"engine": {engine}, "ws": {ws.ID}, "profile": {"Fixture A"}},
					{"engine": {engine}, "ws": {ws.ID}, "source": {"forged"}},
				} {
					if w := sessionReadOutputRequest(s, id, action, selection); w.Code < 400 {
						t.Fatalf("%s accepted an ambiguous or forged source: %d", action, w.Code)
					}
				}
			}
			if !reflect.DeepEqual(before, previewFixtureFiles(t, homeA, homeB, state)) {
				t.Fatal("read changed a native record or runtime state")
			}
			if data, err := os.ReadFile(configPath); err != nil || string(data) != string(config) {
				t.Fatal("read changed the profile configuration")
			}
		})
	}
}
