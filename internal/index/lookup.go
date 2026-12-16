package index

import (
	"context"
	"path"
	"path/filepath"
	"sort"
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
	qual := ""
	if i := strings.LastIndex(name, "::"); i > 0 && i+2 < len(name) {
		qual, name = name[:i], name[i+2:]
	} else if i := strings.LastIndexByte(name, '.'); i > 0 && i+1 < len(name) {
		qual, name = name[:i], name[i+1:]
	}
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
	type found struct {
		root int
		file *fileData
		sym  *entry
	}
	var all []found
	for ri, rs := range snaps {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		rs.snap.forEachExactName(name, func(f *fileData, e *entry) bool {
			if len(want) > 0 && !want[e.kind] {
				return true
			}
			if qual != "" && !qualifies(e.container, qual, rs.root, f) {
				return true
			}
			all = append(all, found{ri, f, e})
			return true
		})
	}
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if a.root != b.root {
			return a.root < b.root
		}
		if da, db := a.sym.kind == KindDeclaration, b.sym.kind == KindDeclaration; da != db {
			return db
		}
		if a.file.path != b.file.path {
			return a.file.path < b.file.path
		}
		return a.sym.line < b.sym.line
	})
	total = len(all)
	if len(all) > MaxDefinitions {
		all = all[:MaxDefinitions]
	}
	matches = make([]Match, len(all))
	for i, h := range all {
		matches[i] = toMatch(snaps[h.root].root, h.file, h.sym)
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
	type found struct {
		root int
		file *fileData
		sym  *entry
	}
	seenNames := make(map[string]bool, len(names))
	var all []found
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" || len(name) > 256 || seenNames[name] {
			continue
		}
		seenNames[name] = true
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		all = all[:0]
		for ri, rs := range snaps {
			rs.snap.forEachExactName(name, func(f *fileData, e *entry) bool {
				if e.kind == KindHeading {
					return true
				}
				all = append(all, found{ri, f, e})
				return true
			})
		}
		if len(all) == 0 {
			out[name] = []Match{}
			continue
		}
		sort.SliceStable(all, func(i, j int) bool {
			a, b := all[i], all[j]
			if a.root != b.root {
				return a.root < b.root
			}
			if da, db := a.sym.kind == KindDeclaration, b.sym.kind == KindDeclaration; da != db {
				return db
			}
			if a.file.path != b.file.path {
				return a.file.path < b.file.path
			}
			return a.sym.line < b.sym.line
		})
		if len(all) > perNameLimit {
			all = all[:perNameLimit]
		}
		matches := make([]Match, len(all))
		for i, h := range all {
			matches[i] = toMatch(snaps[h.root].root, h.file, h.sym)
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
