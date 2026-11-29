package discover

import (
	"fmt"
	"path/filepath"
)

// ParseRoots selects repeated `roots=<path>` query values. Exact stored paths
// take priority over filepath.Clean aliases. Every item must be allowed; otherwise it
// returns an error wrapping ErrNotAllowed (respond 403). Empty items are
// rejected too. Duplicates collapse; the result keeps the allowed spelling in
// request order. Omitting the parameter selects all allowed roots.
func ParseRoots(param []string, allowed []string) ([]string, error) {
	if len(param) == 0 {
		return append([]string(nil), allowed...), nil
	}
	byClean := make(map[string]string, len(allowed))
	byPath := make(map[string]string, len(allowed))
	for _, a := range allowed {
		byPath[a] = a
		byClean[filepath.Clean(a)] = a
	}
	var out []string
	seen := map[string]bool{}
	for _, item := range param {
		if item == "" {
			return nil, fmt.Errorf("roots 参数含空项: %w", ErrNotAllowed)
		}
		if !filepath.IsAbs(item) {
			return nil, fmt.Errorf("不是该工作区的根目录: %s: %w", item, ErrNotAllowed)
		}
		a, ok := byPath[item]
		if !ok {
			a, ok = byClean[filepath.Clean(item)]
		}
		if !ok {
			return nil, fmt.Errorf("不是该工作区的根目录: %s: %w", item, ErrNotAllowed)
		}
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out, nil
}
