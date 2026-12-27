package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/sessions"
)

func TestResumeCommandIncludesExternalSources(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, action, id, m, a := savedLaunchFixture(t, engine)
			b := a
			b.Name, b.NativeHome, b.Args = "other", t.TempDir(), []string{"--model", "other model"}
			path := filepath.Join(b.NativeHome, strings.TrimPrefix(m.Transcript, a.NativeHome))
			data, err := os.ReadFile(m.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			write(t, path, string(data))
			row := sessions.External{Engine: engine, ID: id, Home: b.NativeHome, Transcript: path, CWD: m.CWD, EndedAt: time.Now()}
			s.external = &externalWatch{s: s, report: sessions.ExternalReport{Sessions: []sessions.External{row}}}
			record, _ := row.RecordCandidate()
			source := "&source=" + sessions.SessionSource(record)
			check := func(query string, status int, want string) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, "/api/sessions/"+id+"/resume-command?ws="+action.WS+"&engine="+engine+query, nil)
				r.SetPathValue("id", id)
				w := httptest.NewRecorder()
				s.sessionResumeCommand(w, r)
				if w.Code != status || !strings.Contains(w.Body.String(), want) {
					t.Errorf("command %q: got %d %s, want %d containing %q", query, w.Code, w.Body, status, want)
					return
				}
				if status == http.StatusOK {
					var reply struct{ Command string }
					if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || !strings.Contains(reply.Command, id) ||
						want == "="+b.NativeHome && (!strings.Contains(reply.Command, "'other model'") || strings.Contains(reply.Command, a.NativeHome)) {
						t.Errorf("wrong command for %q: %s", query, w.Body)
					}
				}
			}
			// A cold request discovers A; B is only in the published exit report.
			const external = "&external=1"
			check(external, http.StatusConflict, "session_ambiguous")
			check(external+source, http.StatusBadRequest, "会话目录")
			check(external+"&source=stale", http.StatusConflict, "session_source_changed")
			check("", http.StatusOK, "="+a.NativeHome)

			// B starts external-only. A profile imported after the first scan
			// makes it resolvable via the ordinary history endpoint as well.
			check(source, http.StatusConflict, "session_source_changed")
			writeAdoptProfiles(t, a, b)
			check(source, http.StatusOK, "="+b.NativeHome)
			check(external+source, http.StatusOK, "="+b.NativeHome)
			check(external+"&profile="+b.Name, http.StatusOK, "="+b.NativeHome)
			check(external+source+"&profile="+url.QueryEscape(a.Name), http.StatusBadRequest, "会话目录")
			check(external+"&profile="+url.QueryEscape(a.Name), http.StatusOK, "="+a.NativeHome)

			// A CLI can address a home and ID but cannot pick a file within it.
			other := row
			other.Transcript = filepath.Join(filepath.Dir(filepath.Dir(path)), "copy", filepath.Base(path))
			write(t, other.Transcript, string(data))
			s.external.report.Sessions = []sessions.External{row, other}
			check(external+source, http.StatusConflict, "session_native_ambiguous")
			// Clearing the exit report path does not remove indexed copies.
			// A partial external row alone must still be refused.
			for _, file := range []string{path, other.Transcript} {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			}
			other.Transcript = ""
			s.external.report.Sessions = []sessions.External{other}
			check(external+"&profile="+b.Name, http.StatusNotFound, "没有这个工作区的会话")

			// An open FD can prove the transcript without proving its native home.
			other.Home, other.Transcript = "", filepath.Join(t.TempDir(), "copy.jsonl")
			write(t, other.Transcript, string(data))
			s.external.report.Sessions = []sessions.External{other}
			unknown, _ := other.RecordCandidate()
			check(external+"&profile="+b.Name+"&source="+sessions.SessionSource(unknown), http.StatusBadRequest, "会话目录")
		})
	}
}
