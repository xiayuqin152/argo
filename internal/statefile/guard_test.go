package statefile

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// BG49-01 (D68): no message tells the user to delete or hand-repair a state
// file and restart; owners set it aside or open it read-only and name the
// backup. A feature merged later (timezone.json) brought the text back once.
func TestNoRepairOrDeletePrompts(t *testing.T) {
	bad := regexp.MustCompile(`修复或删除|修好或删除|删除该文件|或删除[^"。；]{0,40}后重启`)
	var hits []string
	for _, root := range []string{"../../internal", "../../cmd", "../../web/js"} {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasSuffix(p, "_test.go") || strings.Contains(p, "node_modules") ||
				!(strings.HasSuffix(p, ".go") || strings.HasSuffix(p, ".js")) {
				return nil
			}
			b, err := os.ReadFile(p)
			if err == nil && bad.Match(b) {
				hits = append(hits, p)
			}
			return nil
		})
	}
	if len(hits) > 0 {
		t.Fatalf("repair-or-delete prompts in %v", hits)
	}
}
