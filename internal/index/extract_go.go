package index

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
)

// extractGo uses go/parser. A file with syntax errors still yields the
// declarations parsed before the error, which matters for unsaved buffers.
func extractGo(e *emitter, src []byte) {
	parseGo(src, parser.SkipObjectResolution).emit(e)
}

type goFile struct {
	*ast.File
	tok *token.File
}

func parseGo(src []byte, mode parser.Mode) goFile {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, "", src, mode)
	if f == nil {
		return goFile{}
	}
	return goFile{f, fset.File(f.Pos())}
}

func (f goFile) emit(e *emitter) {
	if f.tok == nil {
		return
	}
	off := func(p token.Pos) int {
		if !p.IsValid() {
			return -1
		}
		return f.tok.Offset(p)
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name == nil || d.Name.Name == "_" {
				continue
			}
			if d.Recv != nil && len(d.Recv.List) > 0 {
				name, _ := goTypeName(d.Recv.List[0].Type, false)
				e.add(d.Name.Name, KindMethod, name, off(d.Name.Pos()))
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
	switch t := ast.Unparen(s.Type).(type) {
	case *ast.StructType:
		e.add(name, KindStruct, "", off(s.Name.Pos()))
		goStructFields(e, name, t, off)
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

// The index keeps one path per level. Bound the display path without
// dropping deep fields from name lookup or inventing an exact parent.
func fieldPath(parent, name string) string {
	if len(parent)+1+len(name) <= MaxQueryBytes {
		return parent + "." + name
	}
	const omitted = "…"
	if len(omitted)+1+len(name) > MaxQueryBytes {
		return omitted
	}
	return omitted + "." + name
}

func goStructFields(e *emitter, container string, t *ast.StructType, off func(token.Pos) int) {
	if t.Fields == nil {
		return
	}
	e.syms = slices.Grow(e.syms, len(t.Fields.List))
	for _, field := range t.Fields.List {
		for _, n := range field.Names {
			if n.Name != "_" {
				e.add(n.Name, KindField, container, off(n.Pos()))
			}
		}
		// A, B struct{...} has no unique path for its inner fields.
		if len(field.Names) == 1 && field.Names[0].Name != "_" {
			if nested := goFieldStruct(field.Type); nested != nil {
				goStructFields(e, fieldPath(container, field.Names[0].Name), nested, off)
			}
		}
	}
}

func goFieldStruct(x ast.Expr) *ast.StructType {
	for {
		switch t := ast.Unparen(x).(type) {
		case *ast.StarExpr:
			x = t.X
		case *ast.ArrayType:
			x = t.Elt
		case *ast.MapType:
			x = t.Value
		case *ast.StructType:
			return t
		default:
			return nil
		}
	}
}

// Unwrap pointers and type arguments, keeping the qualifier of *pkg.T[K, V].
func goTypeName(x ast.Expr, resolveAliases bool) (name, qualifier string) {
	seen := map[*ast.Object]bool{}
	for {
		switch t := ast.Unparen(x).(type) {
		case *ast.StarExpr:
			x = t.X
		case *ast.IndexExpr:
			x = t.X
		case *ast.IndexListExpr:
			x = t.X
		case *ast.Ident:
			// Preserve the declared spelling when emitting symbols. A use
			// through a type alias refers to the original type's members.
			if resolveAliases && t.Obj != nil && !seen[t.Obj] {
				if d, ok := t.Obj.Decl.(*ast.TypeSpec); ok && d.Assign.IsValid() {
					seen[t.Obj] = true
					x = d.Type
					continue
				}
			}
			return t.Name, ""
		case *ast.SelectorExpr:
			if pkg, ok := t.X.(*ast.Ident); ok {
				return t.Sel.Name, pkg.Name
			}
			return "", ""
		default:
			return "", ""
		}
	}
}

// Later imports win for duplicate aliases in an edited buffer.
func (f goFile) importPath(qual string) string {
	if f.tok == nil || qual == "_" || qual == "." {
		return ""
	}
	for i := len(f.Imports) - 1; i >= 0; i-- {
		imp := f.Imports[i]
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if imp.Name != nil && imp.Name.Name == qual || imp.Name == nil && goPackageNameGuess(p) == qual {
			return p
		}
	}
	return ""
}

// Selector components and parts of longer identifiers cannot declare name.
func goMayDeclare(src []byte, name string) bool {
	for {
		before, after, ok := bytes.Cut(src, []byte(name))
		if !ok {
			return false
		}
		if (len(before) == 0 || before[len(before)-1] != '.' && !isIdentByte(before[len(before)-1])) &&
			(len(after) == 0 || after[0] != '.' && !isIdentByte(after[0])) {
			return true
		}
		src = after
	}
}

// Share the parse for lexical bindings and unsaved declarations. Most
// package selectors only need the import header.
type goSelector struct {
	file goFile
	recv *ast.Object
}

func (s *goSelector) importedPackage(src []byte, id cursorIdent) string {
	start := id.start - len(id.recv) - 1
	if bytes.HasSuffix(bytes.TrimRight(src[:start], " \t\r\n"), []byte(".")) {
		return "" // x.pkg.Name
	}
	header := parseGo(src, parser.ImportsOnly|parser.SkipObjectResolution)
	pkg := header.importPath(id.recv)
	if pkg == "" {
		return ""
	}
	end := header.tok.Offset(header.End())
	if end < start && goMayDeclare(src[end:start], id.recv) {
		s.resolve(src, id.start)
		if s.recv != nil {
			return "" // shadowed import
		}
	}
	return pkg
}

func (s *goSelector) resolve(src []byte, start int) {
	if s.file.File != nil {
		return
	}
	s.file = parseGo(src, 0)
	if s.file.tok == nil {
		return
	}
	pos := s.file.tok.Pos(start)
	var recv *ast.Object
	ast.Inspect(s.file.File, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl, ast.Stmt:
			return n.Pos() <= pos && pos < n.End()
		case *ast.SelectorExpr:
			if n.Sel.Pos() == pos {
				if x, ok := n.X.(*ast.Ident); ok {
					recv = x.Obj
				}
				return false
			}
		}
		return true
	})
	s.recv = recv
}

func (s goSelector) receiverType(src []byte, id cursorIdent) (name, pkg string) {
	if s.file.File != nil {
		return s.boundType()
	}
	// Local bindings precede the use. A package variable or a type alias
	// may be declared later, so only parse the rest if it could define one.
	line, tail, _ := bytes.Cut(src[id.start:], nlBytes)
	prefix := src[:id.start+len(line)]
	if goMayDeclare(prefix, id.recv) {
		s.resolve(prefix, id.start)
		name, pkg = s.boundType()
	}
	unresolved := name
	if s.recv == nil {
		unresolved = id.recv
	}
	if pkg == "" && unresolved != "" && goMayDeclare(tail, unresolved) {
		s = goSelector{}
		s.resolve(src, id.start)
		return s.boundType()
	}
	return name, pkg
}

func (s goSelector) boundType() (name, pkg string) {
	if s.recv == nil {
		return "", ""
	}
	var typ ast.Expr
	var values []ast.Expr
	switch d := s.recv.Decl.(type) {
	case *ast.Field:
		typ = d.Type
	case *ast.ValueSpec:
		typ, values = d.Type, d.Values
	case *ast.AssignStmt:
		values = d.Rhs
	}
	if typ == nil && len(values) == 1 {
		v := ast.Unparen(values[0])
		if addr, ok := v.(*ast.UnaryExpr); ok && addr.Op == token.AND {
			v = ast.Unparen(addr.X)
		}
		if lit, ok := v.(*ast.CompositeLit); ok {
			typ = lit.Type
		}
	}
	name, qual := goTypeName(typ, true)
	if qual == "" {
		return name, ""
	}
	if pkg = s.file.importPath(qual); pkg == "" {
		return "", ""
	}
	return name, pkg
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
