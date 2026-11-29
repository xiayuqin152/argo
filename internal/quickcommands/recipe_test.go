package quickcommands

import (
	"errors"
	"testing"
)

func TestExtractVars(t *testing.T) {
	cases := []struct {
		template string
		want     []string
	}{
		{"没有变量", nil},
		{"修 {branch} 上的问题", []string{VarBranch}},
		{"{branch}{file}{branch}", []string{VarBranch, VarFile}},
		{"{workspace} 的 {mr} 和 {selection}", []string{VarWorkspace, VarMR, VarSelection}},
		// Braces without a lowercase name are literal text, not variables.
		{"literal {BRANCH} {branch2} {}", nil},
	}
	for _, c := range cases {
		got, err := ExtractVars(c.template)
		if err != nil {
			t.Fatalf("%q: %v", c.template, err)
		}
		if len(got) != len(c.want) {
			t.Fatalf("%q: got %v want %v", c.template, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%q: got %v want %v", c.template, got, c.want)
			}
		}
	}
}

func TestExtractVarsUnknown(t *testing.T) {
	_, err := ExtractVars("看 {nope}")
	var r *RecipeError
	if !errors.As(err, &r) || r.Unknown != "nope" {
		t.Fatalf("want unknown-nope RecipeError, got %v", err)
	}
	if msg := err.Error(); msg != "未知配方变量：{nope}" {
		t.Fatalf("message: %s", msg)
	}
}

func TestRenderRecipe(t *testing.T) {
	out, missing, err := RenderRecipe("在 {workspace} 修 {branch}", map[string]string{
		VarWorkspace: "ws-1", VarBranch: "feat/x",
	})
	if err != nil || missing != nil || out != "在 ws-1 修 feat/x" {
		t.Fatalf("render: %q %v %v", out, missing, err)
	}
	// A variable appearing twice renders twice from one value.
	out, _, err = RenderRecipe("{branch} {branch}", map[string]string{VarBranch: "b"})
	if err != nil || out != "b b" {
		t.Fatalf("repeat: %q %v", out, err)
	}
}

func TestRenderRecipeMissing(t *testing.T) {
	_, _, err := RenderRecipe("看 {file} 和 {selection}", map[string]string{VarFile: "/a.go"})
	var r *RecipeError
	if !errors.As(err, &r) || len(r.Missing) != 1 || r.Missing[0] != VarSelection {
		t.Fatalf("want missing selection, got %v", err)
	}
	if !IsRecipeMissing(err) {
		t.Fatalf("IsRecipeMissing should be true for %v", err)
	}
	// Multiple missing names come back sorted and named in the message.
	_, missing, err := RenderRecipe("{mr}{file}", map[string]string{})
	if err == nil || len(missing) != 2 || missing[0] != VarFile || missing[1] != VarMR {
		t.Fatalf("sorted missing: %v %v", missing, err)
	}
	if msg := err.Error(); msg != "配方变量缺失：{file}、{mr}" {
		t.Fatalf("message: %s", msg)
	}
	// An empty value is the same as missing: no silent blank fill.
	_, _, err = RenderRecipe("{branch}", map[string]string{VarBranch: ""})
	if !IsRecipeMissing(err) {
		t.Fatalf("empty value must be missing, got %v", err)
	}
}

func TestRecipeVarsWhitelist(t *testing.T) {
	// The five documented variables are exactly the whitelist.
	want := map[string]bool{VarBranch: true, VarSelection: true, VarFile: true, VarMR: true, VarWorkspace: true}
	if len(RecipeVars) != len(want) {
		t.Fatalf("whitelist changed: %v", RecipeVars)
	}
	for name := range want {
		if _, ok := RecipeVars[name]; !ok {
			t.Fatalf("whitelist lacks %s", name)
		}
	}
}
