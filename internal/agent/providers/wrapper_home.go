package providers

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/agent/model"
)

// WrapperHomeKind says how a wrapper's native transcripts are covered.
type WrapperHomeKind int

const (
	// WrapperSharedHome means the wrapper writes into the engine's default
	// home and can take part in model-based usage attribution.
	WrapperSharedHome WrapperHomeKind = iota
	// WrapperOwnHome means a script-provided directory exists and is scanned
	// under the wrapper's own name.
	WrapperOwnHome
	// WrapperUnresolvedHome means the script rewrites its home but the
	// directory cannot be proven, so its transcripts are not covered.
	WrapperUnresolvedHome
)

// WrapperUsageHome is the single script classification used by usage home
// discovery and by model-attribution writes. A binary or an unreadable script
// is treated as shared, exactly as usage discovery has always done; only
// positive script evidence can move a wrapper out of the shared home.
func WrapperUsageHome(p model.Profile) (WrapperHomeKind, string) {
	script, isScript := usageWrapperScript(p)
	if !isScript {
		return WrapperSharedHome, ""
	}
	userHome, _ := os.UserHomeDir()
	if dir, ok := usageScriptHome(script, usageHomeEnv(p.Engine), userHome, os.Getenv); ok {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return WrapperOwnHome, dir
		}
	}
	if usageRewritesHome(script, p.Engine) {
		return WrapperUnresolvedHome, ""
	}
	return WrapperSharedHome, ""
}

func usageHomeEnv(engine string) string {
	if engine == "codex" {
		return "CODEX_HOME"
	}
	return "CLAUDE_CONFIG_DIR"
}

// usageWrapperScript reads the first 256 KiB of a profile's executable when it
// is a #! script; a binary is not a wrapper Argo can read.
func usageWrapperScript(p model.Profile) ([]byte, bool) {
	path, err := Executable(p)
	if err != nil {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	head, _ := io.ReadAll(io.LimitReader(f, 256<<10))
	return head, bytes.HasPrefix(head, []byte("#!"))
}

// usageScriptHome is the value of the script's last `[export] key=value` line,
// expanding only $HOME, ${HOME}, a leading ~ (unquoted) and ${VAR:-default}
// (VAR read through getenv, as the daemon's own environment would pass it).
// Any other substitution, or a relative result, is not evidence: ok is false.
func usageScriptHome(script []byte, key, home string, getenv func(string) string) (string, bool) {
	var value string
	found, ok := false, false
	for _, raw := range strings.Split(string(script), "\n") {
		line := strings.TrimSpace(raw)
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		// A script that sets HOME no longer expands in the daemon's
		// environment. Leave it uncovered unless native_home is declared.
		if strings.HasPrefix(line, "HOME=") {
			return "", false
		}
		if !strings.HasPrefix(line, key+"=") {
			continue
		}
		found = true
		value, ok = usageExpandScriptValue(strings.TrimPrefix(line, key+"="), home, getenv)
	}
	if !found || !ok || !filepath.IsAbs(value) {
		return "", false
	}
	// Preserve symlink/.. until the home is resolved on the filesystem.
	return value, true
}

func usageExpandScriptValue(v, home string, getenv func(string) string) (string, bool) {
	quoted := false
	switch {
	case strings.HasPrefix(v, `"`):
		end := strings.IndexByte(v[1:], '"')
		if end < 0 {
			return "", false
		}
		v, quoted = v[1:1+end], true
	case strings.HasPrefix(v, "'"):
		end := strings.IndexByte(v[1:], '\'')
		if end < 0 {
			return "", false
		}
		return v[1 : 1+end], true // no expansion inside single quotes
	default:
		if i := strings.IndexAny(v, " \t;#"); i >= 0 {
			v = v[:i]
		}
	}
	if !quoted && (v == "~" || strings.HasPrefix(v, "~/")) {
		v = "${HOME}" + v[1:]
	}
	return usageExpandVars(v, home, getenv)
}

// usageExpandVars expands $HOME, ${HOME} and ${VAR:-default}; any other $ or a
// backquote fails.
func usageExpandVars(v, home string, getenv func(string) string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(v); {
		switch {
		case v[i] == '`':
			return "", false
		case strings.HasPrefix(v[i:], "${"):
			end := usageMatchingBrace(v, i+2)
			if end < 0 {
				return "", false
			}
			body := v[i+2 : end]
			name, def, hasDef := strings.Cut(body, ":-")
			switch {
			case name == "HOME" && !hasDef:
				if home == "" {
					return "", false
				}
				b.WriteString(home)
			case hasDef && usageValidName(name):
				if got := getenv(name); got != "" {
					b.WriteString(got)
				} else {
					d, ok := usageExpandVars(def, home, getenv)
					if !ok {
						return "", false
					}
					b.WriteString(d)
				}
			default:
				return "", false
			}
			i = end + 1
		case strings.HasPrefix(v[i:], "$HOME") && (i+5 == len(v) || !usageNameByte(v[i+5])):
			if home == "" {
				return "", false
			}
			b.WriteString(home)
			i += 5
		case v[i] == '$':
			return "", false
		default:
			b.WriteByte(v[i])
			i++
		}
	}
	return b.String(), true
}

func usageMatchingBrace(v string, from int) int {
	depth := 1
	for i := from; i < len(v); i++ {
		switch v[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func usageValidName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !usageNameByte(s[i]) || i == 0 && s[i] >= '0' && s[i] <= '9' {
			return false
		}
	}
	return true
}

func usageNameByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// usageRewritesHome reports whether a wrapper script mentions the engine's
// native-home environment variable or overrides HOME. This is evidence for
// the uncovered message, not a guess about where the script points.
func usageRewritesHome(head []byte, engine string) bool {
	if bytes.Contains(head, []byte(usageHomeEnv(engine))) {
		return true
	}
	return bytes.Contains(head, []byte("HOME=")) || bytes.Contains(head, []byte("export HOME"))
}
