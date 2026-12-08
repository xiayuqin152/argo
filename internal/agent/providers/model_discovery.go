package providers

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const maxModelDiscoveryBytes = 256 << 10

// ModelDiscoveryOptions configures read-only local model candidate discovery
// for one CLI engine. No network calls or subprocesses are executed, and no
// secret values or local filesystem paths are included in the result.
type ModelDiscoveryOptions struct {
	Engine         string
	NativeHome     string
	CWD            string
	ExecutablePath string
	ProfileArgs    []string
	ProfileModels  []string
	FallbackModels []string
	Observed       string
	Selection      string
	Tiers          []ModelTier
}

// DiscoveredModel is one validated local model candidate and the non-path
// source tags where it was observed or configured.
type DiscoveredModel struct {
	ID      string   `json:"id"`
	Sources []string `json:"sources"`
}

var claudeModelEnvKeys = []string{
	"ANTHROPIC_MODEL",
	"ANTHROPIC_DEFAULT_OPUS_MODEL",
	"ANTHROPIC_DEFAULT_SONNET_MODEL",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL",
	"CLAUDE_CODE_SUBAGENT_MODEL",
}

var codexModelEnvKeys = []string{
	"CODEX_MODEL",
	"OPENAI_MODEL",
}

// DiscoverLocalModels collects static, validated model IDs for opts.Engine from
// observed/launch state, profile metadata, configured tiers, local engine
// settings/config files, and shell wrapper scripts. It performs strictly
// bounded local file reads (<= 256 KiB), never runs commands or network calls,
// never reads secret keys, and never returns local filesystem paths.
func DiscoverLocalModels(opts ModelDiscoveryOptions) []DiscoveredModel {
	if opts.Engine != "claude" && opts.Engine != "codex" {
		return []DiscoveredModel{}
	}
	out := []DiscoveredModel{}
	index := map[string]int{}
	add := func(raw, source string) {
		id, ok := validDiscoveredModel(raw)
		if !ok {
			return
		}
		if i, seen := index[id]; seen {
			if !slices.Contains(out[i].Sources, source) {
				out[i].Sources = append(out[i].Sources, source)
			}
			return
		}
		index[id] = len(out)
		out = append(out, DiscoveredModel{ID: id, Sources: []string{source}})
	}

	add(opts.Observed, "observed")
	add(opts.Selection, "launch")

	if _, pinned := splitModelArgs(opts.ProfileArgs, opts.Engine); pinned != "" {
		add(pinned, "profile")
	}
	for _, m := range opts.ProfileModels {
		add(m, "profile")
	}
	for _, m := range opts.FallbackModels {
		add(m, "profile")
	}
	for _, t := range opts.Tiers {
		add(t.Model, "tier")
	}

	switch opts.Engine {
	case "claude":
		readFiles := map[string]bool{}
		readClaude := func(path, source string) {
			if path == "" {
				return
			}
			clean := filepath.Clean(path)
			if readFiles[clean] {
				return
			}
			readFiles[clean] = true
			for _, id := range claudeSettingsModels(clean) {
				add(id, source)
			}
		}
		if opts.NativeHome != "" {
			readClaude(filepath.Join(opts.NativeHome, "settings.json"), "settings")
			readClaude(filepath.Join(opts.NativeHome, "settings.local.json"), "settings")
		}
		if opts.CWD != "" {
			readClaude(filepath.Join(opts.CWD, ".claude", "settings.json"), "project_settings")
			readClaude(filepath.Join(opts.CWD, ".claude", "settings.local.json"), "project_settings")
		}
	case "codex":
		readFiles := map[string]bool{}
		readCodex := func(path string) {
			if path == "" {
				return
			}
			clean := filepath.Clean(path)
			if readFiles[clean] {
				return
			}
			readFiles[clean] = true
			for _, id := range codexConfigModels(clean) {
				add(id, "codex_config")
			}
		}
		if opts.NativeHome != "" {
			readCodex(filepath.Join(opts.NativeHome, "config.toml"))
		}
		if opts.CWD != "" {
			readCodex(filepath.Join(opts.CWD, ".codex", "config.toml"))
		}
	}

	if opts.ExecutablePath != "" {
		for _, id := range wrapperStaticModels(opts.ExecutablePath, opts.Engine) {
			add(id, "wrapper")
		}
	}

	return out
}

func validDiscoveredModel(raw string) (string, bool) {
	id := strings.TrimSpace(raw)
	if id == "" || id == "<synthetic>" || validTaskModel(id) != nil {
		return "", false
	}
	// Reject unexpanded shell syntax, quotes, or local filesystem path forms.
	if strings.ContainsAny(id, "$`\"';\\") {
		return "", false
	}
	if strings.HasPrefix(id, "/") || strings.HasPrefix(id, "./") || strings.HasPrefix(id, "../") || strings.HasPrefix(id, "~/") {
		return "", false
	}
	lower := strings.ToLower(id)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return "", false
	}
	return id, true
}

func readBoundedLocalFile(path string, limit int64) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, false
	}
	return b, true
}

func claudeSettingsModels(path string) []string {
	b, ok := readBoundedLocalFile(path, maxModelDiscoveryBytes)
	if !ok {
		return nil
	}
	var doc struct {
		Model           string          `json:"model"`
		AvailableModels json.RawMessage `json:"availableModels"`
		Env             map[string]any  `json:"env"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return nil
	}
	var out []string
	if doc.Model != "" {
		out = append(out, doc.Model)
	}
	if raw := bytes.TrimSpace(doc.AvailableModels); len(raw) > 0 && raw[0] == '[' {
		var list []any
		if json.Unmarshal(raw, &list) == nil {
			for _, elem := range list {
				switch v := elem.(type) {
				case string:
					out = append(out, v)
				case map[string]any:
					if id := firstNonEmpty(str(v["id"]), str(v["model"])); id != "" {
						out = append(out, id)
					}
				}
			}
		}
	}
	if doc.Env != nil {
		for _, k := range claudeModelEnvKeys {
			if s, ok := doc.Env[k].(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func codexConfigModels(path string) []string {
	b, ok := readBoundedLocalFile(path, maxModelDiscoveryBytes)
	if !ok {
		return nil
	}
	return parseCodexConfigModels(b)
}

// parseCodexConfigModels statically extracts top-level `model = "..."` and
// `[profiles.*]` `model = "..."` string values from Codex's config.toml,
// ignoring comments and all unrelated sections/keys.
func parseCodexConfigModels(data []byte) []string {
	var out []string
	section := ""
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if strings.HasPrefix(line, "[[") {
				// Array-of-tables: neither top-level nor a [profiles.<name>] table.
				section = "[]"
				continue
			}
			if header, ok := parseTOMLTableHeader(line); ok {
				section = header
			}
			continue
		}
		if section != "" && !isCodexProfileSection(section) {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "model" {
			continue
		}
		if s, ok := parseTOMLStringValue(strings.TrimSpace(val)); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseTOMLTableHeader(line string) (string, bool) {
	// Walk past the opening '[' until the matching ']' outside quotes.
	var quote byte
	escaped := false
	for i := 1; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if quote == '"' && escaped {
				escaped = false
				continue
			}
			if quote == '"' && c == '\\' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case ']':
			rest := strings.TrimSpace(line[i+1:])
			if rest != "" && !strings.HasPrefix(rest, "#") {
				return "", false
			}
			return strings.TrimSpace(line[1:i]), true
		case '#':
			return "", false
		}
	}
	return "", false
}

// isCodexProfileSection matches `[profiles.<name>]` (single sub-table under
// `profiles`) and rejects deeper sub-tables like `[profiles.fast.mcp_servers]`.
func isCodexProfileSection(section string) bool {
	rest, ok := strings.CutPrefix(section, "profiles.")
	if !ok {
		return false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return false
	}
	// Quoted single profile key: profiles."my.profile" or profiles.'my.profile'
	if rest[0] == '"' || rest[0] == '\'' {
		q := rest[0]
		escaped := false
		for i := 1; i < len(rest); i++ {
			if q == '"' && escaped {
				escaped = false
				continue
			}
			if q == '"' && rest[i] == '\\' {
				escaped = true
				continue
			}
			if rest[i] == q {
				return i == len(rest)-1 && i > 1
			}
		}
		return false
	}
	return !strings.ContainsAny(rest, ". \t")
}

// parseTOMLStringValue decodes a single-line TOML basic ("...") or literal
// ('...') string value, ignoring any trailing # comment.
func parseTOMLStringValue(val string) (string, bool) {
	if len(val) < 2 {
		return "", false
	}
	// Reject multiline triple-quoted strings.
	if strings.HasPrefix(val, `"""`) || strings.HasPrefix(val, `'''`) {
		return "", false
	}
	switch val[0] {
	case '\'':
		end := strings.IndexByte(val[1:], '\'')
		if end < 0 {
			return "", false
		}
		rest := strings.TrimSpace(val[end+2:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", false
		}
		return val[1 : end+1], true
	case '"':
		var b strings.Builder
		escaped := false
		for i := 1; i < len(val); i++ {
			c := val[i]
			if escaped {
				switch c {
				case '"', '\\':
					b.WriteByte(c)
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				case 'r':
					b.WriteByte('\r')
				default:
					b.WriteByte(c)
				}
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				rest := strings.TrimSpace(val[i+1:])
				if rest != "" && !strings.HasPrefix(rest, "#") {
					return "", false
				}
				return b.String(), true
			}
			b.WriteByte(c)
		}
		return "", false
	}
	return "", false
}

func isAllowlistedModelEnv(engine, name string) bool {
	switch engine {
	case "claude":
		return slices.Contains(claudeModelEnvKeys, name)
	case "codex":
		return slices.Contains(codexModelEnvKeys, name)
	}
	return false
}

func wrapperStaticModels(path, engine string) []string {
	var hdr [shebangHeaderMax]byte
	shebang, body, isScript, keep := readScriptCandidate(path, -1, &hdr, shellOrNodeShebang)
	if !isScript || !keep || nodeShebang(shebang) {
		return nil
	}
	text := body
	if i := bytes.IndexByte(body, '\n'); i >= 0 {
		text = body[i+1:]
	}
	vars := newScriptVars()
	var out []string
	recordEnvAssign := func(t string) {
		name, raw, ok := strings.Cut(t, "=")
		if !ok || !isAllowlistedModelEnv(engine, name) {
			return
		}
		if v, expanded := vars.expand(raw); expanded && v != "" {
			out = append(out, v)
		}
	}
	for _, line := range shellLines(string(text)) {
		// Record allowlisted model env assignments per line before vars.assign
		// collapses conflicting branches (e.g. if/case) to unknown.
		toks := shellTokens(line)
		assignToks := toks
		if len(assignToks) > 0 {
			switch assignToks[0] {
			case "export", "readonly", "declare", "typeset", "local":
				assignToks = assignToks[1:]
				for len(assignToks) > 0 && strings.HasPrefix(assignToks[0], "-") {
					assignToks = assignToks[1:]
				}
			}
		}
		if len(assignToks) > 0 && allAssignmentWords(assignToks) {
			for _, t := range assignToks {
				recordEnvAssign(t)
			}
		}
		vars.assign(line)
		for _, inv := range lineCommands(line) {
			for _, envAssign := range inv.env {
				recordEnvAssign(envAssign)
			}
			if inv.word == "" || !isWrapperModelCommand(inv.word) {
				continue
			}
			inv = vars.invocation(inv)
			if _, name := splitModelArgs(inv.args, engine); name != "" {
				out = append(out, name)
			}
		}
	}
	names := make([]string, 0, len(vars.vals))
	for name := range vars.vals {
		if isAllowlistedModelEnv(engine, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		out = append(out, vars.vals[name])
	}
	return out
}

func allAssignmentWords(toks []string) bool {
	for _, t := range toks {
		if !assignmentWord(t) {
			return false
		}
	}
	return true
}

func isWrapperModelCommand(word string) bool {
	switch filepath.Base(word) {
	case "", "echo", "printf", "export", "unset", "set", "shift", "cd", "return", "exit",
		"true", "false", "test", "[", "[[", "grep", "egrep", "fgrep", "rg", "sed", "awk",
		"cat", "head", "tail", "ls", "mkdir", "rm", "cp", "mv", "ln", "chmod", "chown", "sleep",
		"curl", "wget", "python", "python3", "perl", "ruby", "git", "install", "uname", "sysctl",
		"jq", "find", "xargs", "date", "mktemp", "stat", "touch", "dirname", "basename",
		"readlink", "realpath", "tar", "gzip", "unzip", "ssh", "scp", "rsync", "timeout", "nc",
		"ps", "pgrep", "pkill", "kill", "id", "whoami", "tee", "tr", "cut", "sort", "uniq",
		"wc", "which", "command", "env":
		return false
	}
	return true
}
