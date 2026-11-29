package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/sessions"
)

func TestSessionResumeSourceIntersection(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			s, body, id, previous, current := savedPreviewFixture(t, engine)
			previous.Profile.Args = append(previous.Profile.Args, "--private", "intersection-argv-secret")
			if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
				t.Fatal(err)
			}
			other := previous
			other.ID, other.NativeHome = store.NewID(), t.TempDir()
			other.Leader, other.CodexContext, other.Autonomy = false, nil, providers.AutonomyReadonly
			other.Profile = previous.Profile
			other.Profile.Name, other.Profile.NativeHome = "Other "+engine, other.NativeHome
			other.Profile.Args = []string{"--model", "other-saved-model", "--private", "intersection-argv-secret"}
			relative, err := filepath.Rel(previous.NativeHome, previous.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			other.Transcript = filepath.Join(other.NativeHome, relative)
			data, err := os.ReadFile(previous.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(other.Transcript), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(other.Transcript, data, 0600); err != nil {
				t.Fatal(err)
			}
			if err := store.Create(other); err != nil {
				t.Fatal(err)
			}
			otherCurrent := current
			otherCurrent.Name, otherCurrent.NativeHome = other.Profile.Name, other.NativeHome
			otherCurrent.Args = []string{"--model", "other-current-model", "--private", "intersection-current-secret"}
			current.Args = append(current.Args, "--private", "intersection-current-secret")
			current.Path, otherCurrent.Path = "", ""
			config, err := json.Marshal(map[string]any{"profiles": []model.Profile{current, otherCurrent}})
			if err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json")
			if err := os.WriteFile(configPath, config, 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PRIVATE_INTERSECTION_ENV", "intersection-env-secret")
			s.sessions = sessions.New(sessions.Options{ClaudeHomes: []string{previous.NativeHome, other.NativeHome}, CodexHomes: []string{previous.NativeHome, other.NativeHome}, CacheDir: t.TempDir()})
			if err := s.sessions.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			rows, _ := s.sessions.Snapshot()
			if len(rows) != 2 || sessions.SessionSource(rows[0]) == sessions.SessionSource(rows[1]) {
				t.Fatalf("not two distinct physical sources: %+v", rows)
			}
			for _, row := range rows {
				for _, choice := range []string{"saved", "current", "profile-selected"} {
					name := filepath.Base(row.Home) + "/" + choice
					t.Run(name, func(t *testing.T) {
						selected, configured := previous, current
						if row.Home == other.NativeHome {
							selected, configured = other, otherCurrent
						}
						requestBody := body
						requestBody.Source = sessions.SessionSource(row)
						wantSourceResolution := "explicit-source"
						if choice == "profile-selected" {
							requestBody.Source = ""
							wantSourceResolution = "resolved-source"
						}
						wantOrigin, wantModel := "saved-launch", "saved-model"
						if selected.ID == other.ID {
							wantModel = "other-saved-model"
						}
						if choice != "saved" {
							requestBody.Profile = configured.Name
							wantOrigin, wantModel = "explicit-current-profile", "current-model"
							if selected.ID == other.ID {
								wantModel = "other-current-model"
							}
						}
						plan, refusal := s.prepareSession(context.Background(), requestBody, id, false)
						if refusal != nil {
							t.Fatalf("actual resume preparation refused: %+v", refusal)
						}
						response := resumePreviewRequest(s, id, url.Values{"ws": {body.WS}, "engine": {engine}, "source": {requestBody.Source}, "profile": {requestBody.Profile}})
						if response.Code != http.StatusOK {
							t.Fatalf("preview refused: %d %s", response.Code, response.Body.String())
						}
						var result struct {
							Summary sessionResumePreview `json:"summary"`
						}
						if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
							t.Fatal(err)
						}
						preview := result.Summary
						if !reflect.DeepEqual(preview, plan.resumePreview()) || plan.sess.Transcript != selected.Transcript || preview.Transcript != selected.Transcript || preview.NativeHome != selected.NativeHome || preview.TrustedRunID != selected.ID || preview.ProfileOrigin != wantOrigin || preview.LaunchModel != wantModel || preview.SourceResolution != wantSourceResolution {
							t.Fatalf("preview/resume/source/profile mismatch: %+v plan=%+v", preview, plan.sess)
						}
						wantAutonomy := selected.Autonomy
						if wantAutonomy == "" {
							wantAutonomy = providers.AutonomyFull
						}
						if preview.Leader != selected.Leader || preview.Autonomy != wantAutonomy {
							t.Fatalf("source LD/autonomy mismatch: %+v", preview)
						}
						var envelope map[string]json.RawMessage
						if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || len(envelope) != 3 || envelope["leader"] == nil || envelope["codexContext"] == nil {
							t.Fatalf("response envelope widened: %s", response.Body.String())
						}
						var fields map[string]json.RawMessage
						if err := json.Unmarshal(envelope["summary"], &fields); err != nil {
							t.Fatal(err)
						}
						var selectedSource string
						if err := json.Unmarshal(fields["source"], &selectedSource); err != nil || selectedSource != sessions.SessionSource(row) {
							t.Fatalf("selected source missing or incorrect: %q %v", selectedSource, err)
						}
						allowed := strings.Fields("profileName engine profileOrigin trustedRunId originalConfigurationKnown launchModel modelStatus leader autonomy workspace context cwd nativeHome transcript nativeOrigin nativeKind source sourceResolution notes")
						for _, key := range allowed {
							delete(fields, key)
						}
						if len(fields) != 0 {
							t.Fatalf("summary whitelist widened: %v", fields)
						}
						for _, secret := range []string{"intersection-argv-secret", "intersection-current-secret", "intersection-env-secret", "private saved LD template", "foreign LD template"} {
							if strings.Contains(response.Body.String(), secret) {
								t.Fatalf("secret leaked: %s", secret)
							}
						}
					})
				}
			}
			for _, source := range []string{"", "forged-source"} {
				name := "ambiguous"
				if source != "" {
					name = "forged"
				}
				t.Run(name, func(t *testing.T) {
					requestBody := body
					requestBody.Source = source
					_, refusal := s.prepareSession(context.Background(), requestBody, id, false)
					response := resumePreviewRequest(s, id, url.Values{"ws": {body.WS}, "engine": {engine}, "source": {source}})
					if refusal == nil || response.Code < 400 || strings.Contains(response.Body.String(), `"summary"`) {
						t.Fatalf("source refusal mismatch: %+v %d %s", refusal, response.Code, response.Body.String())
					}
					if source == "" && !strings.Contains(response.Body.String(), "多个来源") {
						t.Fatalf("not an ambiguity refusal: %s", response.Body.String())
					}
				})
			}
			if after, err := os.ReadFile(configPath); err != nil || string(after) != string(config) {
				t.Fatalf("configuration changed: %v", err)
			}
			if runs, err := store.List(); err != nil || len(runs) != 3 {
				t.Fatalf("preparation created runs: %v %d", err, len(runs))
			}
		})
	}
}
