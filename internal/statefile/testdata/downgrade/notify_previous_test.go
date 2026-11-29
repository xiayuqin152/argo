package notify

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The previous release knows only notify.json. Its own target edit must not
// touch notify-outbox.json, a statefile kind it does not know: the current
// reader verifies the bytes afterwards.
func TestPreviousReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	if root == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	dir := filepath.Join(root, "notify")
	cfg := filepath.Join(dir, "notify.json")
	out := filepath.Join(dir, "notify-outbox.json")
	before, err := os.ReadFile(out + ".before")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{ConfigFile: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v := s.view()
	if len(v.Targets) != 2 {
		t.Fatalf("targets: %+v", v)
	}
	yes, no := true, false
	reqs := make([]TargetRequest, 0, len(v.Targets))
	for _, t := range v.Targets {
		reqs = append(reqs, TargetRequest{
			ID: t.ID, Name: t.Name + "（旧版改名）", Kind: t.Kind, URL: t.URL,
			Events: []string{EventAgentQuestion}, IncludeBody: &yes, OnlyWhenAway: &no, Enabled: &yes,
		})
	}
	if _, err := s.SetTargets(nil, reqs); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, before) {
		t.Fatalf("this release changed notify-outbox.json: %s", got)
	}
}
