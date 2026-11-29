package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// FT4-04: the team view and the card carry the launch's permission level
// and the arguments behind it; an engine without levels carries none.
func TestTeamAndCardCarryPermission(t *testing.T) {
	t.Parallel()
	// A native binary, so a wrapper on this machine's PATH plays no part.
	bin := filepath.Join(t.TempDir(), "cli")
	if err := os.WriteFile(bin, []byte("\x7fELF"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id      string
		profile model.Profile
		want    string
	}{
		{"perm-full", model.Profile{Engine: "claude", Command: "claude"}, "full loom --dangerously-skip-permissions"},
		{"perm-edits", model.Profile{Engine: "claude", Command: "claude", Args: []string{"--permission-mode", "acceptEdits"}}, "edits profile --permission-mode acceptEdits"},
		{"perm-ro", model.Profile{Engine: "codex", Command: "codex", Args: []string{"--sandbox", "read-only"}}, "readonly profile --sandbox read-only"},
		{"perm-other", model.Profile{Engine: "other", Command: "gemini"}, ""},
		// BG56-02: a level picked in the ＋ menu.
		{"perm-picked", model.Profile{Engine: "claude", Command: "claude"}, "readonly launch"},
	} {
		c.profile.Path = bin
		m := model.Manifest{ID: c.id, LaunchID: "l", Profile: c.profile, NativeHome: t.TempDir()}
		if c.id == "perm-picked" {
			m.Autonomy = "readonly"
		}
		card := summarize(buildTeam(m, "", model.Snapshot{}, time.Now(), ""))
		raw, _ := json.Marshal(card)
		var out struct {
			Permission, PermissionFrom string
			PermissionArgs             []string
			Autonomy                   string
		}
		json.Unmarshal(raw, &out)
		got := strings.TrimSpace(out.Permission + " " + out.PermissionFrom + " " + strings.Join(out.PermissionArgs, " "))
		if c.id == "perm-picked" {
			got = out.Permission + " " + out.PermissionFrom
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", c.id, got, c.want)
		}
		if c.id == "perm-picked" && out.Autonomy != "readonly" {
			t.Errorf("%s: autonomy %q, want readonly", c.id, out.Autonomy)
		}
		if c.want == "" && strings.Contains(string(raw), "permission") {
			t.Errorf("%s: %s", c.id, raw)
		}
	}
}
