package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// Only builds launch arguments and private fixtures; never executes a CLI.
func TestLeadSnapshotLaunchSurvivesTemplateChanges(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		for _, source := range []string{LeadCustom, LeadOff, LeadBuiltin} {
			t.Run(engine+"/"+source, func(t *testing.T) {
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				t.Setenv("XDG_STATE_HOME", t.TempDir())
				t.Setenv("XDG_CACHE_HOME", "disabled-relative-cache")
				t.Setenv("LOOM_CLI_PATH", t.TempDir())
				t.Setenv("SHELL", filepath.Join(t.TempDir(), "absent"))
				path, _ := LeadPromptPath()
				raw := "saved LD instructions via {{loom}}"
				if source == LeadOff {
					raw = ""
				}
				if source != LeadBuiltin {
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
						t.Fatal(err)
					}
				} else {
					raw = defaultLeadPrompt
				}
				profile := model.Profile{Engine: engine, Command: engine}
				if engine == "claude" {
					profile.Args = []string{"--append-system-prompt", "explicit user instructions"}
				} else {
					profile.Args = []string{"-c", `developer_instructions="explicit user instructions"`}
				}
				m := model.Manifest{ID: store.NewID(), Leader: true, CWD: t.TempDir(), NativeHome: t.TempDir(), Profile: profile}
				if err := CaptureLeadPrompt(&m); err != nil {
					t.Fatal(err)
				}
				if m.LeadPrompt == nil || m.LeadPrompt.Text != raw || m.LeadPrompt.Source != source || m.LeadPromptHash != leadHash(raw) {
					t.Fatal("capture did not match the original template and source")
				}
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
				m, err := store.Manifest(m.ID) // simulate the next process
				if err != nil {
					t.Fatal(err)
				}
				// A template can be replaced, switched off, or become unreadable.
				// None of these is consulted for a saved session.
				for _, changed := range []string{"replacement LD instructions", "", "unreadable"} {
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					if changed == "unreadable" {
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(path, 0700); err != nil {
							t.Fatal(err)
						}
					} else if err := os.WriteFile(path, []byte(changed), 0600); err != nil {
						t.Fatal(err)
					}
					for _, resume := range []bool{false, true} {
						m.Resume, m.RootSessionID = resume, "fixture-session"
						args, err := LaunchArgs(m, "/new-install/argo")
						if err != nil {
							t.Fatal(err)
						}
						note := leadSnapshotNote(t, engine, args)
						want := expandLead(raw, "/new-install/argo")
						if !strings.Contains(note, "explicit user instructions") || !strings.Contains(note, want) || strings.Contains(note, "replacement LD instructions") {
							t.Fatal("launch lost the saved template or explicit user instructions")
						}
						if !reflect.DeepEqual(m.Profile, profile) {
							t.Fatal("launch mutated the saved profile")
						}
						kit, _, _ := store.ReadKit(m)
						if kit.Lead == nil || kit.Lead.Source != source {
							t.Fatal("kit lost the saved source")
						}
						data, _ := json.Marshal(kit)
						if strings.Contains(string(data), "saved LD instructions") || strings.Contains(string(data), "text") {
							t.Fatal("kit exposed prompt text")
						}
					}
				}
			})
		}
	}
}

func leadSnapshotNote(t *testing.T, engine string, args []string) string {
	t.Helper()
	note := ""
	for i, arg := range args {
		if engine == "claude" && arg == "--append-system-prompt" && i+1 < len(args) {
			note = args[i+1]
		}
		if engine == "codex" && strings.HasPrefix(arg, "developer_instructions=") {
			var value map[string]any
			if err := toml.Unmarshal([]byte(arg), &value); err != nil {
				t.Fatal(err)
			}
			note, _ = value["developer_instructions"].(string)
		}
	}
	return note
}

func TestLeadSnapshotRejectsInvalidWithoutTemplateFallback(t *testing.T) {
	for _, s := range []*model.LeadPromptSnapshot{
		{Source: LeadCustom, Text: strings.Repeat("x", leadPromptMax+1)},
		{Source: LeadCustom, Text: "\xff"}, {Source: LeadCustom, Text: "x\x00y"},
		{Source: "unknown", Text: "private-invalid"}, {Source: LeadOff, Text: "private-invalid"}, {Source: LeadCustom},
	} {
		m := model.Manifest{Leader: true, LeadPrompt: s}
		if _, _, err := launchLeadPrompt(m, "/bin/argo"); err == nil || strings.Contains(err.Error(), "private-invalid") {
			t.Fatal("invalid snapshot was accepted, fell back, or leaked its body")
		}
	}
}

func TestLeadSnapshotCaptureFailureAndOrdinaryAgent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, _ := LeadPromptPath()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Leader: true}
	if err := CaptureLeadPrompt(&m); err == nil || m.LeadPrompt != nil || m.LeadPromptHash != "" {
		t.Fatal("unreadable template produced a fabricated snapshot")
	}
	m.Leader = false
	if err := CaptureLeadPrompt(&m); err != nil || m.LeadPrompt != nil {
		t.Fatal("ordinary agent read an LD template")
	}
}
