package providers

import (
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/browser"
)

func TestArgoCLIContext(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	layout, err := browser.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, state := range []struct {
			name    string
			enabled bool
		}{{"on", true}, {"off", false}} {
			t.Run(engine+"/"+state.name, func(t *testing.T) {
				if err := layout.SaveSettings(browser.Settings{AgentTools: state.enabled}); err != nil {
					t.Fatal(err)
				}
				m := model.Manifest{ID: "cli-" + engine + "-" + state.name, RootSessionID: "uuid", CWD: "/example", Profile: model.Profile{Engine: engine, Command: engine}}
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
				_, tools, err := launchToolArgs(engine, "/example/argo", nil)
				if err != nil {
					t.Fatal(err)
				}
				hint, err := argoCLIContext(m, "/example/argo", tools)
				if err != nil {
					t.Fatal(err)
				}
				if utf8.RuneCountInString(hint) > 80 {
					t.Fatalf("hint too long: %d", utf8.RuneCountInString(hint))
				}
				for _, want := range []string{"argo-cli <group> --help", "普通代码任务无需读取指南"} {
					if !strings.Contains(hint, want) {
						t.Errorf("hint lacks %q: %s", want, hint)
					}
				}
				for _, browserHint := range []string{"argo_browser", "argo-cli open-url", "打开网页"} {
					if strings.Contains(hint, browserHint) != state.enabled {
						t.Errorf("browser hint %q, enabled=%v: %s", browserHint, state.enabled, hint)
					}
				}
				args, err := LaunchArgs(m, "/example/argo")
				if err != nil {
					t.Fatal(err)
				}
				joined := strings.Join(args, " ")
				if !state.enabled && strings.Contains(joined, "浏览器") {
					t.Fatalf("disabled browser still recommended: %q", args)
				}
				if !strings.Contains(joined, hint) {
					t.Fatalf("%s launch lacks hint: %q", engine, args)
				}
				for _, browserHint := range []string{"argo_browser", "argo-cli open-url", "打开网页"} {
					if strings.Contains(joined, browserHint) != state.enabled {
						t.Errorf("launch browser hint %q, enabled=%v: %q", browserHint, state.enabled, args)
					}
				}
			})
		}
	}
}
