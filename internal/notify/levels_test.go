package notify

import (
	"encoding/json"
	"os"
	"testing"
)

// The Mac shell's copy of the table reads the same fixture.
func TestPersonalMatchesTheShellTable(t *testing.T) {
	raw, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/notify-levels.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct {
			Level          string
			NeedsYou, Done bool
			Want           struct{ NeedsYou, Done bool }
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Cases) != 16 {
		t.Fatalf("fixture: %d cases, %v", len(doc.Cases), err)
	}
	for _, c := range doc.Cases {
		if n, d := Personal(c.Level, c.NeedsYou, c.Done); n != c.Want.NeedsYou || d != c.Want.Done {
			t.Errorf("Personal(%q, %v, %v) = %v, %v; want %+v", c.Level, c.NeedsYou, c.Done, n, d, c.Want)
		}
	}
}
