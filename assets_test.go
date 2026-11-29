package loom

import (
	"fmt"
	"io/fs"
	"path"
	"strings"
	"testing"
)

// TestWebEmbeddedFilesAreReleaseAssets guards the go:embed list in assets.go.
// web/dev/ holds mocks, e2e scripts, fixtures and node tests; none of it may
// be compiled into loomd. Broad patterns such as "all:web" must fail here.
func TestWebEmbeddedFilesAreReleaseAssets(t *testing.T) {
	required := []string{
		"web/index.html",
		"web/favicon.svg",
	}
	for _, p := range required {
		if _, err := fs.Stat(Web, p); err != nil {
			t.Errorf("release asset %s is not embedded: %v", p, err)
		}
	}
	for _, dir := range []string{"web/css", "web/js", "web/vendor", "web/docs"} {
		found := false
		err := fs.WalkDir(Web, dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				found = true
			}
			return nil
		})
		if err != nil {
			t.Errorf("%s is not embedded: %v", dir, err)
		} else if !found {
			t.Errorf("%s has no embedded files", dir)
		}
	}

	err := fs.WalkDir(Web, "web", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		for _, part := range strings.Split(p, "/") {
			switch part {
			case "dev", "node_modules", "fixtures":
				return fmt.Errorf("non-release directory embedded: %s", p)
			}
		}
		if d.IsDir() {
			return nil
		}
		name := path.Base(p)
		if strings.Contains(name, ".test.") || strings.Contains(name, "_test.") || strings.HasSuffix(name, ".map") {
			return fmt.Errorf("non-release file embedded: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
