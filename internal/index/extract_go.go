package index

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
)

// extractGo uses go/parser. A file with syntax errors still yields the
// declarations parsed before the error, which matters for unsaved buffers.
func extractGo(e *emitter, src []byte) {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if f == nil {
		return
	}
	file := fset.File(f.Pos())
	off := func(p token.Pos) int {
		if !p.IsValid() || file == nil {
			return -1
		}
		return file.Offset(p)
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name == nil || d.Name.Name == "_" {
				continue
			}
			if d.Recv != nil && len(d.Recv.List) > 0 {
				e.add(d.Name.Name, KindMethod, goRecvName(d.Recv.List[0].Type), off(d.Name.Pos()))
			} else {
				e.add(d.Name.Name, KindFunction, "", off(d.Name.Pos()))
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					goTypeSpec(e, s, off)
				case *ast.ValueSpec:
					kind := KindVariable
					if d.Tok == token.CONST {
						kind = KindConstant
					}
					for _, n := range s.Names {
						if n.Name != "_" {
							e.add(n.Name, kind, "", off(n.Pos()))
						}
					}
				}
			}
		}
	}
}

func goTypeSpec(e *emitter, s *ast.TypeSpec, off func(token.Pos) int) {
	name := s.Name.Name
	switch t := s.Type.(type) {
	case *ast.StructType:
		e.add(name, KindStruct, "", off(s.Name.Pos()))
		if t.Fields != nil {
			for _, fld := range t.Fields.List {
				for _, n := range fld.Names {
					if n.Name != "_" {
						e.add(n.Name, KindField, name, off(n.Pos()))
					}
				}
			}
		}
	case *ast.InterfaceType:
		e.add(name, KindInterface, "", off(s.Name.Pos()))
		if t.Methods != nil {
			for _, m := range t.Methods.List {
				if _, ok := m.Type.(*ast.FuncType); !ok {
					continue // embedded interface or type set
				}
				for _, n := range m.Names {
					e.add(n.Name, KindMethod, name, off(n.Pos()))
				}
			}
		}
	default:
		e.add(name, KindType, "", off(s.Name.Pos()))
	}
}

// goRecvName returns the type name of a method receiver: *T, T[K] and
// *T[K, V] all give "T".
func goRecvName(x ast.Expr) string {
	for {
		switch t := x.(type) {
		case *ast.StarExpr:
			x = t.X
		case *ast.ParenExpr:
			x = t.X
		case *ast.IndexExpr:
			x = t.X
		case *ast.IndexListExpr:
			x = t.X
		case *ast.Ident:
			return t.Name
		default:
			return ""
		}
	}
}

// goImports returns the import path for each package name visible in src.
// The name is the explicit alias or a guess from the path (last element,
// skipping a /vN major version and dropping go-/-go affixes and .vN).
func goImports(src []byte) map[string]string {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, parser.ImportsOnly|parser.SkipObjectResolution)
	if f == nil {
		return nil
	}
	m := map[string]string{}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := ""
		if imp.Name != nil {
			name = imp.Name.Name
			if name == "_" || name == "." {
				continue
			}
		} else {
			name = goPackageNameGuess(p)
		}
		m[name] = p
	}
	return m
}

func goPackageNameGuess(p string) string {
	parts := strings.Split(p, "/")
	last := parts[len(parts)-1]
	if len(parts) > 1 && len(last) > 1 && last[0] == 'v' && isDigits(last[1:]) {
		last = parts[len(parts)-2]
	}
	if i := strings.Index(last, ".v"); i > 0 && isDigits(last[i+2:]) {
		last = last[:i]
	}
	last = strings.TrimPrefix(last, "go-")
	last = strings.TrimSuffix(last, "-go")
	last = strings.TrimSuffix(last, ".go")
	return strings.ReplaceAll(last, "-", "_")
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// extractGoMod records the module path of a go.mod file as a module symbol;
// Definition uses it to map import paths onto directories.
func extractGoMod(e *emitter, src []byte) {
	ls, starts := lines(src)
	for i, l := range ls {
		t := bytes.TrimSpace(l)
		if len(t) <= len("module") || !bytes.HasPrefix(t, []byte("module")) || !bytes.ContainsRune([]byte(" \t\"`"), rune(t[len("module")])) {
			continue
		}
		rest := bytes.TrimSpace(t[len("module"):])
		if j := bytes.Index(rest, []byte("//")); j >= 0 {
			rest = bytes.TrimSpace(rest[:j])
		}
		mod := strings.Trim(string(rest), `"`+"`")
		if mod == "" {
			continue
		}
		e.add(mod, KindModule, "", starts[i]+bytes.Index(l, rest))
		return
	}
}
