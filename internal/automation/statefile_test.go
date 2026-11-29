package automation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

// A2 wrote both automation files without a version: they upgrade to 2 with
// the switches, review rounds and feedback budgets intact.
func TestA2AutomationFilesUpgradeAndReadBack(t *testing.T) {
	f := newFixture(t)
	rawCfg := statefiletest.Install(t, "config/automation.json", f.o.ConfigFile)
	rawState := statefiletest.Install(t, "state/automation.json", f.o.StateFile)
	var want savedState
	if err := json.Unmarshal(rawState, &want); err != nil {
		t.Fatal(err)
	}
	s, err := New(f.o)
	if err != nil {
		t.Fatal(err)
	}
	if st := s.Status(); !st.CrossReview || st.FailureFeedback {
		t.Fatalf("switches %+v", st.Settings)
	}
	if len(s.doc.Reviews) != 1 || len(s.doc.Failures) != 1 {
		t.Fatalf("records %+v", s.doc)
	}
	for k, r := range want.Reviews {
		if got := s.doc.Reviews[k]; got.Rounds != r.Rounds || got.Revision != r.Revision || !got.LastStop.Equal(r.LastStop) {
			t.Fatalf("review %s: %+v, want %+v", k, got, r)
		}
	}
	for k, r := range want.Failures {
		if got := s.doc.Failures[k]; strings.Join(got.Occurrences, ",") != strings.Join(r.Occurrences, ",") || got.Notified != r.Notified {
			t.Fatalf("failure %s: %+v, want %+v", k, got, r)
		}
	}
	for path, raw := range map[string][]byte{f.o.ConfigFile: rawCfg, f.o.StateFile: rawState} {
		if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 2`) {
			t.Fatalf("%s not upgraded", path)
		}
		if b := statefiletest.Siblings(t, path, ".pre-v2-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
			t.Fatalf("%s backup %v", path, b)
		}
	}
	off := false
	if _, err := s.UpdateSettings(SettingsPatch{CrossReview: &off}); err != nil {
		t.Fatal(err)
	}
}

// BG123-01: after the purge rewrote the notices in the state file, the
// service takes the file back, so its next save does not write the old
// text again.
func TestPurgedNoticeIsNotWrittenBack(t *testing.T) {
	f := newFixture(t)
	f.s.reportError(context.Background(), "检查失败", errors.New("见 http://x.in/a"))
	b, err := os.ReadFile(f.o.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := statefile.RedactStrings(b, func(s string) string { return strings.ReplaceAll(s, "http://x.in/a", "[已清理]") })
	if err := os.WriteFile(f.o.StateFile, out, 0600); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()
	f.s.reportError(context.Background(), "另一项", errors.New("新的")) // a save
	if b, _ := os.ReadFile(f.o.StateFile); strings.Contains(string(b), "http://x.in/a") || !strings.Contains(string(b), "新的") {
		t.Fatalf("after the save: %s", b)
	}
}

// BG212-02: the purge rewrites the state file under the service's lock.
func TestPurgeRewritesAutomationUnderItsLock(t *testing.T) {
	f := newFixture(t)
	if err := stateKind.WithTextLock(f.o.StateFile, func() error {
		if f.s.mu.TryLock() {
			f.s.mu.Unlock()
			t.Error("the service lock was free during the rewrite")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// FT126-03 added notice levels and reviewHandoff (D68: version 2, so a
// version-1 build opens these files read-only instead of dropping the new
// fields). A version-1 notice was always an error and says so after the
// upgrade; the new switch starts off.
func TestVersion1NoticesBecomeErrorsAtVersion2(t *testing.T) {
	f := newFixture(t)
	v1 := []byte(`{"version":1,"reviews":{},"failures":{},"notices":[{"id":"n1","title":"失败自动回传已停止","body":"三次","at":"2026-11-05T10:00:00Z"}]}`)
	statefiletest.Write(t, f.o.StateFile, v1)
	statefiletest.Write(t, f.o.ConfigFile, []byte(`{"version":1,"crossReview":true,"failureFeedback":false}`))
	s, err := New(f.o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	st := s.Status()
	if len(st.Notices) != 1 || st.Notices[0].Level != LevelError || !st.CrossReview || st.ReviewHandoff {
		t.Fatalf("after upgrade: %+v", st)
	}
	for _, path := range []string{f.o.StateFile, f.o.ConfigFile} {
		if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 2`) || len(statefiletest.Siblings(t, path, ".pre-v2-")) != 1 {
			t.Fatalf("%s not at version 2 with a backup:\n%s", path, statefiletest.Read(t, path))
		}
	}
}
