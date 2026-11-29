package nametags

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"
)

// The page (web/js/name-tags.js), LoomKit (AgentNameTags) and this package
// run the same cases.
func TestFixture(t *testing.T) {
	b, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/name-tags.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Contexts [][2]string `json:"contexts"`
		Cases    []struct {
			Name  string            `json:"name"`
			Items []Item            `json:"items"`
			Want  map[string]string `json:"want"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	if len(fx.Cases) == 0 || len(fx.Contexts) == 0 {
		t.Fatal("empty fixture")
	}
	for _, c := range fx.Contexts {
		if got := ContextName(c[0]); got != c[1] {
			t.Errorf("ContextName(%q) = %q, want %q", c[0], got, c[1])
		}
	}
	for _, c := range fx.Cases {
		if got := Tags(c.Items); !reflect.DeepEqual(got, c.Want) {
			t.Errorf("%s: %v, want %v", c.Name, got, c.Want)
		}
	}
}

func TestPlaceAndClock(t *testing.T) {
	roots := []string{"/w/repos/loom/main", "/w/repos/loom/worktrees/feat-b", "/w/repos/loom/worktrees/feat-b-2"}
	for cwd, want := range map[string]string{
		"/w/repos/loom/worktrees/feat-b":         "feat-b",
		"/w/repos/loom/worktrees/feat-b/web/js":  "feat-b",
		"/w/repos/loom/worktrees/feat-b-2/x*[?]": "feat-b-2",
		"/w/repos/loom/main/":                    "main",
		"/tmp/elsewhere":                         "",
		"":                                       "",
	} {
		if got := Place(roots, cwd); got != want {
			t.Errorf("Place(%q) = %q, want %q", cwd, got, want)
		}
	}
	shanghai := time.FixedZone("CST", 8*3600)
	if got := Clock(time.Date(2026, 11, 6, 2, 2, 0, 0, time.UTC), shanghai); got != "10:02" {
		t.Errorf("Clock = %q", got)
	}
	if got := Clock(time.Time{}, shanghai); got != "" {
		t.Errorf("zero time = %q", got)
	}
}
