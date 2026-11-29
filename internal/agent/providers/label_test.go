package providers

import (
	"maps"
	"os"
	"regexp"
	"testing"
)

// The page's cliLabel (web/js/util.js LABELS) and AgentLabel, which the Mac
// notification titles use, name every catalog id the same way.
func TestAgentLabelMatchesThePageTable(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("../../../web/js/util.js")
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)const LABELS = \{(.*?)\};`).FindSubmatch(src)
	if block == nil {
		t.Fatal("LABELS table not found in web/js/util.js")
	}
	page := map[string]string{}
	for _, m := range regexp.MustCompile(`'?([\w-]+)'?:\s*'([^']*)'`).FindAllSubmatch(block[1], -1) {
		page[string(m[1])] = string(m[2])
	}
	catalog := map[string]string{}
	for _, s := range agentCatalog {
		catalog[s.ID] = AgentLabel(s.ID)
	}
	if !maps.Equal(page, catalog) {
		t.Fatalf("page LABELS %v\ncatalog     %v", page, catalog)
	}
	if got := AgentLabel("自有 CLI"); got != "自有 CLI" {
		t.Fatalf("unknown name changed: %q", got)
	}
}
