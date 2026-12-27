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
			name: "go anonymous fields with an unambiguous path",
			path: "config.go",
			src: "package p\ntype Config (struct {\n  Server struct { TLS *struct { Enabled bool } }\n" +
				"  Rows map[string][]struct { ID int }\n  A, B struct { Shared int }\n  _ struct { Padding int }\n})\n",
			want: []string{"2:6 struct Config []", "3:3 field Server [Config]", "3:19 field TLS [Config.Server]",
				"3:33 field Enabled [Config.Server.TLS]", "4:30 field ID [Config.Rows]", "5:6 field B [Config]"},
			not: []string{"Shared", "Padding"},
		},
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
			name: "jsx apostrophe does not hide later declarations",
			path: "panel.jsx",
			src: "class Pane {\n  render() { return <main>{name}, it's {format('short')}</main>; }\n" +
				"  cmp(x) { return a<b && x > typeof'y'; }\n  close() {}\n}\nexport const Card = () => <Pane />\n",
			want: []string{"3:3 method cmp [Pane]", "4:3 method close [Pane]", "6:14 function Card []"},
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
			name: "rust tuple variants and multiline impl targets",
			path: "lib.rs",
			src: "mod api {\n  enum Value {\n    Key(\n      String,\n      usize,\n    ),\n    Other,\n  }\n" +
				"  impl<'a> Read for &'a mut Item {\n    fn read(&mut self) {}\n  }\n" +
				"  impl<\n    const N: usize,\n  > Handler<N>\n    for crate::Collection<N> {\n    fn take(&self) {}\n  }\n}\n",
			want: []string{"3:5 enum_member Key [api::Value]", "7:5 enum_member Other [api::Value]",
				"10:8 method read [api::Item]", "16:8 method take [api::Collection]"},
			not: []string{"String", "usize", "N"},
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

func TestExtractGoFieldPathLimit(t *testing.T) {
	// Both Root and .子 take four bytes, so a prefix hits the limit exactly.
	const limit = (MaxQueryBytes - len("Root")) / len(".子")
	// Root.<tail> exceeds the limit by one byte. Keep the field itself.
	tail := strings.Repeat("T", MaxQueryBytes-len("Root"))
	for _, depth := range []int{0, 3, 512} {
		src := "package p\ntype Root struct { " + strings.Repeat("子 struct { ", depth) +
			"Value int" + strings.Repeat(" }", depth) + "; " + tail + " struct { Hidden int } }"
		syms := Extract("root.go", []byte(src))
		if got, want := len(syms), depth+4; got != want {
			t.Fatalf("depth %d: got %d symbols, want %d", depth, got, want)
		}
		if syms[depth+1].Name != "Value" || syms[depth+2].Name != tail || syms[depth+3].Name != "Hidden" {
			t.Fatalf("depth %d: lost an inner or sibling field", depth)
		}
		for _, s := range syms {
			if len(s.Container) > MaxQueryBytes {
				t.Fatalf("path too long: %q", s.Container)
			}
		}
		level := min(depth, limit)
		if s := syms[level+1]; s.Container != "Root"+strings.Repeat(".子", level) {
			t.Errorf("unexpected path within limit: %q", s.Container)
		}
		if s := syms[depth+3]; s.Container != "…."+tail {
			t.Errorf("unexpected elided path: %q", s.Container)
		}
	}
}

func TestExtractUnicodeDeclarations(t *testing.T) {
	for _, tc := range []struct{ path, src, want string }{
		{"x.py", "\ufeffclass 计算:\r\n  \"\"\"doc\r\n\"\"\"\r\n  数量: int\r\n  async def calc总数(self): pass\r\ndef e\u0301(): pass\r\nelse: skip()\n",
			"1:8 class 计算 []\n4:3 field 数量 [计算]\n5:13 method calc总数 [计算]\n6:5 function e\u0301 []\n"},
		{"x.pyi", "\ufeffdef l·l(): ...", "1:6 function l·l []\n"},
		{"x.pyw", "class App:\n    def 启动(self): pass\n", "1:7 class App []\n2:9 method 启动 [App]\n"},
		{"x.js", "\ufefffunction*𠀀查找() {}\nclass 计数器 {\n  $读\u200d取() {}\n}\n",
			"1:11 function 𠀀查找 []\n2:7 class 计数器 []\n3:3 method $读\u200d取 [计数器]\n"},
		{"x.ts", "\ufeff/*📎中*/export function calc总数<T>() {}\r\nexport const 计算: (x: number) => number = 参数 => 参数;\r\n",
			"1:25 function calc总数 []\n2:14 function 计算 []\n"},
		{"x.java", "\ufeffclass 外层 {\n  private @Id int 数量;\n  <T extends Comparable<T>> T 选择(\n    T first,\n    T last) {}\n}",
			"1:8 class 外层 []\n2:19 field 数量 [外层]\n3:31 method 选择 [外层]\n"},
		{"x.kt", "\ufeffclass 外层 {\n  data class 行(\n    @field:Id val 值: Int,\n    var f: () -> Unit = {\n      val local = 1\n    })\n}\nval List<Int>?.总数: Int get() = size\n",
			"1:8 class 外层 []\n2:14 class 行 [外层]\n3:19 property 值 [外层.行]\n4:9 property f [外层.行]\n8:16 property 总数 [List]\n"},
		{"x.rs", "\ufeff#[inline] pub fn read值() {}\nstruct 行 {\n  数目: u32,\n}\n",
			"1:19 function read值 []\n2:8 struct 行 []\n3:3 field 数目 [行]\n"},
		{"x.sh", "\ufeffread值() { :; }\n", "1:2 function read值 []\n"},
		{"x.md", "\ufeff# C#\n~~~~md\n~~~\n# example\n~~~~more\n# hidden\n~~~~~\n## 安装 ##\n",
			"1:4 heading C# []\n8:4 heading 安装 [C#]\n"},
		{"x.proto", "message Record总数 {}\n", ""},
		{"x.thrift", "struct Record总数 {}\ntypedef i64 总数ID\n", ""},
		{"bad.py", "def bad😀(): pass\nclass cut$off: pass\n\ufeffdef later(): pass\n", ""},
		{"bad.ts", "function调用()\nfunction bad😀() {}\nconst cut😀 = 1;\nclass Bad😀 {}\n", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			src := []byte(tc.src)
			if got := formatSymbols(Extract(tc.path, src)); got != tc.want {
				t.Errorf("got:\n%swant:\n%s", got, tc.want)
			}
			if string(src) != tc.src {
				t.Error("Extract modified the source")
			}
		})
	}
}

func TestExtractTypeScriptSignatures(t *testing.T) {
	src := `const open = /[(]/;
export type Entry<
  T extends { id: number },
> = T;
export interface Store<T extends () => { id: number }> {
  save<U extends Record<string, unknown>>(
    value: U,
    done: () => void,
  ): void;
  onLoad?: () => void;
}
const close = /[)]/;
class Client {
  readonly send: (id: number) => void = id => notify(id);
}
const pick =
  <T extends () => void,>(item: T): T => item;
const values = (rows || []).map(row => row.id);
const preview = (
  <Card onClick={() => pick(1)} />
);
const run = async(item) => item;
`
	checkCases(t, []symCase{{
		name: "parameters and callbacks are not declarations", path: "view.tsx", src: src,
		want: []string{"2:13 type Entry []", "6:3 method save [Store]", "10:3 property onLoad [Store]",
			"12:7 constant close []", "14:12 method send [Client]", "16:7 function pick []",
			"18:7 constant values []", "19:7 constant preview []", "22:7 function run []"},
		not: []string{"value", "done"},
	}, {
		name: "multiline generic signatures", path: "table.tsx",
		src: "const Cell = <T extends {\n  id: string;\n},>({item}: Props<T>) => <li>{item.id}</li>\n" +
			"class Store {\n  save<\n    T extends { id: number }\n  >(row: T) {\n    a < b && check()\n  }\n}\n" +
			"const Label: React.FC<{\n  text: string;\n}> = ({text}) => <p>{text}</p>\n" +
			"const ready = flag ? a : b < c\nconst next = d > (e)\n",
		want: []string{"1:7 function Cell []", "5:3 method save [Store]", "11:7 function Label []", "14:7 constant ready []", "15:7 constant next []"},
		not:  []string{"id", "row", "T", "text"},
	}})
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

	// Moving backward or into a rune must not skew the next column.
	e := newEmitter([]byte("a中😀b\nxy"))
	for _, off := range []int{1, 4, 8, 2, 9, 10, 12, 4, 8} {
		l, col := e.pos(off)
		if want := 1 + utf16Len(e.src[e.lineStarts[l-1]:off]); col != want {
			t.Errorf("pos(%d) column = %d, want %d", off, col, want)
		}
	}
}

func BenchmarkExtractGoFields(b *testing.B) {
	const fields = 8192
	var src strings.Builder
	src.WriteString("package p\ntype Row struct { /* 中😀 */ ")
	for i := range fields {
		fmt.Fprintf(&src, "Field%05d int;", i)
	}
	src.WriteString("}\n")
	content := []byte(src.String())
	b.SetBytes(int64(len(content)))
	for b.Loop() {
		if got := Extract("row.go", content); len(got) != fields+1 {
			b.Fatalf("got %d symbols, want %d", len(got), fields+1)
		}
	}
}

func TestGoPackageNameGuess(t *testing.T) {
	for in, want := range map[string]string{
		"code.example.com/acme/service-kit/utils": "utils",
		"gopkg.in/yaml.v3":                        "yaml",
		"github.com/go-redis/redis/v8":            "redis",
		"github.com/mattn/go-isatty":              "isatty",
		"github.com/foo/bar-go":                   "bar",
		"fmt":                                     "fmt",
	} {
		if got := goPackageNameGuess(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}
