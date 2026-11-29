package artifact

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/uibus"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// BG40-01: `loomd ui preview` from a caller without a terminal (a background
// task: LOOM_RUN_ID only) follows the run's workspace like the other ui
// commands (BG3-01), through uibus's own rules; without any caller several
// workspaces become candidates. The artifact list records the same place.
func TestPreviewWithoutTerminalFollowsTheCaller(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	root, other := filepath.Join(base, "root"), filepath.Join(base, "other")
	os.MkdirAll(other, 0700)
	image := put(t, filepath.Join(root, "out", "x.png"), pngBytes(1, 1))
	st := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	a, err := workspacetest.Create(st, "a", []workspace.Root{{Path: root, Name: "root", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.Create("b", a.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	c, err := workspacetest.Create(st, "c", []workspace.Root{{Path: other, Name: "other", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	for run, ws := range map[string]string{"run-b": b.ID, "run-c": c.ID, "run-loose": ""} {
		if err := store.Create(model.Manifest{Version: 1, ID: run, WorkspaceID: ws}); err != nil {
			t.Fatal(err)
		}
	}
	type sent struct {
		ws    string
		cands []string
	}
	var got []sent
	s := &Service{Store: st, Target: uibus.New(st).Target, Preview: func(_ context.Context, _ control.Request, ws string, cands []string, _ string) (any, error) {
		got = append(got, sent{ws, cands})
		return nil, nil
	}}
	params, _ := json.Marshal(map[string]string{"path": image})
	for _, tc := range []struct {
		run   string
		want  sent
		items []string // workspaces whose artifact list holds the image
		err   string
	}{
		{run: "run-b", want: sent{ws: b.ID}, items: []string{b.ID}},
		{run: "run-c", err: "拒绝访问"},
		{run: "run-gone", err: "读取调用方 Agent"},
		{run: "", want: sent{cands: []string{a.ID, b.ID}}, items: []string{a.ID, b.ID}},
		{run: "run-loose", want: sent{cands: []string{a.ID, b.ID}}, items: []string{a.ID, b.ID}},
	} {
		got, s.items = nil, nil
		_, err := s.preview(context.Background(), control.Request{Run: tc.run, Params: params})
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) || len(got) != 0 || len(s.items) != 0 {
				t.Errorf("run %q: err %v, sent %v, items %v", tc.run, err, got, s.items)
			}
			continue
		}
		if err != nil || len(got) != 1 || got[0].ws != tc.want.ws || !slices.Equal(got[0].cands, tc.want.cands) {
			t.Errorf("run %q: err %v, sent %+v, want %+v", tc.run, err, got, tc.want)
		}
		var ws []string
		for _, i := range s.items {
			ws = append(ws, i.WS)
		}
		if !slices.Equal(ws, tc.items) {
			t.Errorf("run %q: recorded under %v, want %v", tc.run, ws, tc.items)
		}
	}
}
