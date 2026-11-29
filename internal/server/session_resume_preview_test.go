package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func savedPreviewFixture(t *testing.T, engine string) (*Server, sessionAction, string, model.Manifest, model.Profile) {
	t.Helper()
	s, body, id, previous, current := savedLaunchFixture(t, engine)
	if err := s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.LoginEnvPeek = func() ([]string, bool) { return []string{"PATH=" + os.Getenv("PATH")}, true }
	return s, body, id, previous, current
}

func resumePreviewRequest(s *Server, id string, query url.Values) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/api/sessions/"+id+"/resume-check?"+query.Encode(), nil)
	request.SetPathValue("id", id)
	response := httptest.NewRecorder()
	s.checkSessionResume(response, request)
	return response
}

func TestSessionResumePreview(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		for _, choice := range []string{"saved", "explicit", "unknown-model", "no-trusted-run", "readonly", "new-tab"} {
			t.Run(engine+"/"+choice, func(t *testing.T) {
				s, body, id, previous, current := savedPreviewFixture(t, engine)
				query := url.Values{"ws": {body.WS}, "engine": {engine}}
				previous.Profile.Args = append(previous.Profile.Args, "--private-option", "private-argv-sentinel")
				previous.Profile.FallbackModels = []string{"private-fallback-sentinel"}
				t.Setenv("PRIVATE_PREVIEW_ENV", "private-env-sentinel")
				wantModel, wantOrigin, wantLeader := "saved-model", "saved-launch", true
				wantRun, wantAutonomy := previous.ID, providers.AutonomyFull
				wantContext := previous.CodexContext
				switch choice {
				case "explicit":
					query.Set("profile", current.Name)
					wantModel, wantOrigin = "current-model", "explicit-current-profile"
				case "unknown-model":
					previous.Profile.Args = []string{"--profile", "private-native-profile-sentinel"}
					wantModel = ""
				case "no-trusted-run":
					previous.WorkspaceID = "untrusted-workspace"
					wantModel, wantOrigin, wantRun = "current-model", "current-profile", ""
					wantLeader, wantContext = false, nil
				case "readonly":
					previous.Leader, previous.CodexContext, previous.Autonomy = false, nil, providers.AutonomyReadonly
					query.Set("profile", current.Name)
					wantModel, wantOrigin = "current-model", "explicit-current-profile"
					wantLeader, wantContext, wantAutonomy = false, nil, providers.AutonomyReadonly
				case "new-tab":
					query.Set("newTab", "1")
				}
				if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
					t.Fatal(err)
				}
				configPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json")
				configBefore, err := os.ReadFile(configPath)
				if err != nil {
					t.Fatal(err)
				}
				response := resumePreviewRequest(s, id, query)
				if response.Code != http.StatusOK {
					t.Fatalf("preview refused: %d %s", response.Code, response.Body.String())
				}
				var result struct {
					Leader       bool                 `json:"leader"`
					CodexContext *model.CodexContext  `json:"codexContext"`
					Summary      sessionResumePreview `json:"summary"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				preview := result.Summary
				if preview.Engine != engine || preview.ProfileName != previous.Profile.Name || preview.ProfileOrigin != wantOrigin || preview.LaunchModel != wantModel || preview.TrustedRunID != wantRun || preview.OriginalConfigurationKnown != (wantRun != "") || preview.Autonomy != wantAutonomy || preview.Leader != wantLeader {
					t.Fatalf("wrong resolved summary: %+v", preview)
				}
				if result.Leader != wantLeader || !reflect.DeepEqual(result.CodexContext, wantContext) {
					t.Fatalf("legacy fields changed: %+v", result)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(response.Body.Bytes(), &fields); err != nil || fields["leader"] == nil || fields["codexContext"] == nil || len(fields) != 3 {
					t.Fatalf("legacy response shape changed: %s", response.Body.String())
				}
				if preview.NativeHome != previous.NativeHome || preview.Transcript != previous.Transcript || preview.CWD != previous.CWD || preview.Workspace != body.WS || preview.SourceResolution != "resolved-source" || preview.Source == "" || preview.NativeKind != "interactive" {
					t.Fatalf("wrong resolution facts: %+v", preview)
				}
				wantStatus := "explicit-launch"
				if wantModel == "" {
					wantStatus = "not-recorded-cli-decides"
				}
				if preview.ModelStatus != wantStatus {
					t.Fatalf("model inferred without explicit flag: %+v", preview)
				}
				notes := strings.Join(preview.Notes, "\n")
				for _, text := range []string{"不自动启动", "不换模型", "不保存设置", "不冻结后续配置", "/model", "wrapper", "不被冻结", "同 ID 多来源", "重新校验", "只表示 profile"} {
					if !strings.Contains(notes, text) {
						t.Errorf("missing caveat %q", text)
					}
				}
				if wantRun == "" && !strings.Contains(notes, "原配置未知") {
					t.Fatal("untrusted history presented as known")
				}
				for _, secret := range []string{"private-argv-sentinel", "private-env-sentinel", "private-native-profile-sentinel", "private-fallback-sentinel", "private saved LD template", "foreign LD template", "foreign-model", `"args"`, `"env"`, `"lead_prompt"`, `"command"`} {
					if strings.Contains(response.Body.String(), secret) {
						t.Errorf("preview leaked %q", secret)
					}
				}
				if saved, err := store.Manifest(previous.ID); err != nil || !reflect.DeepEqual(saved, previous) {
					t.Fatalf("preview changed original manifest: %v", err)
				}
				if runs, err := store.List(); err != nil || len(runs) != 2 {
					t.Fatalf("preview created a run: %d %v", len(runs), err)
				}
				if configAfter, err := os.ReadFile(configPath); err != nil || string(configBefore) != string(configAfter) {
					t.Fatalf("preview saved settings: %v", err)
				}
			})
		}
	}
}

func TestSessionResumePreviewRefusals(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		for _, scope := range []string{"workspace", "context", "home", "engine", "missing-id"} {
			t.Run(engine+"/"+scope, func(t *testing.T) {
				s, body, id, _, current := savedPreviewFixture(t, engine)
				query := url.Values{"ws": {body.WS}, "engine": {engine}}
				switch scope {
				case "workspace":
					foreign, err := workspacetest.Create(s.WS, "foreign", []workspace.Root{{Path: t.TempDir(), Kind: workspace.KindFolder}})
					if err != nil {
						t.Fatal(err)
					}
					query.Set("ws", foreign.ID)
				case "context":
					query.Set("context", "missing-context")
				case "home":
					current.NativeHome = t.TempDir()
					current.Path = ""
					config, err := json.Marshal(map[string]any{"profiles": []model.Profile{current}})
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), config, 0600); err != nil {
						t.Fatal(err)
					}
					query.Set("profile", current.Name)
				case "engine":
					query.Set("engine", "other")
				case "missing-id":
					id = store.UUID()
				}
				response := resumePreviewRequest(s, id, query)
				if response.Code < 400 || strings.Contains(response.Body.String(), `"summary"`) {
					t.Fatalf("invalid scope accepted: %d %s", response.Code, response.Body.String())
				}
				if runs, err := store.List(); err != nil || len(runs) != 2 {
					t.Fatalf("refusal created a run: %d %v", len(runs), err)
				}
			})
		}
	}
}
