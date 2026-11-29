package toolsettings

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

var testKind = NewKind("ttest", "测试", "ttest/settings.json")

func TestStoreDefaultSaveAndCorrupt(t *testing.T) {
	dir := t.TempDir()
	s := Store{Dir: dir, Kind: testKind}
	if v, err := s.AgentTools(); err != nil || !v {
		t.Fatalf("default: %v %v", v, err)
	}
	if err := s.Save(false); err != nil {
		t.Fatal(err)
	}
	if v, err := s.AgentTools(); err != nil || v {
		t.Fatalf("saved: %v %v", v, err)
	}
	if err := os.WriteFile(s.Path(), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	// A switch that grants tools does not fail open: the bad file is set
	// aside and the switch reads off.
	if v, err := s.AgentTools(); err != nil || v {
		t.Fatalf("corrupt: %v %v", v, err)
	}
	if q := statefiletest.Siblings(t, s.Path(), ".invalid-"); len(q) != 1 {
		t.Fatalf("not quarantined: %v", q)
	}
	if err := s.Save(true); err != nil {
		t.Fatal(err)
	}
}

// BG52-01: a broken or empty file reads off on every read until the user
// sets the switch again, whatever it said before; the next read must not see
// the quarantined file as absent (default on).
func TestBrokenFileStaysOff(t *testing.T) {
	for _, saved := range []bool{false, true} {
		for name, bad := range map[string]string{"truncated": "{", "empty": "", "blank": " \n", "wrong type": `{"version":1,"agentTools":"yes"}`} {
			t.Run(fmt.Sprintf("%s after %v", name, saved), func(t *testing.T) {
				s := Store{Dir: t.TempDir(), Kind: testKind}
				if err := s.Save(saved); err != nil {
					t.Fatal(err)
				}
				statefiletest.Write(t, s.Path(), []byte(bad))
				for i := 0; i < 2; i++ {
					if v, err := s.AgentTools(); err != nil || v {
						t.Fatalf("read %d: %v %v", i+1, v, err)
					}
				}
				if err := s.Save(true); err != nil {
					t.Fatal(err)
				}
				if v, err := s.AgentTools(); err != nil || !v {
					t.Fatalf("after the user set it: %v %v", v, err)
				}
			})
		}
	}
}

func TestA2SettingsUpgradeToVersion1(t *testing.T) {
	for _, rel := range []string{"state/browser/settings.json", "state/phone/settings.json"} {
		t.Run(rel, func(t *testing.T) {
			s := Store{Dir: t.TempDir(), Kind: testKind}
			raw := statefiletest.Install(t, rel, s.Path())
			if v, err := s.AgentTools(); err != nil || v {
				t.Fatalf("A2 off switch read as %v %v", v, err)
			}
			if !strings.Contains(string(statefiletest.Read(t, s.Path())), `"version": 1`) {
				t.Fatalf("not upgraded: %s", statefiletest.Read(t, s.Path()))
			}
			if b := statefiletest.Siblings(t, s.Path(), ".pre-v1-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
				t.Fatalf("backup %v", b)
			}
			if err := s.Save(true); err != nil {
				t.Fatal(err)
			}
		})
	}
	// A newer build's file is read but never replaced.
	s := Store{Dir: t.TempDir(), Kind: testKind}
	statefiletest.Write(t, s.Path(), []byte(`{"version":2,"agentTools":false}`))
	if v, err := s.AgentTools(); err != nil || v {
		t.Fatalf("newer: %v %v", v, err)
	}
	var ro *statefile.ReadOnlyError
	if err := s.Save(true); !errors.As(err, &ro) {
		t.Fatalf("newer save: %v", err)
	}
}

func TestPutRequiresAgentTools(t *testing.T) {
	s := Store{Dir: t.TempDir(), Kind: testKind}
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{}`, http.StatusBadRequest},
		{`{"agentTools":"no"}`, http.StatusBadRequest},
		{`{"agentTools":false}`, http.StatusOK},
	} {
		req := httptest.NewRequest("PUT", "/api/x/settings", strings.NewReader(tc.body))
		w := httptest.NewRecorder()
		s.Put(w, req)
		if w.Code != tc.code {
			t.Errorf("%s -> %d, want %d", tc.body, w.Code, tc.code)
		}
	}
}

// FT154-03: GET and PUT answer the default (on) next to a saved off.
func TestAnswersCarryDefault(t *testing.T) {
	s := Store{Dir: t.TempDir(), Kind: testKind}
	put := httptest.NewRecorder()
	s.Put(put, httptest.NewRequest("PUT", "/api/x/settings", strings.NewReader(`{"agentTools":false}`)))
	get := httptest.NewRecorder()
	s.Get(get)
	for name, w := range map[string]*httptest.ResponseRecorder{"put": put, "get": get} {
		if got := strings.TrimSpace(w.Body.String()); got != `{"agentTools":false,"defaults":{"agentTools":true}}` {
			t.Errorf("%s: %s", name, got)
		}
	}
}
