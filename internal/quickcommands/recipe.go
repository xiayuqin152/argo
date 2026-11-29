package quickcommands

import (
	"errors"
	"regexp"
	"sort"
	"strings"
)

// Recipe variables are rendered at launch time; a missing value is an
// explicit error, never a silent empty fill.
const (
	VarBranch    = "branch"
	VarSelection = "selection"
	VarFile      = "file"
	VarMR        = "mr"
	VarWorkspace = "workspace"
)

// RecipeVars is the whitelist a template may reference. Saving a template
// with an unknown name fails, so a typo cannot survive until launch.
var RecipeVars = map[string]string{
	VarBranch:    "当前仓库分支",
	VarSelection: "终端选中的文本",
	VarFile:      "编辑器当前文件",
	VarMR:        "当前仓库的 MR 链接",
	VarWorkspace: "工作区名称",
}

var recipeToken = regexp.MustCompile(`\{([a-z]+)\}`)

// ExtractVars returns the distinct variable names the template references,
// in first-use order. An unknown name is a save-time error.
func ExtractVars(template string) ([]string, error) {
	var seen []string
	for _, m := range recipeToken.FindAllStringSubmatch(template, -1) {
		name := m[1]
		if _, ok := RecipeVars[name]; !ok {
			return nil, &RecipeError{Unknown: name}
		}
		if !slicesContains(seen, name) {
			seen = append(seen, name)
		}
	}
	return seen, nil
}

// RenderRecipe fills every {var} in the template. A variable absent from
// values (or empty) makes the whole render fail with the sorted missing
// names; a half-rendered string is never returned.
func RenderRecipe(template string, values map[string]string) (string, []string, error) {
	names, err := ExtractVars(template)
	if err != nil {
		return "", nil, err
	}
	var missing []string
	for _, name := range names {
		if values[name] == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return "", missing, &RecipeError{Missing: missing}
	}
	out := recipeToken.ReplaceAllStringFunc(template, func(token string) string {
		return values[recipeToken.FindStringSubmatch(token)[1]]
	})
	return out, nil, nil
}

func slicesContains(list []string, want string) bool {
	for _, x := range list {
		if x == want {
			return true
		}
	}
	return false
}

// RecipeError is the single validation/render failure shape. Exactly one of
// Unknown (save time) or Missing (launch time) is set.
type RecipeError struct {
	Unknown string
	Missing []string
}

func (e *RecipeError) Error() string {
	if e.Unknown != "" {
		return "未知配方变量：{" + e.Unknown + "}"
	}
	names := make([]string, len(e.Missing))
	for i, n := range e.Missing {
		names[i] = "{" + n + "}"
	}
	return "配方变量缺失：" + strings.Join(names, "、")
}

// IsRecipeMissing reports whether err is a missing-variable render failure.
func IsRecipeMissing(err error) bool {
	var r *RecipeError
	return errors.As(err, &r) && len(r.Missing) > 0
}
