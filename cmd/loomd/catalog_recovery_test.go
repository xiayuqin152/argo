package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/statefile"
)

func TestServeStartsWithInvalidOptionalState(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ input, component, path string }{
		"empty active id":     {`{"version":1,"next":3,"tabs":[{"id":"t2","ws":"w1"}],"active":{"w1":"t2","w2":""},"current":{"w1/user":"t2"}}`, "browser-tabs", "state/loom/browser/tabs.json"},
		"missing active tab":  {`{"version":1,"next":3,"tabs":[],"active":{"w1":"t2"}}`, "browser-tabs", "state/loom/browser/tabs.json"},
		"missing current tab": {`{"version":1,"next":3,"tabs":[],"current":{"w1/user":"t2"}}`, "browser-tabs", "state/loom/browser/tabs.json"},
		"broken JSON":         {`{"version":1,`, "browser-tabs", "state/loom/browser/tabs.json"},
		"next regressed":      {`{"version":1,"next":2,"tabs":[{"id":"t2","ws":"w1"}]}`, "browser-tabs", "state/loom/browser/tabs.json"},
		"checkpoint settings": {`{"auto":`, "checkpoints-settings", "state/loom/checkpoints/settings.json"},
		"extension registry":  {`[{"identifier":`, "vscode", "home/.local/share/loom/vscode-data/extensions/extensions.json"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newE2E(t)
			p := filepath.Join(e.base, tc.path)
			if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(tc.input), 0644); err != nil {
				t.Fatal(err)
			}
			e.startDaemon()
			out, err := e.loomd("token")
			if err != nil {
				t.Fatal(err)
			}
			e.token = strings.TrimSpace(out)
			var health struct {
				Warnings []statefile.Warning `json:"warnings"`
			}
			if code := e.api(http.MethodGet, "/api/health", nil, &health); code != 200 || len(health.Warnings) != 1 {
				t.Fatalf("serve health: %d %+v", code, health)
			}
			w := health.Warnings[0]
			if w.Component != tc.component || w.Reason == "" || !(strings.Contains(w.Message, "已备份") || strings.Contains(w.Message, "已隔离")) || !strings.Contains(w.Message, w.Backup) {
				t.Fatalf("warning: %+v", w)
			}
			if got, err := os.ReadFile(w.Backup); err != nil || !bytes.Equal(got, []byte(tc.input)) {
				t.Fatalf("backup: %q %v", got, err)
			}
			if info, err := os.Stat(w.Backup); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("backup mode: %v %v", info, err)
			}
			if tc.component == "browser-tabs" {
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				var c struct {
					Tabs []any `json:"tabs"`
				}
				if err := json.Unmarshal(b, &c); err != nil || c.Tabs == nil || len(c.Tabs) != 0 {
					t.Fatalf("reset catalog: %s %v", b, err)
				}
			}
			log, err := os.ReadFile(filepath.Join(e.state, "loom/loomd.log"))
			if err != nil || !bytes.Contains(log, []byte(w.Backup)) || !bytes.Contains(log, []byte(w.Reason)) {
				t.Fatalf("missing recovery log: %s %v", log, err)
			}
		})
	}
}
