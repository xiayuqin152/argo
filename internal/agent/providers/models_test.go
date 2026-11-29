package providers

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

// The usage page claims exact model names for wrappers. A conflicting exact
// name or an existing matching pattern is refused under the config write lock;
// a name that merely shares the prefix remains a different model.
func TestSetModelsClaimsExactNamesAndChecksConflicts(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	t.Setenv("HOME", filepath.Join(filepath.Dir(f.dir), "home"))
	f.standardSet()
	f.script("othercc", "exec claude \"$@\"\n")
	path, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const original = `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[` +
		`{"command":"mycc","args":["--keep"]},` +
		`{"command":"gemcc","models":["ark/*"]}]}`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	DetectCLIsNow()
	t.Cleanup(DetectCLIsNow)

	const baseModel = "kiro/claude-opus-5-5"
	if err := SetModels("mycc", []string{"ark/kimi-k3.1-pro"}); !errors.Is(err, ErrModelConflict) || !strings.Contains(err.Error(), "ark/*") || !strings.Contains(err.Error(), "gemcc") {
		t.Fatalf("existing wildcard conflict = %v", err)
	}
	if err := SetModels("mycc", []string{"ark/*"}); !errors.Is(err, ErrInvalidModels) {
		t.Fatalf("new wildcard accepted: %v", err)
	}
	if err := SetModels("opencode", []string{"model-x"}); !errors.Is(err, ErrInvalidModels) {
		t.Fatalf("non-Claude/Codex CLI accepted: %v", err)
	}
	if err := SetModels("mycc", []string{" " + baseModel + " ", baseModel}); err != nil {
		t.Fatal(err)
	}
	// Exact matching does not capture another model with the same prefix.
	if err := SetModels("othercc", []string{baseModel + "-preview"}); err != nil {
		t.Fatal(err)
	}
	if err := SetModels("othercc", []string{baseModel}); !errors.Is(err, ErrModelConflict) || !strings.Contains(err.Error(), baseModel) || !strings.Contains(err.Error(), "mycc") {
		t.Fatalf("exact duplicate conflict = %v", err)
	}
	// A pattern already declared in config.json may be kept while an exact
	// name is added; the newly added name is still checked globally.
	if err := SetModels("gemcc", []string{"ark/*", "deepseek-v4.1-flash"}); err != nil {
		t.Fatal(err)
	}
	if err := SetModels("othercc", []string{baseModel + "-preview", "deepseek-v4.1-flash"}); !errors.Is(err, ErrModelConflict) {
		t.Fatalf("exact name owned by another profile accepted: %v", err)
	}

	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	byCommand := map[string]ProfileInfo{}
	for _, p := range catalog {
		byCommand[p.Command] = p
	}
	if got := byCommand["mycc"].Models; !slices.Equal(got, []string{baseModel}) {
		t.Fatalf("detected profile dropped models: %+v", byCommand["mycc"])
	}
	if got := byCommand["mycc"].Args; !slices.Equal(got, []string{"--keep"}) {
		t.Fatalf("unrelated args changed: %q", got)
	}
	if got := byCommand["gemcc"].Models; !slices.Equal(got, []string{"ark/*", "deepseek-v4.1-flash"}) {
		t.Fatalf("existing pattern not preserved: %q", got)
	}
	var raw map[string]json.RawMessage
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	var gateway struct {
		Listen string `json:"listen"`
	}
	if err := json.Unmarshal(raw["gateway"], &gateway); err != nil || gateway.Listen != "127.0.0.1:0" {
		t.Fatalf("unrelated top-level key changed: %s (%v)", raw["gateway"], err)
	}

	// Models alone keep a detected CLI's entry through hide/show; clearing the
	// field then removes the otherwise empty entry.
	if err := EditProfile("hide", "othercc", ProfileEdit{}); err != nil {
		t.Fatal(err)
	}
	if err := EditProfile("show", "othercc", ProfileEdit{}); err != nil {
		t.Fatal(err)
	}
	configured, err := configuredProfiles()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(configured, func(p model.Profile) bool { return p.Command == "othercc" })
	if i < 0 || !slices.Equal(configured[i].Models, []string{baseModel + "-preview"}) {
		t.Fatalf("hide/show dropped models: %+v", configured)
	}
	if err := SetModels("othercc", nil); err != nil {
		t.Fatal(err)
	}
	configured, err = configuredProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(configured, func(p model.Profile) bool { return p.Command == "othercc" }) {
		t.Fatalf("empty profile entry remains: %+v", configured)
	}
}
