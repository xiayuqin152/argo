package clienv

import (
	"fmt"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2/unstable"
)

// locateTOML is locate for a TOML document: the byte range of the basic,
// literal or multi-line string that is the value of path, wherever the file
// writes it — an inline table (set = { PATH = "…" }), a [shell_environment_policy.set]
// table, or a dotted key. It does not validate the document (the caller
// decodes it first): TOML forbids a key twice, so there is one literal.
func locateTOML(data []byte, path ...string) (start, end int, value string, err error) {
	var p unstable.Parser
	p.Reset(data)
	var table []string
	found := false
	var visit func(kv *unstable.Node, prefix []string)
	visit = func(kv *unstable.Node, prefix []string) {
		key := slices.Clone(prefix)
		for it := kv.Key(); it.Next(); {
			key = append(key, string(it.Node().Data))
		}
		switch v := kv.Value(); {
		case v.Kind == unstable.InlineTable:
			for c := v.Child(); c != nil; c = c.Next() {
				visit(c, key)
			}
		case v.Kind == unstable.String && slices.Equal(key, path):
			start, end, value, found = int(v.Raw.Offset), int(v.Raw.Offset+v.Raw.Length), string(v.Data), true
		}
	}
	for p.NextExpression() {
		e := p.Expression()
		switch e.Kind {
		case unstable.Table:
			table = table[:0]
			for it := e.Key(); it.Next(); {
				table = append(table, string(it.Node().Data))
			}
		case unstable.ArrayTable:
			// Keys of an array element are not the table named by path.
			table = []string{"[[]]"}
		case unstable.KeyValue:
			visit(e, table)
		}
	}
	if err := p.Error(); err != nil {
		return 0, 0, "", refuse("不是有效的 TOML，Codex 读取时会报错退出")
	}
	if !found {
		return 0, 0, "", refuse("没有找到 %s 的字符串值", strings.Join(path, "."))
	}
	return start, end, value, nil
}

// encodeTOML is s as a TOML basic string literal.
func encodeTOML(s string) ([]byte, error) {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return []byte(b.String()), nil
}
