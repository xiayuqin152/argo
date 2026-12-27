package index

import (
	"context"
	"path"
	"path/filepath"
	"strings"
)

// ParseKind is the Kind named s (the JSON form, e.g. "function").
func ParseKind(s string) (Kind, bool) {
	for i, n := range kindNames {
		if n == s && Kind(i) != KindUnknown {
			return Kind(i), true
		}
	}
	return KindUnknown, false
}

// KindNames lists the kind names ParseKind accepts.
func KindNames() []string { return append([]string(nil), kindNames[1:]...) }

// Lookup returns the symbols of roots named exactly name (case-sensitive),
// for `loomd index def` (FT161-01). A name "Q.name" or "Q::name" also
// requires the container to be Q or end in ".Q" / "::Q"; for Go, Q may
// instead be the package directory ("ledger.Split"). Non-empty kinds keep
// only those kinds. Matches are ordered by root (as given), definitions
// before declarations, path and line, and capped at MaxDefinitions; total is
// the count before the cap. Roots not indexed yet start indexing and
// contribute what they already have.
func (m *Manager) Lookup(ctx context.Context, name string, kinds []Kind, roots []string) (matches []Match, total int, err error) {
	qual, name := splitQualified(name)
	if name == "" {
		return nil, 0, nil
	}
	snaps, err := m.snapshots(ctx, roots)
	if err != nil {
		return nil, 0, err
	}
	want := map[Kind]bool{}
	for _, k := range kinds {
		want[k] = true
	}
	return lookupExact(ctx, snaps, name, MaxDefinitions, true, func(root string, f *fileData, e *entry) bool {
		return (len(want) == 0 || want[e.kind]) && (qual == "" || qualifies(e.container, qual, root, f))
	})
}

// Exact hits arrive in path and source order, including incremental updates.
// Keep declarations only to fill this root's remaining slots after definitions.
// Lookup needs the uncapped count, while a batch can stop at the limit.
func lookupExact(ctx context.Context, snaps []rootSnap, name string, limit int, countAll bool, accept func(string, *fileData, *entry) bool) ([]Match, int, error) {
	matches := []Match{}
	var decls []location
	total := 0
	done := ctx.Done()
	for _, rs := range snaps {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		decls = decls[:0]
		rs.snap.forEachExactName(name, func(f *fileData, e *entry) bool {
			select {
			case <-done:
				return false
			default:
			}
			if !accept(rs.root, f, e) {
				return true
			}
			total++
			if e.kind == KindDeclaration {
				if len(matches)+len(decls) < limit {
					decls = append(decls, location{file: f, sym: e})
				}
			} else if len(matches) < limit {
				matches = append(matches, toMatch(rs.root, f, e))
			}
			return countAll || len(matches) < limit
		})
		for _, d := range decls[:min(len(decls), limit-len(matches))] {
			matches = append(matches, toMatch(rs.root, d.file, d.sym))
		}
		if !countAll && len(matches) == limit {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	return matches, total, nil
}

// LookupBatch resolves exact symbol definitions for multiple bare symbol names
// in a single snapshot pass using O(K log N) binary searches over nameRefs,
// avoiding hundreds of full-index fuzzy scans when rendering Markdown previews.
func (m *Manager) LookupBatch(ctx context.Context, names []string, roots []string, perNameLimit int) (map[string][]Match, error) {
	out := make(map[string][]Match, len(names))
	if len(names) == 0 || perNameLimit <= 0 {
		return out, nil
	}
	snaps, err := m.snapshots(ctx, roots)
	if err != nil {
		return nil, err
	}
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" || len(name) > MaxQueryBytes {
			continue
		}
		if _, seen := out[name]; seen {
			continue
		}
		matches, _, err := lookupExact(ctx, snaps, name, perNameLimit, false, func(_ string, _ *fileData, e *entry) bool {
			return e.kind != KindHeading
		})
		if err != nil {
			return nil, err
		}
		out[name] = matches
	}
	return out, nil
}

// qualifies reports whether a symbol's container (or, for Go, its package
// directory) matches the qualifier of "Q.name" / "Q::name".
func qualifies(container, qual, root string, f *fileData) bool {
	if container == qual || strings.HasSuffix(container, "::"+qual) || strings.HasSuffix(container, "."+qual) {
		return true
	}
	if f.lang != LangGo {
		return false
	}
	dir := path.Dir(f.path)
	if dir == "." {
		return filepath.Base(root) == qual
	}
	return path.Base(dir) == qual
}
