package notify

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/schedule"
)

// threeTargets saves 通用 / 飞书（签名）/ 备用 and returns their ids in order.
func threeTargets(t *testing.T, h *harness, f *fakeEndpoint) []string {
	t.Helper()
	lark := target(f.url+"/bot", KindLark, EventAgentQuestion)
	lark.Name, lark.Secret = "飞书", ptr("s3cr3t")
	spare := target(f.url+"/spare", KindJSON, EventAgentQuestion)
	spare.Name = "备用"
	v := h.targets(t, "", target(f.url+"/hook", KindJSON, EventAgentQuestion), lark, spare)
	return []string{v.Targets[0].ID, v.Targets[1].ID, v.Targets[2].ID}
}

// keep is the PUT the page sends after deleting: the remaining targets by id,
// without secrets (the page never has them).
func keep(ids ...string) []TargetRequest {
	out := []TargetRequest{}
	for _, id := range ids {
		out = append(out, TargetRequest{ID: id, Name: "保留", Kind: KindJSON, URL: "https://example.com/" + id, Events: []string{EventAgentQuestion}})
	}
	return out
}

// FT141-01: a target dropped by a PUT comes back with its id, place and the
// signing secret the page never had.
func TestRemovedTargetRestoresWithSecretAndPlace(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	ids := threeTargets(t, h, f)
	if _, err := h.s.SetTargets(nil, keep(ids[0], ids[2])); err != nil {
		t.Fatal(err)
	}
	v, err := h.s.RestoreTarget(ids[1])
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Targets) != 3 || v.Targets[1].ID != ids[1] || v.Targets[1].Name != "飞书" || !v.Targets[1].HasSecret {
		t.Fatalf("restored view = %+v", v.Targets)
	}
	if cfg, err := readConfig(h.cfg); err != nil || cfg.Targets[1].Secret != "s3cr3t" {
		t.Fatalf("file after restore: %+v %v", cfg.Targets, err)
	}
	if h.s.runtime[ids[1]] == nil {
		t.Fatal("restored target has no delivery runtime (summaries would never flush)")
	}
	if _, err := h.s.Test(ids[1]); err != nil {
		t.Fatal(err)
	}
	c := waitOne(t, f.ch)
	if ts, _ := c.raw["timestamp"].(string); c.raw["sign"] != larkSign(ts, "s3cr3t") {
		t.Fatalf("restored target lost its secret: %s", c.body)
	}
}

// What can change between the delete and the click on 撤销.
func TestRestoreTargetRefusals(t *testing.T) {
	f := newFake(t)
	for name, tc := range map[string]struct {
		between func(h *harness, ids []string)
		want    func(error) bool
	}{
		"twice": {func(h *harness, ids []string) { _, _ = h.s.RestoreTarget(ids[1]) },
			func(err error) bool { return errors.Is(err, errTargetRestored) }},
		"same id saved again": {func(h *harness, ids []string) { _, _ = h.s.SetTargets(nil, keep(ids[0], ids[1], ids[2])) },
			func(err error) bool { return errors.Is(err, errTargetRestored) }},
		"window over": {func(h *harness, ids []string) { h.advance(schedule.UndoWindow) },
			func(err error) bool { return errors.Is(err, errTargetNotFound) }},
		"list full": {func(h *harness, ids []string) {
			_, _ = h.s.SetTargets(nil, append(keep(ids[0], ids[2]), keep("aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", "cccccccccccccccc")...))
		}, func(err error) bool { var bad badRequest; return errors.As(err, &bad) }},
	} {
		t.Run(name, func(t *testing.T) {
			h := fakeHarness(t, f, nil)
			ids := threeTargets(t, h, f)
			if _, err := h.s.SetTargets(nil, keep(ids[0], ids[2])); err != nil {
				t.Fatal(err)
			}
			tc.between(h, ids)
			if _, err := h.s.RestoreTarget(ids[1]); !tc.want(err) {
				t.Fatalf("restore = %v", err)
			}
		})
	}
}

// A failed write keeps the removed target restorable; the retry succeeds.
func TestRestoreTargetWriteFailureRetries(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	ids := threeTargets(t, h, f)
	if _, err := h.s.SetTargets(nil, keep(ids[0], ids[2])); err != nil {
		t.Fatal(err)
	}
	// A non-empty directory where the file is renamed to fails for root too.
	if err := os.Remove(h.cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(h.cfg, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.s.RestoreTarget(ids[1]); err == nil {
		t.Fatal("restore reported success with a broken config file")
	}
	if len(h.s.view().Targets) != 2 {
		t.Fatal("failed restore changed the live list")
	}
	if err := os.RemoveAll(h.cfg); err != nil {
		t.Fatal(err)
	}
	if v, err := h.s.RestoreTarget(ids[1]); err != nil || v.Targets[1].ID != ids[1] {
		t.Fatalf("retry = %+v %v", v, err)
	}
}

func TestRestoreTargetRoute(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	ids := threeTargets(t, h, f)
	if _, err := h.s.SetTargets(nil, keep(ids[0], ids[2])); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.s.Register(mux)
	call := func(id string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/notify/targets/"+id+"/restore", nil))
		return rec.Code
	}
	for _, want := range []struct {
		id   string
		code int
	}{{ids[1], 200}, {ids[1], 409}, {"0123456789abcdef", 404}} {
		if got := call(want.id); got != want.code {
			t.Fatalf("restore %s = %d, want %d", want.id, got, want.code)
		}
	}
}
