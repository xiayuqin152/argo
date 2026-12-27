package server

import (
	"encoding/json"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"loom/internal/sessions"
	"loom/internal/workspace"
)

// Normal report handlers run in memory: no listener, PTY, task or user state.
func TestReportDownloadNormalFiles(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	wsStore := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	_, ws, err := wsStore.CreateProject("合成报告", root)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{WS: wsStore}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/exports", s.writeExportFile)
	mux.HandleFunc("DELETE /api/exports", s.deleteExportFile)
	mux.HandleFunc("GET /api/download", s.download)
	request := func(method, endpoint, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, endpoint, strings.NewReader(body)))
		return w
	}
	checkDownload := func(path, text string) {
		t.Helper()
		endpoint := downloadURL(ws.ID, path, "")
		w := request(http.MethodGet, endpoint, "")
		if w.Code != http.StatusOK || w.Body.String() != text {
			t.Fatalf("GET %s: status=%d bytes=%d want=%d", filepath.Base(path), w.Code, w.Body.Len(), len(text))
		}
		kind, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
		if err != nil || kind != "attachment" || params["filename"] != filepath.Base(path) {
			t.Fatalf("filename: %q %v", w.Header().Get("Content-Disposition"), err)
		}
		w = request(http.MethodHead, endpoint, "")
		if w.Code != http.StatusOK || w.Body.Len() != 0 || w.Header().Get("Content-Length") != strconv.Itoa(len(text)) {
			t.Fatalf("HEAD %s: status=%d headers=%v", filepath.Base(path), w.Code, w.Header())
		}
	}
	for _, tc := range []struct{ name, text string }{
		{"空报告 📄.md", ""},
		{"中文 报告 📊.md", "# 正常报告 📊\n中文内容\n"},
		{"多页报告 🧪.md", "# 合成报告\n" + strings.Repeat("正文 中文 🧪\n", 40000) + "REPORT_END\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(root, tc.name)
			if err := os.WriteFile(path, []byte(tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			checkDownload(path, tc.text)
			body, _ := json.Marshal(map[string]string{"ws": ws.ID, "name": tc.name, "text": tc.text})
			w := request(http.MethodPost, "/api/exports", string(body))
			if tc.text == "" {
				if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "没有可导出的内容") {
					t.Fatalf("empty export: %d %s", w.Code, w.Body)
				}
				return
			}
			var saved struct{ Path string }
			if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil || w.Code != http.StatusOK || filepath.Base(saved.Path) != tc.name {
				t.Fatalf("export: %d %s %v", w.Code, w.Body, err)
			}
			checkDownload(saved.Path, tc.text)
			w = request(http.MethodDelete, "/api/exports?"+url.Values{"ws": {ws.ID}, "path": {saved.Path}}.Encode(), "")
			if w.Code != http.StatusNoContent {
				t.Fatalf("cleanup: %d %s", w.Code, w.Body)
			}
			if _, err := os.Stat(saved.Path); !os.IsNotExist(err) {
				t.Fatalf("export not cleaned: %v", err)
			}
		})
	}
}

func TestReportExportEmptyAndMultiPageTranscript(t *testing.T) {
	s := &Server{}
	for _, text := range []string{"", strings.Repeat("正常正文 中文 📊\n", 40000) + "TRANSCRIPT_END"} {
		path := filepath.Join(t.TempDir(), "合成会话.jsonl")
		var transcript []byte
		if text != "" {
			prompt, _ := json.Marshal(map[string]any{"type": "user", "uuid": "normal-prompt", "message": map[string]any{"role": "user", "content": "导出正常报告"}})
			answer, _ := json.Marshal(map[string]any{"type": "assistant", "uuid": "normal-answer", "message": map[string]any{"content": []map[string]string{{"type": "text", "text": text}}}})
			transcript = append(append(append(prompt, '\n'), answer...), '\n')
		}
		if err := os.WriteFile(path, transcript, 0600); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.writeExport(w, httptest.NewRequest(http.MethodGet, "/synthetic-export", nil), exportView{Engine: "claude"}, sessions.Session{Engine: "claude", Transcript: path})
		var view exportView
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || w.Code != http.StatusOK || view.Earlier != 0 || view.Skipped != 0 {
			t.Fatalf("transcript export: status=%d bytes=%d err=%v", w.Code, w.Body.Len(), err)
		}
		if text == "" {
			if view.Turns == nil || len(view.Turns) != 0 {
				t.Fatalf("empty transcript turns: %#v", view.Turns)
			}
		} else if len(view.Turns) != 1 || len(view.Turns[0].Items) != 1 || view.Turns[0].Items[0].Text != text {
			t.Fatalf("multi-page transcript lost content: turns=%d", len(view.Turns))
		}
	}
}
