package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"loom/internal/control"
)

// FT161-01: loomd index def/symbols send the caller's name, kinds, cwd and
// --workspace, print "path:line kind container" lines, and say 「索引还在建」
// instead of an empty answer.
func TestIndexCLI(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	type params struct {
		Name  string   `json:"name"`
		Kinds []string `json:"kinds"`
		Query string   `json:"query"`
		WS    string   `json:"ws"`
		Cwd   string   `json:"cwd"`
	}
	var want params
	reply := ""
	c := control.NewServer()
	defer c.Close()
	for _, method := range []string{"index.def", "index.symbols"} {
		c.Handle(method, func(_ context.Context, req control.Request) (any, error) {
			var got params
			if err := json.Unmarshal(req.Params, &got); err != nil || !reflect.DeepEqual(got, want) {
				return nil, &control.Error{Msg: "unexpected params " + string(req.Params), Code: control.CodeFailed}
			}
			return json.RawMessage(reply), nil
		})
	}
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	match := `{"name":"Split","kind":"function","path":"/r/ledger/ledger.go","line":3,"container":""}`
	method := `{"name":"Lookup","kind":"method","path":"/r/ledger/ledger.go","line":8,"container":"Manager"}`
	for _, tc := range []struct {
		name         string
		args         []string
		want         params
		reply        string
		code         int
		stdout, errs string
	}{
		{"def", []string{"def", "Split", "--kind", "function,method"}, params{Name: "Split", Kinds: []string{"function", "method"}, Cwd: cwd},
			`{"matches":[` + match + `,` + method + `],"total":60}`, 0,
			"/r/ledger/ledger.go:3 function\n/r/ledger/ledger.go:8 method Manager\n共 60 处，只列前 2 处；用 --kind 或限定名（Pkg.Name、ns::Name）缩小\n", ""},
		{"symbols names the symbol", []string{"symbols", "--workspace", "w1", "Look"}, params{Query: "Look", WS: "w1", Cwd: cwd},
			`{"matches":[` + method + `],"total":1}`, 0, "/r/ledger/ledger.go:8 method Lookup Manager\n", ""},
		{"partial while building", []string{"def", "Split"}, params{Name: "Split", Cwd: cwd},
			`{"matches":[` + match + `],"total":1,"building":{"percent":42,"roots":["/r2"]},"errors":[{"root":"/r3","error":"boom"}]}`, 0,
			"/r/ledger/ledger.go:3 function\n", "/r3 的索引出错：boom\n索引还在建（42%）：/r2，结果可能不全\n"},
		{"nothing while building", []string{"def", "Split"}, params{Name: "Split", Cwd: cwd},
			`{"matches":[],"total":0,"building":{"percent":42,"roots":["/r1","/r2","/r3","/r4"]}}`, control.CodeFailed, "", "索引还在建（42%）：/r1、/r2、/r3 等 4 个仓库，暂时查不到 Split；稍后再查"},
		{"nothing", []string{"def", "Split", "--json"}, params{Name: "Split", Cwd: cwd},
			`{"matches":[],"total":0}`, control.CodeFailed, `{"matches":[],"total":0}` + "\n", "没有找到 Split"},
	} {
		want, reply = tc.want, tc.reply
		var out, errs bytes.Buffer
		err := indexCommand(tc.args, &out, &errs)
		if err != nil {
			errs.WriteString(err.Error())
		}
		if commandExitCode(err) != tc.code || out.String() != tc.stdout || !strings.HasPrefix(errs.String(), tc.errs) {
			t.Errorf("%s: exit %d\nstdout %q\nstderr %q", tc.name, commandExitCode(err), out.String(), errs.String())
		}
	}
}
