package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"loom/internal/statefile"
)

// These reviewed snapshots belong to the persisted types, not API fixtures:
// walking their declarations also finds optional, embedded and nested fields
// with zero values. Keep the golden baseline when adding fields. Either bump
// Current (with the required migration), set Passthrough and retain unknown
// members, or explain a safe loss next to the field:
//
//	// statefile:discard-safe <kind-name>: <why an old writer may drop it>
//
// Rebaseline only after reviewing that compatibility decision; rewriting a
// golden at the same version is not a compatibility strategy. A golden's
// current is the last released version of the kind: while the source carries
// an unreleased bump, older binaries open the file read-only and fields may
// still be added to it. A kind no release has written yet has current 0.
// Rebaseline those kinds to their new Current when the release ships.
// channels.json
// additionally needs a new storage kind for new entry semantics; its real
// previous-release writeback test is scripts/test-statefile-downgrade.sh.
type stateFieldsGolden struct {
	Current     int               `json:"current"`
	Package     string            `json:"package"`
	Type        string            `json:"type"`
	Fields      []string          `json:"fields"`
	DiscardSafe map[string]string `json:"discardSafe,omitempty"`
}

type stateJSONField struct {
	position string
	comment  string
}

func TestStatefileFieldsGolden(t *testing.T) {
	path := filepath.Join("..", "..", "internal", "statefile", "testdata", "fields.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]stateFieldsGolden
	if err := json.Unmarshal(b, &golden); err != nil {
		t.Fatal(err)
	}
	source := stateFieldSource{root: filepath.Join("..", ".."), packages: map[string]map[string]stateTypeDecl{}}
	for _, k := range statefile.Kinds() {
		t.Run(k.Name, func(t *testing.T) {
			g, ok := golden[k.Name]
			if !ok {
				t.Fatal("registered statefile kind needs a persisted-type field golden in", path)
			}
			delete(golden, k.Name)
			fields := source.fields(t, g.Package, g.Type)
			if issues := stateFieldChanges(k, g, fields); len(issues) != 0 {
				t.Fatalf("%s", strings.Join(issues, "\n"))
			}
		})
	}
	if len(golden) != 0 {
		t.Fatalf("goldens without a registered kind: %v", slices.Sorted(maps.Keys(golden)))
	}
}

func stateFieldChanges(k *statefile.Kind, g stateFieldsGolden, fields map[string]stateJSONField) []string {
	var issues []string
	// Reviewed exceptions remain tied to source comments even after their
	// fields have joined the golden. Removing a safety rationale must fail.
	for _, name := range slices.Sorted(maps.Keys(g.DiscardSafe)) {
		field, ok := fields[name]
		reason := g.DiscardSafe[name]
		if !ok || reason == "" || stateDiscardReason(k.Name, field.comment) != reason {
			issues = append(issues, fmt.Sprintf("%s: reviewed discard policy for %s needs a matching statefile:discard-safe source comment and nonempty reason", k.Name, name))
		}
	}
	if k.Current < g.Current {
		return append(issues, fmt.Sprintf("%s Current decreased from golden v%d to v%d", k.Name, g.Current, k.Current))
	}
	if k.Current > g.Current || k.Passthrough {
		return issues
	}
	known := map[string]bool{}
	for _, field := range g.Fields {
		known[field] = true
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		field := fields[name]
		if known[name] {
			continue
		}
		marker := "statefile:discard-safe " + k.Name + ":"
		if stateDiscardReason(k.Name, field.comment) != "" {
			continue
		}
		issues = append(issues, fmt.Sprintf("%s: %s adds JSON field %s at v%d; bump Current, retain unknown fields with Passthrough, or document %q and a safe-discard reason next to the field", field.position, k.Name, name, k.Current, marker))
	}
	for _, name := range g.Fields {
		if _, ok := fields[name]; !ok {
			issues = append(issues, fmt.Sprintf("%s: golden field %s disappeared at v%d; review the persisted shape before rebaselining", k.Name, name, k.Current))
		}
	}
	return issues
}

func stateDiscardReason(kind, comment string) string {
	_, reason, ok := strings.Cut(comment, "statefile:discard-safe "+kind+":")
	if !ok {
		return ""
	}
	return strings.TrimSpace(strings.SplitN(reason, "\n", 2)[0])
}

func TestStatefileFieldChangePolicy(t *testing.T) {
	g := stateFieldsGolden{Current: 1, Fields: []string{"$.old"}}
	for _, tc := range []struct {
		name    string
		current int
		pass    bool
		comment string
		allowed bool
	}{
		{"unversioned addition", 1, false, "", false},
		{"version bump", 2, false, "", true},
		{"passthrough", 1, true, "", true},
		{"documented loss", 1, false, "statefile:discard-safe example: rebuildable display hint", true},
		{"empty reason", 1, false, "statefile:discard-safe example:", false},
		{"other kind", 1, false, "statefile:discard-safe other: display hint", false},
		{"version decrease", 0, true, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := map[string]stateJSONField{"$.old": {}, "$.new": {comment: tc.comment}}
			issues := stateFieldChanges(&statefile.Kind{Name: "example", Current: tc.current, Passthrough: tc.pass}, g, fields)
			if (len(issues) == 0) != tc.allowed {
				t.Fatalf("allowed=%v: %v", tc.allowed, issues)
			}
		})
	}
	t.Run("reviewed discard comments", func(t *testing.T) {
		for _, tc := range []struct {
			name, reason, comment string
			allowed               bool
		}{
			{"matching reason", "display hint", "statefile:discard-safe example: display hint", true},
			{"removed comment", "display hint", "", false},
			{"different reason", "display hint", "statefile:discard-safe example: user text", false},
			{"other kind", "display hint", "statefile:discard-safe other: display hint", false},
			{"empty reason", "", "statefile:discard-safe example:", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				golden := stateFieldsGolden{Current: 1, Fields: []string{"$.old"}, DiscardSafe: map[string]string{"$.old": tc.reason}}
				issues := stateFieldChanges(&statefile.Kind{Name: "example", Current: 1}, golden, map[string]stateJSONField{"$.old": {comment: tc.comment}})
				if (len(issues) == 0) != tc.allowed {
					t.Fatalf("allowed=%v: %v", tc.allowed, issues)
				}
			})
		}
	})
}

type stateTypeDecl struct {
	expr    ast.Expr
	imports map[string]string
}

// A source walk avoids exporting owners' private on-disk structs merely for
// this guard. Maps and RawMessage/any are open data, represented by .*;
// standard-library value types (time.Time, json.Number, ...) are leaves.
type stateFieldSource struct {
	root     string
	packages map[string]map[string]stateTypeDecl
	fset     token.FileSet
}

func (s *stateFieldSource) declarations(t *testing.T, pkg string) map[string]stateTypeDecl {
	t.Helper()
	if decls, ok := s.packages[pkg]; ok {
		return decls
	}
	bp, err := build.Default.ImportDir(filepath.Join(s.root, pkg), 0)
	if err != nil {
		t.Fatal(err)
	}
	decls := map[string]stateTypeDecl{}
	for _, name := range append(bp.GoFiles, bp.CgoFiles...) {
		f, err := parser.ParseFile(&s.fset, filepath.Join(bp.Dir, name), nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		imports := map[string]string{}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			name := filepath.Base(path)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			imports[name] = path
		}
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts := spec.(*ast.TypeSpec)
				decls[ts.Name.Name] = stateTypeDecl{ts.Type, imports}
			}
		}
	}
	s.packages[pkg] = decls
	return decls
}

func (s *stateFieldSource) fields(t *testing.T, pkg, name string) map[string]stateJSONField {
	t.Helper()
	expr, err := parser.ParseExpr(name)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]stateJSONField{}
	s.walk(t, pkg, stateTypeDecl{expr: expr}, "$", "", map[string]bool{}, out)
	if len(out) == 0 {
		t.Fatalf("%s.%s has no JSON fields; fix the golden's persisted type", pkg, name)
	}
	return out
}

func (s *stateFieldSource) walk(t *testing.T, pkg string, decl stateTypeDecl, prefix, comment string, stack map[string]bool, out map[string]stateJSONField) {
	t.Helper()
	next := func(expr ast.Expr, path string) {
		s.walk(t, pkg, stateTypeDecl{expr, decl.imports}, path, comment, stack, out)
	}
	switch expr := decl.expr.(type) {
	case *ast.StarExpr:
		next(expr.X, prefix)
	case *ast.ArrayType:
		next(expr.Elt, prefix+"[]")
	case *ast.MapType:
		out[prefix+".*"] = stateJSONField{s.fset.Position(expr.Pos()).String(), comment}
		next(expr.Value, prefix+".*")
	case *ast.InterfaceType:
		out[prefix+".*"] = stateJSONField{s.fset.Position(expr.Pos()).String(), comment}
	case *ast.SelectorExpr:
		alias, ok := expr.X.(*ast.Ident)
		if !ok {
			t.Fatalf("unsupported persisted type at %s", s.fset.Position(expr.Pos()))
		}
		imp := decl.imports[alias.Name]
		if strings.HasPrefix(imp, "loom/") {
			s.walk(t, strings.TrimPrefix(imp, "loom/"), stateTypeDecl{expr: expr.Sel}, prefix, comment, stack, out)
		} else if imp == "encoding/json" && expr.Sel.Name == "RawMessage" {
			out[prefix+".*"] = stateJSONField{s.fset.Position(expr.Pos()).String(), comment}
		}
	case *ast.Ident:
		if expr.Name == "any" {
			out[prefix+".*"] = stateJSONField{s.fset.Position(expr.Pos()).String(), comment}
			return
		}
		key := pkg + "." + expr.Name
		if stack[key] {
			return // a recursive record's members have already been inspected
		}
		if typ, ok := s.declarations(t, pkg)[expr.Name]; ok {
			stack[key] = true
			s.walk(t, pkg, typ, prefix, comment, stack, out)
			delete(stack, key)
		}
	case *ast.StructType:
		for _, field := range expr.Fields.List {
			tag := ""
			if field.Tag != nil {
				raw, err := strconv.Unquote(field.Tag.Value)
				if err != nil {
					t.Fatal(err)
				}
				tag = strings.Split(reflect.StructTag(raw).Get("json"), ",")[0]
			}
			if tag == "-" {
				continue
			}
			comments := comment + "\n" + field.Doc.Text() + field.Comment.Text()
			if len(field.Names) == 0 && tag == "" {
				s.walk(t, pkg, stateTypeDecl{field.Type, decl.imports}, prefix, comments, stack, out)
				continue
			}
			for _, name := range field.Names {
				if !name.IsExported() {
					continue
				}
				jsonName := tag
				if jsonName == "" {
					jsonName = name.Name
				}
				path := prefix + "." + jsonName
				out[path] = stateJSONField{s.fset.Position(field.Pos()).String(), comments}
				s.walk(t, pkg, stateTypeDecl{field.Type, decl.imports}, path, comments, stack, out)
			}
		}
	}
}
