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
		"web/docs/licenses/mermaid-LICENSE.txt",
		"web/docs/licenses/mermaid-NOTICE.txt",
		"web/docs/licenses/tailcat.txt",
		"web/vendor/code-editor/dist/editor.mjs",
		"web/vendor/code-editor/dist/patch.mjs",
		"web/vendor/code-editor/LICENSES.txt",
		"web/vendor/rich-markdown/rich-markdown.mjs",
		"web/vendor/rich-markdown/katex.mjs",
		"web/vendor/rich-markdown/katex.css",
		"web/vendor/rich-markdown/fonts/KaTeX_Main-Regular.woff2",
		"web/vendor/rich-markdown/diff3.mjs",
		"web/vendor/rich-markdown/LICENSES.txt",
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
		switch name {
		case "package.json", "package-lock.json", "build.mjs", "BUILD.md", "entry.js", "diff3.js", "katex.js":
			return fmt.Errorf("build input embedded: %s", p)
		}
		if strings.Contains(name, ".test.") || strings.Contains(name, "_test.") || strings.HasSuffix(name, ".map") {
			return fmt.Errorf("non-release file embedded: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
