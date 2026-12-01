package index

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/extract/*.golden")

func formatSymbols(syms []Symbol) string {
	var b strings.Builder
	for _, s := range syms {
		fmt.Fprintf(&b, "%d:%d %s %s [%s]\n", s.Line, s.Column, s.Kind, s.Name, s.Container)
	}
	return b.String()
}

// TestExtractGolden runs every extractor over testdata/extract/sample.*,
// whose snippets follow the code style of the user's repositories
// (export macros, out-of-class members, multi-line signatures, thrift field
// ids, ...), including comment/string decoys that must not produce symbols.
// A ".txt" suffix hides a source file from the Go tool. Run with -update
// after an intended change and review the golden diff.
func TestExtractGolden(t *testing.T) {
	files, err := filepath.Glob("testdata/extract/sample.*")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, ".golden") {
			continue
		}
		n++
		name := strings.TrimSuffix(filepath.Base(f), ".txt")
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			got := formatSymbols(Extract(name, src))
			golden := f + ".golden"
			if *update {
				if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Errorf("symbols differ from %s:\n--- got\n%s--- want\n%s", golden, got, want)
			}
		})
	}
	if n < 13 {
		t.Fatalf("only %d samples", n)
	}
}

type symCase struct {
	name string
	path string
	src  string
	want []string // "line:col kind name [container]"; must appear in order
	not  []string // names that must not appear
}

func checkCases(t *testing.T, cases []symCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := strings.Split(strings.TrimSpace(formatSymbols(Extract(c.path, []byte(c.src)))), "\n")
			i := 0
			for _, w := range c.want {
				for i < len(got) && got[i] != w {
					i++
				}
				if i == len(got) {
					t.Fatalf("missing %q (in order) in:\n%s", w, strings.Join(got, "\n"))
				}
				i++
			}
			for _, s := range Extract(c.path, []byte(c.src)) {
				for _, bad := range c.not {
					if s.Name == bad {
						t.Errorf("unexpected symbol %q at %d:%d (%s)", bad, s.Line, s.Column, s.Kind)
					}
				}
			}
		})
	}
}

func TestExtractCPPRules(t *testing.T) {
	checkCases(t, []symCase{
		{
			name: "control keywords and calls are not functions",
			path: "x.cpp",
			src:  "int f(int a) {\n  if (a) { return g(a); }\n  while (x(1)) {}\n  switch (a) {}\n}\n",
			want: []string{"1:5 function f []"},
			not:  []string{"if", "while", "switch", "g", "x", "return"},
		},
		{
			name: "macro prefix before a definition",
			path: "x.cpp",
			src:  "DEFINE_LOGGER(FeatureDebug)\nvoid ProxyLite::ExtractFeature() {\n}\n",
			want: []string{"2:17 method ExtractFeature [ProxyLite]"},
			not:  []string{"DEFINE_LOGGER"},
		},
		{
			name: "declaration versus definition",
			path: "x.h",
			src:  "class AdCtx {\n  int init_per_request(const Req& req);\n  bool is_search_rit() { return true; }\n};\n",
			want: []string{"1:7 class AdCtx []", "2:7 declaration init_per_request [AdCtx]", "3:8 method is_search_rit [AdCtx]"},
		},
		{
			name: "qualified return type and template qualifier",
			path: "x.cpp",
			src:  "::idl::data::QueryIdentity AdCtx::get_link_query_identity(int a,\n    int b) {\n}\ntemplate <typename T>\nvoid Cache<T>::set(const T& v) {}\n",
			want: []string{"1:35 method get_link_query_identity [AdCtx]", "5:16 method set [Cache]"},
		},
		{
			name: "operators and destructor",
			path: "x.cpp",
			src:  "bool Key::operator<(const Key& o) const { return false; }\nKey::~Key() {}\nKey& Key::operator=(Key&& o) = default;\n",
			want: []string{"1:11 method operator< [Key]", "2:7 method ~Key [Key]", "3:11 declaration operator= [Key]"},
		},
		{
			name: "comments, strings and raw strings hide decoys",
			path: "x.cc",
			src:  "// class InComment {\n/* void in_block() { */\nconst char* a = \"void in_string() {\";\nauto b = R\"x(class InRaw {)x\";\nchar c = '{';\nint real() { return 0; }\n",
			want: []string{"6:5 function real []"},
			not:  []string{"InComment", "in_block", "in_string", "InRaw"},
		},
		{
			name: "only the first #if branch is kept",
			path: "x.cpp",
			src:  "#ifdef NEW\nint pick(int a) {\n#else\nint pick(int a, int b) {\n#endif\n  return a;\n}\nint after() { return 1; }\n",
			want: []string{"2:5 function pick []", "8:5 function after []"},
		},
		{
			name: "include guard is not a macro",
			path: "x.h",
			src:  "#ifndef X_H_\n#define X_H_\n#define REAL_MACRO 1\n#endif\n",
			want: []string{"3:9 macro REAL_MACRO []"},
			not:  []string{"X_H_"},
		},
		{
			name: "test macros and macro statements are skipped",
			path: "x.cpp",
			src:  "TEST_F(SuiteName, CaseName) {\n  EXPECT_TRUE(true);\n}\nDECLARE_string(afs_server_mode);\n",
			not:  []string{"TEST_F", "DECLARE_string", "EXPECT_TRUE", "SuiteName"},
		},
		{
			name: "utf16 columns after non-ASCII text",
			path: "x.cpp",
			src:  "/* 中文😀 */ int value_after_emoji = 1;\n",
			want: []string{"1:16 variable value_after_emoji []"},
		},
		{
			name: "multi-declarator variables and first-declarator bailout",
			path: "x.cpp",
			src:  "namespace a::b {\nextern \"C\" {\nstruct S { int f1, f2 = 2; };\n}\nint v1 = 1, *v2 = nullptr, v3[4];\nFoo::bar = 1, baz = 2;\nuntyped = 1, other = 2;\n}\n",
			want: []string{
				"1:11 namespace a []",
				"1:14 namespace b [a]",
				"3:8 struct S [a::b]",
				"3:16 field f1 [a::b::S]",
				"3:20 field f2 [a::b::S]",
				"5:5 variable v1 [a::b]",
				"5:14 variable v2 [a::b]",
				"5:28 variable v3 [a::b]",
			},
			not: []string{"bar", "baz", "untyped", "other"},
		},
	})
}

func TestExtractOtherRules(t *testing.T) {
	checkCases(t, []symCase{
		{
			name: "python nested functions are not indexed",
			path: "x.py",
			src:  "def outer():\n    def inner():\n        pass\n    return inner\n",
			want: []string{"1:5 function outer []"},
			not:  []string{"inner"},
		},
		{
			name: "python nested class inside def preserves container for class members",
			path: "x.py",
			src:  "def outer():\n    class Inner:\n        val: int = 1\n        def method(self):\n            local = 2\n        async def afunc(self):\n            pass\n    x == 1\n",
			want: []string{
				"1:5 function outer []",
				"3:9 field val [outer.Inner]",
				"4:13 method method [outer.Inner]",
				"6:19 method afunc [outer.Inner]",
			},
			not: []string{"Inner", "local", "x"},
		},
		{
			name: "python continuation lines",
			path: "x.py",
			src:  "x = call(\n    a=1,\n)\ndef f():\n    pass\n",
			want: []string{"1:1 variable x []", "4:5 function f []"},
			not:  []string{"a"},
		},
		{
			name: "js function bodies are hidden",
			path: "x.js",
			src:  "function outer() {\n  const inner = () => 1;\n  function nested() {}\n}\n",
			want: []string{"1:10 function outer []"},
			not:  []string{"inner", "nested"},
		},
		{
			name: "ts export const enum, generator without space, and invalid modifier rejection",
			path: "x.ts",
			src: "export const enum Color {\n  Red = 1,\n  Blue,\n}\n" +
				"declare const enum Flags { A = 1 }\n" +
				"function*gen() {}\n" +
				"export default async function*asyncGen() {}\n" +
				"default const badVar = 1;\n" +
				"export default abstract class Base {\n" +
				"  onClick = (x: number) => x;\n" +
				"  run(a: string) {}\n" +
				"  count: number;\n" +
				"}\n",
			want: []string{
				"1:19 enum Color []",
				"2:3 enum_member Red [Color]",
				"3:3 enum_member Blue [Color]",
				"5:20 enum Flags []",
				"6:10 function gen []",
				"7:31 function asyncGen []",
				"9:31 class Base []",
				"10:3 method onClick [Base]",
				"11:3 method run [Base]",
				"12:3 property count [Base]",
			},
			not: []string{"badVar"},
		},
		{
			name: "markdown fences",
			path: "x.md",
			src:  "# A\n~~~\n# not\n~~~\n## B\n",
			want: []string{"1:3 heading A []", "5:4 heading B [A]"},
			not:  []string{"not"},
		},
		{
			name: "shell hash inside words",
			path: "x.sh",
			src:  "n=${#arr[@]}\nf() {\n  :\n}\n",
			want: []string{"2:1 function f []"},
		},
		{
			name: "rust lifetimes are not char literals",
			path: "x.rs",
			src:  "fn a<'x>(s: &'x str) -> &'x str { s }\nfn b() {}\n",
			want: []string{"1:4 function a []", "2:4 function b []"},
		},
		{
			name: "go.mod module",
			path: "go.mod",
			src:  "// comment\nmodule code.example.com/acme/service-kit // trailing\n\ngo 1.21\n",
			want: []string{"2:8 module code.example.com/acme/service-kit []"},
		},
		{
			name: "unknown language",
			path: "x.bin",
			src:  "class Foo {}",
			not:  []string{"Foo"},
		},
	})
}

func TestUTF16Columns(t *testing.T) {
	line := []byte("a中😀b")
	if got := utf16Len(line); got != 5 {
		t.Fatalf("utf16Len = %d, want 5", got)
	}
	// Column 5 is "b" (a=1, 中=2, 😀=3..4).
	if off := byteOffsetOfColumn(line, 5); line[off] != 'b' {
		t.Fatalf("byteOffsetOfColumn(5) = %d", off)
	}
	if off := byteOffsetOfColumn(line, 99); off != len(line) {
		t.Fatalf("clamp: %d", off)
	}
}

func TestGoPackageNameGuess(t *testing.T) {
	for in, want := range map[string]string{
		"code.example.com/acme/service-kit/utils": "utils",
		"gopkg.in/yaml.v3":                      "yaml",
		"github.com/go-redis/redis/v8":          "redis",
		"github.com/mattn/go-isatty":            "isatty",
		"github.com/foo/bar-go":                 "bar",
		"fmt":                                   "fmt",
	} {
		if got := goPackageNameGuess(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}
