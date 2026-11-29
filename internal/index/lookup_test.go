package index

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FT161-01: Lookup is an exact-name definition query over the given roots,
// in root order, definitions before declarations, capped at MaxDefinitions.
func TestLookup(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	writeFiles(t, a, map[string]string{
		"ledger/ledger.go": "package ledger\n\nfunc Split() {}\nfunc SplitAll() {}\n\ntype Manager struct{}\n\nfunc (m *Manager) Lookup() {}\n",
		"other/other.go":   "package other\n\nfunc Split() {}\n",
		"a.h":              "namespace ns {\nclass Foo {};\nvoid Bar();\n}\n",
		"b.cc":             "namespace ns {\nvoid Bar() {}\nint Foo(int x) { return x; }\n}\n",
		// Wildcards and a multi-byte directory and identifier.
		"目录/w*[?].go": "package 目录\n\nfunc 函数() {}\n",
	})
	var many strings.Builder
	many.WriteString("package many\n")
	for i := range MaxDefinitions + 10 {
		fmt.Fprintf(&many, "type T%d struct{ Many int }\n", i)
	}
	writeFiles(t, b, map[string]string{"split.go": "package b\n\nfunc Split() {}\n", "many.go": many.String()})
	// A root reached through a symlink (macOS /tmp is one) keeps its path.
	link := filepath.Join(base, "link")
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, "")
	build(t, m, a, link)

	loc := func(ms []Match) []string {
		var out []string
		for _, x := range ms {
			rel, _ := filepath.Rel(base, x.Path)
			out = append(out, fmt.Sprintf("%s:%d %s %s", rel, x.Line, x.Kind, x.Container))
		}
		return out
	}
	for _, c := range []struct {
		name  string
		kinds []Kind
		want  []string
	}{
		{"Split", nil, []string{"a/ledger/ledger.go:3 function ", "a/other/other.go:3 function ", "link/split.go:3 function "}},
		{"ledger.Split", nil, []string{"a/ledger/ledger.go:3 function "}},
		{"nope.Split", nil, nil},
		{"Manager.Lookup", nil, []string{"a/ledger/ledger.go:8 method Manager"}},
		{"ns::Foo", []Kind{KindClass}, []string{"a/a.h:2 class ns"}},
		{"Foo", []Kind{KindFunction}, []string{"a/b.cc:3 function ns"}},
		{"Bar", nil, []string{"a/b.cc:2 function ns", "a/a.h:3 declaration ns"}},
		{"函数", nil, []string{"a/目录/w*[?].go:3 function "}},
		{"Spli", nil, nil}, // exact, not fuzzy
	} {
		got, total, err := m.Lookup(context.Background(), c.name, c.kinds, []string{a, link})
		if err != nil {
			t.Fatal(err)
		}
		if g := loc(got); strings.Join(g, "\n") != strings.Join(c.want, "\n") || total != len(c.want) {
			t.Errorf("Lookup(%q, %v) = %d %q, want %q", c.name, c.kinds, total, g, c.want)
		}
	}
	got, total, err := m.Lookup(context.Background(), "Many", nil, []string{link})
	if err != nil || len(got) != MaxDefinitions || total != MaxDefinitions+10 {
		t.Errorf("cap: %d of %d, %v", len(got), total, err)
	}
}
