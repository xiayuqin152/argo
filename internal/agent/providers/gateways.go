package providers

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"loom/internal/agent/model"
)

// GatewayHosts are the model gateways the Agent CLIs are configured with
// (BG236-01), for NO_PROXY when Argo gives new terminals and Agents a proxy:
// every *_BASE_URL in envs (the environments Agents start from: loomd's own,
// the login shell's), in Claude's settings.json env and Codex's config.toml
// base_url entries — the default homes and each profile's NativeHome — and
// what each profile's wrapper script exports or puts before its command
// (BG294-01). Only what is configured; no host is assumed, and a value the
// script would have to run to know is left out.
func GatewayHosts(profiles []model.Profile, envs ...[]string) []string {
	var hosts []string
	add := func(raw string) {
		if h := urlHost(raw); h != "" && !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	for _, env := range envs {
		for _, e := range env {
			if k, v, _ := strings.Cut(e, "="); baseURLName(k) {
				add(v)
			}
		}
	}
	claudeHomes := []string{claudeHome(model.Manifest{})}
	codexHomes := []string{codexHome(model.Manifest{})}
	for _, p := range profiles {
		switch {
		case p.NativeHome != "" && p.Engine == "claude":
			claudeHomes = append(claudeHomes, p.NativeHome)
		case p.NativeHome != "" && p.Engine == "codex":
			codexHomes = append(codexHomes, p.NativeHome)
		}
		if p.Alias {
			continue
		}
		if path, err := Executable(p); err == nil {
			for _, v := range wrapperBaseURLs(path) {
				add(v)
			}
		}
	}
	for _, home := range claudeHomes {
		var settings struct {
			Env map[string]any `json:"env"`
		}
		if b, err := os.ReadFile(filepath.Join(home, "settings.json")); err == nil && json.Unmarshal(b, &settings) == nil {
			names := make([]string, 0, len(settings.Env))
			for k := range settings.Env {
				names = append(names, k)
			}
			slices.Sort(names)
			for _, k := range names {
				if s, ok := settings.Env[k].(string); ok && baseURLName(k) {
					add(s)
				}
			}
		}
	}
	for _, home := range codexHomes {
		if b, err := os.ReadFile(filepath.Join(home, "config.toml")); err == nil {
			for _, m := range codexBaseURL.FindAllSubmatch(b, -1) {
				add(string(m[1]))
			}
		}
	}
	return hosts
}

func baseURLName(name string) bool { return strings.HasSuffix(strings.ToUpper(name), "_BASE_URL") }

// wrapperBaseURLs are the *_BASE_URL values a shell wrapper
// exports or sets before a command, read the way wrapper detection reads it
// (scriptVars): a value needing the shell is unknown and left out. path may
// be a symlink; the file it names is read.
func wrapperBaseURLs(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > scriptMax {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(f, scriptMax+1))
	if err != nil || len(body) > scriptMax || !bytes.HasPrefix(body, []byte("#!")) {
		return nil
	}
	shebang, text, _ := bytes.Cut(body, []byte("\n"))
	if !shellOrNodeShebang(shebang) || nodeShebang(shebang) {
		return nil
	}
	vars := newScriptVars()
	var out []string
	for _, line := range shellLines(string(text)) {
		vars.assign(line)
		// NAME=value cmd: the value reaches cmd's environment.
		for _, t := range shellTokens(line) {
			if !assignmentWord(t) {
				break
			}
			if name, raw, _ := strings.Cut(t, "="); baseURLName(name) {
				if v, ok := vars.expand(raw); ok {
					out = append(out, v)
				}
			}
		}
	}
	names := make([]string, 0, len(vars.vals))
	for name := range vars.vals {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if baseURLName(name) {
			out = append(out, vars.vals[name])
		}
	}
	return out
}

// nodeShebang is a JavaScript launcher: its environment is set in code.
func nodeShebang(line []byte) bool {
	for _, f := range strings.Fields(strings.TrimPrefix(string(line), "#!")) {
		switch strings.TrimSuffix(strings.ToLower(filepath.Base(f)), ".exe") {
		case "node", "nodejs", "bun", "deno":
			return true
		}
	}
	return false
}

var codexBaseURL = regexp.MustCompile(`(?m)^\s*base_url\s*=\s*["']([^"']+)["']`)

// urlHost is the host of a URL, also when written without a scheme.
func urlHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
