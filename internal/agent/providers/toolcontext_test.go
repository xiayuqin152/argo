package providers

import (
	"github.com/pelletier/go-toml/v2"
	"os"
	"path/filepath"
	"testing"
)

func TestCodexToolContextKeepsSelectedProfileAndOverrideInstructions(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "config.toml")
	original := []byte("developer_instructions='global rules'\n[profiles.work]\ndeveloper_instructions='profile rules'\n")
	if err := os.WriteFile(file, original, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args  []string
		extra []string
		want  string
	}{
		{nil, nil, "global rules"},
		{[]string{"-p", "work"}, nil, "profile rules"},
		{[]string{"-pwork"}, nil, "profile rules"},
		{[]string{"--profile=work", "-c", `developer_instructions="override rules"`}, nil, "override rules"},
		{[]string{`-cdeveloper_instructions="short override"`}, nil, "short override"},
		{nil, []string{"resume", "-p", "work", "sess-1"}, "profile rules"},
		{nil, []string{"fork", "-p", "work", "sess-1"}, "profile rules"},
		{nil, []string{"resume", "--", "-p", "work"}, "global rules"},
	} {
		args, err := appendCodexInstructionsWithExtra(tc.args, tc.extra, home, "Argo context")
		if err != nil {
			t.Fatal(err)
		}
		var value map[string]any
		if err := toml.Unmarshal([]byte(args[len(args)-1]), &value); err != nil {
			t.Fatal(err)
		}
		if value["developer_instructions"] != tc.want+"\n\nArgo context" {
			t.Fatalf("args=%v extra=%v instruction text: %+v (want %q)", tc.args, tc.extra, value, tc.want)
		}
	}
	unchanged, err := os.ReadFile(file)
	if err != nil || string(unchanged) != string(original) {
		t.Fatal("rewrote user config")
	}
	if _, err := appendCodexInstructions(nil, home, "Argo context"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("invalid=["), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := appendCodexInstructions(nil, home, "Argo context"); err == nil {
		t.Fatal("ignored unreadable user configuration")
	}
	if argoToolContext(nil) != "" {
		t.Fatal("unexpected note")
	}
}
