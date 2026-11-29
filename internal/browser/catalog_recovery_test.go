package browser

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/statefile"
)

func TestNewRecoversInvalidCatalog(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"empty active id":     `{"version":1,"next":3,"tabs":[{"id":"t2","ws":"w1"}],"active":{"w1":"t2","w2":""},"current":{"w1/user":"t2"}}`,
		"missing active tab":  `{"version":1,"next":3,"tabs":[],"active":{"w1":"t2"}}`,
		"missing current tab": `{"version":1,"next":3,"tabs":[],"current":{"w1/user":"t2"}}`,
		"broken JSON":         `{"version":1,`,
		"next regressed":      `{"version":1,"next":2,"tabs":[{"id":"t2","ws":"w1"}]}`,
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			p := filepath.Join(dir, "tabs.json")
			if err := os.WriteFile(p, []byte(input), 0644); err != nil {
				t.Fatal(err)
			}
			h, err := New(Options{Layout: Layout{State: dir}, Workspace: func(string) error { return nil }})
			if err != nil {
				t.Fatalf("optional catalog blocked startup: %v", err)
			}
			defer h.Close()
			mux := http.NewServeMux()
			h.Register(mux)
			r := httptest.NewRecorder()
			mux.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/api/browser/tabs?ws=w1", nil))
			var view struct {
				Tabs    []Tab              `json:"tabs"`
				Warning *statefile.Warning `json:"warning"`
			}
			if err := json.Unmarshal(r.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			if r.Code != 200 || view.Tabs == nil || len(view.Tabs) != 0 || view.Warning == nil {
				t.Fatalf("reset view: %d %s", r.Code, r.Body.String())
			}
			w := view.Warning
			if w.Reason == "" || !strings.Contains(w.Message, "浏览器标签记录无法读取") || !strings.Contains(w.Message, w.Reason) || !strings.Contains(w.Message, w.Backup) || !strings.Contains(w.Message, "argo state restore browser") {
				t.Fatalf("unreadable warning: %+v", w)
			}
			b, err := os.ReadFile(w.Backup)
			if err != nil || !bytes.Equal(b, []byte(input)) {
				t.Fatalf("backup bytes: %q %v", b, err)
			}
			info, err := os.Stat(w.Backup)
			if err != nil || info.Mode().Perm() != 0600 || !strings.HasPrefix(filepath.Base(w.Backup), "tabs.json.invalid-") {
				t.Fatalf("backup mode/name: %v %v", info, err)
			}
			if c, err := loadCatalog(dir); err != nil || len(c.Tabs) != 0 {
				t.Fatalf("persisted reset: %+v %v", c, err)
			}
			var event struct {
				Warning *statefile.Warning `json:"warning"`
			}
			if err := json.Unmarshal(h.tabsEventLocked("w1"), &event); err != nil || event.Warning == nil || event.Warning.Backup != w.Backup || h.catalogLocked()["warning"] == nil {
				t.Fatalf("native/event catalog lost warning: %+v %v", event, err)
			}
		})
	}
	t.Run("filesystem failure remains explicit", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "tabs.json"), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := New(Options{Layout: Layout{State: dir}}); err == nil {
			t.Fatal("directory read error was hidden")
		}
		if backups, _ := filepath.Glob(filepath.Join(dir, "tabs.json.invalid-*")); len(backups) != 0 {
			t.Fatalf("I/O error was quarantined: %v", backups)
		}
	})
}
