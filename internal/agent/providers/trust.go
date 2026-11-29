package providers

import (
	"path/filepath"
	"strings"
)

// codexTrustArgs scopes Codex's project trust to the directory this launch
// was started in. Codex 0.163.0-alpha.5 only honours a complete `projects`
// map override; the nested `projects."<path>".trust_level` form does not
// reach its folder-access gate. The override is session-scoped, so Loom does
// not rewrite the user's config file.
func codexTrustArgs(cwd string) []string {
	paths := launchPaths(cwd)
	if len(paths) == 0 {
		return nil
	}
	var projects []string
	for _, path := range paths {
		projects = append(projects, tomlString(path)+`={trust_level="trusted"}`)
	}
	return []string{"-c", "projects={" + strings.Join(projects, ",") + "}"}
}

// launchPaths is the absolute launch directory and, when it is a symlink, its
// canonical target. Codex resolves a symlinked project through the target, so
// both spellings are included; they name the same selected directory.
func launchPaths(cwd string) []string {
	if cwd == "" {
		return nil
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return nil
	}
	abs = filepath.Clean(abs)
	out := []string{abs}
	if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
		out = append(out, filepath.Clean(real))
	}
	return out
}
