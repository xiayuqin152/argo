package vscode

import (
	"io/fs"
	"path"
	"sort"
	"strings"
)

// extensionFiles lists the published payload: package.json and runtime JS
// modules, including optional nested modules. Tests and development files
// are not published. Keep this selection and UTF-8 path order in sync with
// loom-bridge/content-hash.js.
func extensionFiles(src fs.FS, root string) ([]string, error) {
	var files []string
	err := fs.WalkDir(src, root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == root {
			return nil
		}
		base := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(base, ".") || base == "test" || base == "tests" || base == "__tests__" || base == "node_modules" {
				return fs.SkipDir
			}
			return nil
		}
		rel := strings.TrimPrefix(name, root+"/")
		if d.Type().IsRegular() && !strings.HasPrefix(base, ".") &&
			(rel == "package.json" || path.Dir(rel) == "." && (path.Ext(base) == ".css" || path.Ext(base) == ".txt" || base == "MERMAID_VERSION") || path.Ext(base) == ".js" && !strings.HasSuffix(base, ".test.js") && !strings.HasSuffix(base, ".spec.js")) {
			files = append(files, rel)
		}
		return nil
	})
	sort.Strings(files)
	return files, err
}
