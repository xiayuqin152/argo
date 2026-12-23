package providers

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	toml "github.com/pelletier/go-toml/v2"
	"golang.org/x/sync/singleflight"

	"loom/internal/agent/model"
	"loom/internal/paths"
	"loom/internal/redact"
)

const (
	replySuggestionDisableEnv            = "LOOM_DISABLE_REPLY_SUGGESTION"
	replySuggestionTimeout               = 10 * time.Second
	replySuggestionCacheCap              = 128
	replySuggestionCacheTTL              = 10 * time.Minute
	replySuggestionMaxResponseBytes      = 128 << 10
	replySuggestionMaxSettingsBytes      = 256 << 10
	replySuggestionModelsTimeout         = 1500 * time.Millisecond
	replySuggestionModelsCacheTTL        = 30 * time.Minute
	replySuggestionMaxModelsBytes        = 256 << 10
	replySuggestionGatewayCap            = 64
	replySuggestionMaxTokens             = 96
	replySuggestionTemperature           = 0.2
	replySuggestionMaxTurns              = 4
	replySuggestionAssistantHead         = 400
	replySuggestionAssistantTail         = 1200
	replySuggestionUserHead              = 600
	replySuggestionUserTail              = 400
	replySuggestionMinRunes              = 2
	replySuggestionMaxRunes              = 80
	defaultAnthropicSuggestionModel      = "claude-haiku-4-5"
	defaultOpenAISuggestionModel         = "gpt-4o-mini"
	officialAnthropicMessagesBaseURL     = "https://api.anthropic.com"
	officialAnthropicMessagesEndpointURL = "https://api.anthropic.com/v1/messages"
	officialOpenAIBaseURL                = "https://api.openai.com/v1"
	officialOpenAIChatEndpointURL        = "https://api.openai.com/v1/chat/completions"
)

const replySuggestionSystemPrompt = `Predict one concise next message the user is most likely to type to the coding assistant after the final assistant reply.
Rules:
- Reply ONLY with the user's message text, matching the language of the conversation (Chinese or English).
- Maximum 80 characters, single line, plain text only (no quotes, no backticks, no markdown, no labels like "Suggestion:" or "User:").
- Write strictly in the user's voice (never the assistant's voice like "Let me..." or "我来...").
- Predict a concrete, natural engineering follow-up both when the assistant asked a question / offered choices AND when the assistant just finished implementing, debugging, analyzing, or reporting results (for example: running tests, committing or pushing changes, verifying an edge case, checking logs/metrics, or inspecting the next item grounded in the conversation context).
- Output exactly NONE ONLY when the conversation is pure small-talk or a farewell with no plausible follow-up action.
- Never suggest destructive commands (such as rm -rf, git reset --hard, git push --force, or drop table).`

// SuggestionEndpoint describes a resolved local model API endpoint used for
// Tier 2 post-turn reply prediction.
type SuggestionEndpoint struct {
	Kind      string // "anthropic" or "openai"
	URL       string // full messages / chat completions endpoint URL
	Model     string
	APIKey    string // Anthropic x-api-key or OpenAI Authorization: Bearer key
	AuthToken string // Anthropic Authorization: Bearer token (from ANTHROPIC_AUTH_TOKEN)
}

// SuggestionTurn is one user or assistant message extracted from a native transcript.
type SuggestionTurn struct {
	Role string // "user" or "assistant"
	Text string
}

// SuggestionRequest is the input to Predictor.Suggest.
type SuggestionRequest struct {
	CacheKey         string
	Engine           string
	ProfileName      string
	NativeHome       string
	SettingsFile     string
	Turns            []SuggestionTurn
	OverrideEndpoint *SuggestionEndpoint
}

// ReplySuggestionDisabled reports whether Tier 2 model-based reply suggestions
// are disabled via LOOM_DISABLE_REPLY_SUGGESTION=1.
func ReplySuggestionDisabled() bool {
	return os.Getenv(replySuggestionDisableEnv) == "1"
}

// UnmanagedClaudeSettingsFile finds the active/foreground Claude CLI process
// among procs and extracts its last --settings <file> or --settings=<file>
// path before "--". Inline JSON arguments (starting with "{") and non-file
// values are ignored. Relative paths are resolved against the process's CWD
// (falling back to fallbackCWD).
func UnmanagedClaudeSettingsFile(procs []ForegroundProcess, fallbackCWD string) string {
	if len(procs) == 0 {
		return ""
	}
	classify := NewProcessClassifier()
	byPID := make(map[int]int, len(procs))
	for i, p := range procs {
		if p.PID > 0 {
			byPID[p.PID] = i
		}
	}
	depthOf := func(idx int) int {
		depth := 0
		cur := procs[idx].PPID
		seen := map[int]bool{procs[idx].PID: true}
		for cur > 0 && depth < len(procs) {
			if seen[cur] {
				break
			}
			parentIdx, ok := byPID[cur]
			if !ok {
				break
			}
			seen[cur] = true
			depth++
			cur = procs[parentIdx].PPID
		}
		return depth
	}

	type candidate struct {
		idx   int
		depth int
	}
	var cands []candidate
	for i, p := range procs {
		if eng, _ := classify.Engine(p); eng == "claude" {
			cands = append(cands, candidate{idx: i, depth: depthOf(i)})
		}
	}
	if len(cands) == 0 {
		return ""
	}
	// Prefer deeper child processes (e.g. claude invoked by a wrapper) over parent wrappers.
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].depth != cands[j].depth {
			return cands[i].depth > cands[j].depth
		}
		return cands[i].idx > cands[j].idx
	})

	userHome, _ := os.UserHomeDir()
	for _, c := range cands {
		p := procs[c.idx]
		raw, found := lastClaudeSettingsArg(InvocationArgs(p.Argv))
		if !found {
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			return ""
		}
		cwd := strings.TrimSpace(p.CWD)
		if cwd == "" && !filepath.IsAbs(trimmed) && !strings.HasPrefix(trimmed, "~") && p.PID > 0 && p.Start != "" {
			cwd = ProcessCWDForStart(p.PID, p.Start)
		}
		if cwd == "" {
			cwd = strings.TrimSpace(fallbackCWD)
		}
		if resolved, ok := resolveSettingsPath(trimmed, cwd, userHome); ok {
			return resolved
		}
		return ""
	}
	return ""
}

func lastClaudeSettingsArg(args []string) (string, bool) {
	var last string
	found := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "--settings" {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				last = args[i]
				found = true
			}
			continue
		}
		if val, ok := strings.CutPrefix(a, "--settings="); ok {
			last = val
			found = true
		}
	}
	return last, found
}

// ResolveSuggestionEndpoint inspects ONLY the user's already-configured local
// CLI settings, profile wrapper environment, and process environment to find an
// Anthropic Messages or OpenAI-compatible Chat Completions endpoint. When the
// requested engine has no usable API-key endpoint (for example, an OAuth-only
// Codex login), it falls back to the host's configured endpoint for the other
// engine. Returns ok=false cleanly when nothing is configured.
func ResolveSuggestionEndpoint(engine, profileName, nativeHome string) (SuggestionEndpoint, bool) {
	return ResolveSuggestionEndpointForRequest(SuggestionRequest{
		Engine:      engine,
		ProfileName: profileName,
		NativeHome:  nativeHome,
	})
}

// ResolveSuggestionEndpointForRequest is ResolveSuggestionEndpoint using the
// full SuggestionRequest context, including a live Claude CLI --settings file.
func ResolveSuggestionEndpointForRequest(req SuggestionRequest) (SuggestionEndpoint, bool) {
	if ReplySuggestionDisabled() {
		return SuggestionEndpoint{}, false
	}
	switch strings.ToLower(strings.TrimSpace(req.Engine)) {
	case "codex":
		if ep, ok := resolveOpenAISuggestionEndpoint(req.ProfileName, req.NativeHome); ok {
			return ep, true
		}
		return resolveAnthropicSuggestionEndpoint("", "", "")
	case "claude", "":
		if ep, ok := resolveAnthropicSuggestionEndpoint(req.ProfileName, req.NativeHome, req.SettingsFile); ok {
			return ep, true
		}
		return resolveOpenAISuggestionEndpoint("", "")
	default:
		return SuggestionEndpoint{}, false
	}
}

func findSuggestionProfile(engine, profileName string) (model.Profile, bool) {
	profileName = strings.TrimSpace(profileName)
	if profileName == "" {
		return model.Profile{}, false
	}
	profiles, err := SnapshotProfiles()
	if err != nil || len(profiles) == 0 {
		return model.Profile{}, false
	}
	var fallback *model.Profile
	for i := range profiles {
		p := &profiles[i]
		if engine != "" && p.Engine != "" && p.Engine != engine {
			continue
		}
		if p.Name == profileName || ProfileID(*p) == profileName {
			return *p, true
		}
		if p.Command == profileName && fallback == nil {
			fallback = p
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return model.Profile{}, false
}

type wrapperEnv struct {
	vals                   map[string]string
	unknown                map[string]bool
	codexRoutingArgs       bool
	claudeSettingsOverride bool
}

func (w wrapperEnv) get(k string) string {
	if w.vals == nil {
		return ""
	}
	return w.vals[k]
}

func (w wrapperEnv) isUnknown(k string) bool {
	return w.unknown[k]
}

func isSuggestionRoutingEnvKey(name string) bool {
	switch name {
	case "ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "CODEX_HOME", "CLAUDE_CONFIG_DIR":
		return true
	}
	return false
}

func isShellBinary(base string) bool {
	switch base {
	case "sh", "bash", "dash", "zsh", "ksh":
		return true
	}
	return false
}

func isNonPackageScript(target string) bool {
	if _, found := agentPackageSpec(target); found {
		return false
	}
	if real, err := filepath.EvalSymlinks(target); err == nil {
		if _, found := agentPackageSpec(real); found {
			return false
		}
	}
	f, err := os.Open(target)
	if err != nil {
		return false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return false
	}
	var sig [2]byte
	n, err := io.ReadFull(f, sig[:])
	return err == nil && n == 2 && sig[0] == '#' && sig[1] == '!'
}

// scanParamAssignExpansions finds POSIX parameter-assign expansions
// (${VAR:=...} / ${VAR=...}) outside single quotes, escapes, and comments and
// reports each assigned variable name.
func scanParamAssignExpansions(line string, onAssign func(string)) {
	inSingle := false
	inDouble := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if c == '\\' {
			if i+1 < len(line) && (!inDouble || line[i+1] == '$' || line[i+1] == '"' || line[i+1] == '\\' || line[i+1] == '`') {
				i++
			}
			continue
		}
		if !inDouble {
			if c == '\'' {
				inSingle = true
				continue
			}
			if c == '"' {
				inDouble = true
				continue
			}
			if c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t' || line[i-1] == ';' || line[i-1] == '(' || line[i-1] == '&' || line[i-1] == '|') {
				break
			}
		} else if c == '"' {
			inDouble = false
			continue
		}
		if c == '$' && i+1 < len(line) && line[i+1] == '{' {
			start := i + 2
			k := start
			for k < len(line) && (line[k] == '_' || line[k] >= 'a' && line[k] <= 'z' || line[k] >= 'A' && line[k] <= 'Z' || k > start && line[k] >= '0' && line[k] <= '9') {
				k++
			}
			if k > start {
				if (k < len(line) && line[k] == '=') || (k+1 < len(line) && line[k] == ':' && line[k+1] == '=') {
					onAssign(line[start:k])
				}
			}
		}
	}
}

func codexConfigKeyTouchesRouting(val string) bool {
	key, _, hasEq := strings.Cut(strings.TrimSpace(val), "=")
	if !hasEq {
		return true
	}
	key = strings.TrimSpace(key)
	if key == "" || strings.ContainsAny(key, "$`") {
		return true
	}
	firstSeg, _, _ := strings.Cut(key, ".")
	firstSeg = strings.Trim(strings.TrimSpace(firstSeg), `"'`)
	switch strings.ToLower(firstSeg) {
	case "model_provider", "model_providers", "openai_base_url", "profile", "profiles":
		return true
	}
	return false
}

func codexArgsOverrideRouting(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "--" {
			break
		}
		switch {
		case a == "-p" || a == "--profile":
			return true
		case strings.HasPrefix(a, "--profile="):
			return true
		case strings.HasPrefix(a, "-p") && len(a) > 2:
			return true
		case a == "-c" || a == "--config":
			if i+1 >= len(args) {
				return true
			}
			i++
			if codexConfigKeyTouchesRouting(args[i]) {
				return true
			}
		case strings.HasPrefix(a, "--config="):
			if codexConfigKeyTouchesRouting(strings.TrimPrefix(a, "--config=")) {
				return true
			}
		case strings.HasPrefix(a, "-c") && len(a) > 2:
			val := strings.TrimPrefix(a[2:], "=")
			if codexConfigKeyTouchesRouting(val) {
				return true
			}
		}
	}
	return false
}

func claudeArgsOverrideSettings(args []string) bool {
	for _, raw := range args {
		a := strings.TrimSpace(raw)
		if a == "--" {
			break
		}
		if a == "--settings" || strings.HasPrefix(a, "--settings=") {
			return true
		}
	}
	return false
}

func peelFlaggedLaunchers(toks []string, start int, replaces bool, leadingAssign []string, markUnknown func(string), markAllRouting func()) (invocation, int, bool) {
	j := start
	flaggedOrOpaque := false
	chainAssigns := append([]string(nil), leadingAssign...)
	markChainAssigns := func() {
		for _, name := range chainAssigns {
			markUnknown(name)
		}
		chainAssigns = nil
	}

	for j < len(toks) && !isSeparator(toks[j]) {
		tok := toks[j]
		if tok == "" {
			j++
			continue
		}
		if isRedirect(tok) {
			j++
			if j < len(toks) && !isSeparator(toks[j]) {
				j++
			}
			continue
		}
		if assignmentWord(tok) {
			name, _, _ := strings.Cut(tok, "=")
			if flaggedOrOpaque {
				markUnknown(name)
			} else {
				chainAssigns = append(chainAssigns, name)
			}
			j++
			continue
		}
		if launcherWord(tok) {
			base := filepath.Base(tok)
			j++
			switch base {
			case "env":
				envClearsOrOpaque := false
				for j < len(toks) && !isSeparator(toks[j]) && strings.HasPrefix(toks[j], "-") {
					flag := toks[j]
					j++
					flaggedOrOpaque = true
					if flag == "--" {
						break
					}
					if flag == "-" || flag == "-i" || flag == "--ignore-environment" {
						envClearsOrOpaque = true
						continue
					}
					if flag == "-S" || flag == "--split-string" {
						envClearsOrOpaque = true
						if j < len(toks) && !isSeparator(toks[j]) {
							j++
						}
						continue
					}
					if strings.HasPrefix(flag, "--split-string=") {
						envClearsOrOpaque = true
						continue
					}
					if flag == "-u" || flag == "--unset" {
						if j < len(toks) && !isSeparator(toks[j]) {
							markUnknown(toks[j])
							j++
						}
						continue
					}
					if name, ok := strings.CutPrefix(flag, "--unset="); ok {
						markUnknown(name)
						continue
					}
					if flag == "-C" || flag == "--chdir" || flag == "-a" || flag == "--argv0" || flag == "-P" {
						if j < len(toks) && !isSeparator(toks[j]) {
							j++
						}
						continue
					}
					if !strings.HasPrefix(flag, "--") && len(flag) > 1 {
						for k := 1; k < len(flag); k++ {
							switch flag[k] {
							case 'i':
								envClearsOrOpaque = true
							case 'u':
								if k+1 < len(flag) {
									markUnknown(flag[k+1:])
								} else if j < len(toks) && !isSeparator(toks[j]) {
									markUnknown(toks[j])
									j++
								}
								k = len(flag)
							case 'S':
								envClearsOrOpaque = true
								if k+1 == len(flag) && j < len(toks) && !isSeparator(toks[j]) {
									j++
								}
								k = len(flag)
							case 'C', 'a', 'P':
								if k+1 == len(flag) && j < len(toks) && !isSeparator(toks[j]) {
									j++
								}
								k = len(flag)
							}
						}
					}
				}
				if flaggedOrOpaque {
					markChainAssigns()
				}
				if envClearsOrOpaque {
					markAllRouting()
				}
				continue
			case "exec", "\"exec\"":
				replaces = true
				for j < len(toks) && !isSeparator(toks[j]) && strings.HasPrefix(toks[j], "-") {
					flag := toks[j]
					j++
					flaggedOrOpaque = true
					markAllRouting()
					if flag == "--" {
						break
					}
					if flag == "-a" {
						if j < len(toks) && !isSeparator(toks[j]) {
							j++
						}
						continue
					}
					if !strings.HasPrefix(flag, "--") && len(flag) > 1 {
						for k := 1; k < len(flag); k++ {
							if flag[k] == 'a' {
								if k+1 == len(flag) && j < len(toks) && !isSeparator(toks[j]) {
									j++
								}
								break
							}
						}
					}
				}
				if flaggedOrOpaque {
					markChainAssigns()
				}
				continue
			case "command":
				queryOnly := false
				for j < len(toks) && !isSeparator(toks[j]) && strings.HasPrefix(toks[j], "-") {
					flag := toks[j]
					j++
					flaggedOrOpaque = true
					if flag == "--" {
						break
					}
					if flag == "-v" || flag == "-V" {
						queryOnly = true
						continue
					}
					if !strings.HasPrefix(flag, "--") && len(flag) > 1 && strings.ContainsAny(flag[1:], "vV") {
						queryOnly = true
					}
				}
				if queryOnly {
					for j < len(toks) && !isSeparator(toks[j]) {
						j++
					}
					if j < len(toks) && isSeparator(toks[j]) {
						return invocation{}, j, true
					}
					return invocation{}, j - 1, false
				}
				if flaggedOrOpaque {
					markChainAssigns()
				}
				continue
			case "time":
				for j < len(toks) && !isSeparator(toks[j]) && strings.HasPrefix(toks[j], "-") {
					flag := toks[j]
					j++
					flaggedOrOpaque = true
					if flag == "--" {
						break
					}
					if flag == "-f" || flag == "--format" || flag == "-o" || flag == "--output" {
						if j < len(toks) && !isSeparator(toks[j]) {
							j++
						}
						continue
					}
					if !strings.HasPrefix(flag, "--") && len(flag) > 1 {
						for k := 1; k < len(flag); k++ {
							if flag[k] == 'f' || flag[k] == 'o' {
								if k+1 == len(flag) && j < len(toks) && !isSeparator(toks[j]) {
									j++
								}
								break
							}
						}
					}
				}
				if flaggedOrOpaque {
					markChainAssigns()
				}
				continue
			case "sudo", "doas":
				flaggedOrOpaque = true
				markChainAssigns()
				markAllRouting()
				for j < len(toks) && !isSeparator(toks[j]) && strings.HasPrefix(toks[j], "-") {
					flag := toks[j]
					j++
					if flag == "--" {
						break
					}
					switch flag {
					case "-u", "--user", "-g", "--group", "-C", "--close-from", "-h", "--host",
						"-p", "--prompt", "-r", "--role", "-t", "--type", "-T", "--command-timeout",
						"-U", "--other-user", "-D", "--chdir", "-R", "--chroot", "-a", "--auth-type",
						"-c", "--login-class":
						if j < len(toks) && !isSeparator(toks[j]) {
							j++
						}
					default:
						if !strings.HasPrefix(flag, "--") && len(flag) > 1 {
							for k := 1; k < len(flag); k++ {
								switch flag[k] {
								case 'u', 'g', 'C', 'h', 'p', 'r', 't', 'T', 'U', 'D', 'R', 'a', 'c':
									if k+1 == len(flag) && j < len(toks) && !isSeparator(toks[j]) {
										j++
									}
									k = len(flag)
								}
							}
						}
					}
				}
				continue
			default:
				for j < len(toks) && !isSeparator(toks[j]) && strings.HasPrefix(toks[j], "-") {
					flag := toks[j]
					j++
					flaggedOrOpaque = true
					if flag == "--" {
						break
					}
				}
				if flaggedOrOpaque {
					markChainAssigns()
				}
				continue
			}
		}

		cmdIdx := j
		sepIdx := cmdIdx + 1
		for sepIdx < len(toks) && !isSeparator(toks[sepIdx]) {
			if flaggedOrOpaque && assignmentWord(toks[sepIdx]) {
				name, _, _ := strings.Cut(toks[sepIdx], "=")
				if isSuggestionRoutingEnvKey(name) {
					markUnknown(name)
				}
			}
			sepIdx++
		}
		inv := invocation{
			exec: replaces,
			word: toks[cmdIdx],
			args: toks[cmdIdx+1 : sepIdx],
		}
		return inv, sepIdx - 1, false
	}
	if j < len(toks) && isSeparator(toks[j]) {
		return invocation{}, j, true
	}
	return invocation{}, j - 1, false
}

// scanEnvWithFlags scans one shell line for launcher prefixes (`exec`, `env`,
// `command`, `sudo`, `doas`, `nohup`, `time`, `builtin`) — whether flagged or
// unflagged — that lineCommandsFromTokens cannot parse transparently. Any
// variable assigned/unset through a flagged/privileged launcher chain (and all
// routing variables when `env -i`/`-`/`-S`, flagged `exec`, `sudo`, or `doas`
// clears/alters execution) is marked unknown, and any unwrapped target command
// invocation is returned for handoff inspection.
func scanEnvWithFlags(line string, markUnknown func(string), markAllRouting func()) []invocation {
	toks := shellTokens(line)
	var unwrapped []invocation
	command := true
	replaces := false
	var leadingAssign []string
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch {
		case t == "":
			continue
		case isSeparator(t):
			leadingAssign = nil
			command = true
			replaces = false
			continue
		case strings.HasSuffix(t, ";") && len(t) > 1:
			toks[i] = strings.TrimSuffix(t, ";")
			i--
			leadingAssign = nil
			command = true
			replaces = false
			continue
		case t == "then" || t == "do" || t == "else" || t == "elif":
			leadingAssign = nil
			command = true
			replaces = false
			continue
		case t == "if" || t == "while" || t == "until" || t == "for" || t == "case" || t == "esac" || t == "fi" || t == "done":
			continue
		case isRedirect(t):
			if i+1 < len(toks) && !isSeparator(toks[i+1]) {
				i++
			}
			continue
		}
		if !command {
			continue
		}
		if assignmentWord(t) {
			name, _, _ := strings.Cut(t, "=")
			leadingAssign = append(leadingAssign, name)
			continue
		}
		if t == "!" {
			continue
		}
		if launcherWord(t) {
			inv, nextIdx, resetCmd := peelFlaggedLaunchers(toks, i, replaces, leadingAssign, markUnknown, markAllRouting)
			leadingAssign = nil
			if inv.word != "" {
				unwrapped = append(unwrapped, inv)
			}
			i = nextIdx
			command = resetCmd
			if resetCmd {
				replaces = false
			}
			continue
		}
		leadingAssign = nil
		command = false
	}
	return unwrapped
}

// wrapperEnvVars reads static environment assignments from a shell wrapper
// script using the same non-executing parser as wrapper detection. Only pure
// script variable assignments and command-prefix assignments on actual CLI
// handoff invocations are collected; conflicting, unset, external-default,
// flagged-env, chained-wrapper, opaque shell env mutators, or unexpandable
// assignments are marked unknown and excluded so values from different
// branches, helper commands, or inner wrappers can never leak across origins
// or fall back to public official defaults.
func wrapperEnvVars(path string) wrapperEnv {
	f, err := os.Open(path)
	if err != nil {
		return wrapperEnv{}
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > scriptMax {
		return wrapperEnv{}
	}
	body, err := io.ReadAll(io.LimitReader(f, scriptMax+1))
	if err != nil || len(body) > scriptMax || !bytes.HasPrefix(body, []byte("#!")) {
		return wrapperEnv{}
	}
	shebang, text, _ := bytes.Cut(body, []byte("\n"))
	if !shellOrNodeShebang(shebang) || nodeShebang(shebang) {
		return wrapperEnv{}
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		real = path
	}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	seen := map[string]bool{real: true}
	nonWrapper := map[string]bool{}

	vars := newScriptVars()
	vars.strictExternal = true
	cmdVars := newScriptVars()
	cmdEnv := map[string]string{}
	codexRoutingArgs := false
	claudeSettingsOverride := false
	markUnknown := func(name string) {
		if !shellName(name) {
			return
		}
		delete(vars.vals, name)
		delete(cmdEnv, name)
		vars.unknown[name] = true
	}
	markRoutingVarsUnknown := func() {
		markUnknown("ANTHROPIC_BASE_URL")
		markUnknown("OPENAI_BASE_URL")
		markUnknown("CODEX_HOME")
		markUnknown("CLAUDE_CONFIG_DIR")
	}
	recordCmdEnv := func(assignments []string) {
		for _, t := range assignments {
			if !assignmentWord(t) {
				continue
			}
			name, raw, _ := strings.Cut(t, "=")
			val, expanded := vars.expand(raw)
			if !expanded || vars.unknown[name] {
				delete(cmdEnv, name)
				vars.unknown[name] = true
				continue
			}
			if prev, exists := cmdEnv[name]; exists && prev != val {
				delete(cmdEnv, name)
				vars.unknown[name] = true
				continue
			}
			cmdEnv[name] = val
		}
	}
	inspectHandoff := func(inv invocation, recordEnv bool) {
		expanded := cmdVars.invocation(inv)
		if expanded.exec && isShellBinary(filepath.Base(expanded.word)) {
			markRoutingVarsUnknown()
		}
		eng, source, ok := invocationEngine(expanded, path, dirs, 0, seen, nonWrapper)
		if !ok {
			if expanded.exec {
				if strings.ContainsAny(expanded.word, "$`") {
					markRoutingVarsUnknown()
				} else if target := resolveInvocation(expanded.word, path, dirs, seen); target != "" && isNonPackageScript(target) {
					markRoutingVarsUnknown()
				}
			}
			return
		}
		if source == "chain" {
			markRoutingVarsUnknown()
		} else if source == "direct" {
			if target := resolveInvocation(expanded.word, path, dirs, seen); target != "" && isNonPackageScript(target) {
				markRoutingVarsUnknown()
			}
		}
		if eng == "codex" && codexArgsOverrideRouting(expanded.args) {
			codexRoutingArgs = true
		}
		if eng == "claude" && claudeArgsOverrideSettings(expanded.args) {
			markUnknown("ANTHROPIC_BASE_URL")
			claudeSettingsOverride = true
		}
		if recordEnv && len(inv.env) > 0 {
			recordCmdEnv(inv.env)
		}
	}

	for _, line := range shellLines(string(text)) {
		scanParamAssignExpansions(line, func(name string) {
			markUnknown(name)
			delete(cmdVars.vals, name)
			cmdVars.unknown[name] = true
			markRoutingVarsUnknown()
		})
		unwrapped := scanEnvWithFlags(line, markUnknown, markRoutingVarsUnknown)
		for _, inv := range lineCommands(line) {
			if inv.word == "" {
				vars.assignWords(inv.env)
				cmdVars.assignWords(inv.env)
				continue
			}
			if inv.exec && strings.HasPrefix(inv.word, "-") {
				markRoutingVarsUnknown()
				continue
			}
			switch inv.word {
			case "export", "readonly", "declare", "typeset", "local":
				args := inv.args
				for len(args) > 0 && strings.HasPrefix(args[0], "-") {
					args = args[1:]
				}
				for _, a := range args {
					if assignmentWord(a) {
						vars.assignWords([]string{a})
						cmdVars.assignWords([]string{a})
					}
				}
				continue
			case "unset":
				for _, a := range inv.args {
					if strings.HasPrefix(a, "-") || !shellName(a) {
						continue
					}
					markUnknown(a)
					delete(cmdVars.vals, a)
					cmdVars.unknown[a] = true
				}
				continue
			case "source", ".", "eval":
				markRoutingVarsUnknown()
				continue
			}
			inspectHandoff(inv, true)
		}
		for _, inv := range unwrapped {
			switch inv.word {
			case "export", "readonly", "declare", "typeset", "local":
				args := inv.args
				for len(args) > 0 && strings.HasPrefix(args[0], "-") {
					args = args[1:]
				}
				for _, a := range args {
					if assignmentWord(a) {
						vars.assignWords([]string{a})
						cmdVars.assignWords([]string{a})
					}
				}
				continue
			case "unset":
				for _, a := range inv.args {
					if strings.HasPrefix(a, "-") || !shellName(a) {
						continue
					}
					markUnknown(a)
					delete(cmdVars.vals, a)
					cmdVars.unknown[a] = true
				}
				continue
			case "source", ".", "eval":
				markRoutingVarsUnknown()
				continue
			}
			inspectHandoff(inv, false)
		}
	}
	if len(vars.vals) == 0 && len(cmdEnv) == 0 && len(vars.unknown) == 0 && !codexRoutingArgs && !claudeSettingsOverride {
		return wrapperEnv{}
	}
	unknown := make(map[string]bool, len(vars.unknown))
	for k, u := range vars.unknown {
		if u {
			unknown[k] = true
		}
	}
	vals := make(map[string]string, len(vars.vals)+len(cmdEnv))
	for k, v := range vars.vals {
		if unknown[k] {
			continue
		}
		if cv, inCmd := cmdEnv[k]; inCmd && cv != v {
			unknown[k] = true
			continue
		}
		vals[k] = v
	}
	for k, v := range cmdEnv {
		if unknown[k] {
			continue
		}
		if sv, inVars := vars.vals[k]; inVars && sv != v {
			unknown[k] = true
			continue
		}
		vals[k] = v
	}
	if len(vals) == 0 {
		vals = nil
	}
	if len(unknown) == 0 {
		unknown = nil
	}
	return wrapperEnv{
		vals:                   vals,
		unknown:                unknown,
		codexRoutingArgs:       codexRoutingArgs,
		claudeSettingsOverride: claudeSettingsOverride,
	}
}

func appendUniqueHome(homes []string, raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return homes
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if raw == "~" {
				raw = home
			} else {
				raw = filepath.Join(home, raw[2:])
			}
		}
	}
	if !filepath.IsAbs(raw) {
		return homes
	}
	clean := filepath.Clean(raw)
	for _, existing := range homes {
		if existing == clean {
			return homes
		}
	}
	return append(homes, clean)
}

func wrapperHomeUnresolvable(wenv wrapperEnv, key string) bool {
	if wenv.isUnknown(key) {
		return true
	}
	if wh := strings.TrimSpace(wenv.get(key)); wh != "" {
		return len(appendUniqueHome(nil, wh)) != 1
	}
	return false
}

func parseClaudeSettingsJSONForSuggestion(b []byte) (map[string]string, map[string]bool, string, bool) {
	var raw struct {
		Model string         `json:"model"`
		Env   map[string]any `json:"env"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, nil, "", false
	}
	env := make(map[string]string, len(raw.Env))
	cleared := map[string]bool{}
	for k, v := range raw.Env {
		if v == nil {
			cleared[k] = true
			continue
		}
		if s, ok := v.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				env[k] = trimmed
			} else {
				cleared[k] = true
			}
		}
	}
	return env, cleared, strings.TrimSpace(raw.Model), true
}

func readClaudeSettingsFileForSuggestion(path string) (map[string]string, map[string]bool, string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, "", false
	}
	return parseClaudeSettingsJSONForSuggestion(b)
}

func readValidatedClaudeSettingsFileForSuggestion(rawPath string) (map[string]string, map[string]bool, string, bool) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || len(trimmed) > 4096 || !utf8.ValidString(trimmed) {
		return nil, nil, "", false
	}
	if strings.IndexFunc(trimmed, unicode.IsControl) >= 0 {
		return nil, nil, "", false
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) {
		return nil, nil, "", false
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil || !filepath.IsAbs(real) {
		return nil, nil, "", false
	}
	f, err := paths.OpenRegular(real, os.O_RDONLY, 0)
	if err != nil {
		return nil, nil, "", false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > replySuggestionMaxSettingsBytes {
		return nil, nil, "", false
	}
	if !suggestionFileOwnedByCurrentUser(info) {
		return nil, nil, "", false
	}
	b, err := io.ReadAll(io.LimitReader(f, replySuggestionMaxSettingsBytes+1))
	if err != nil || len(b) > replySuggestionMaxSettingsBytes {
		return nil, nil, "", false
	}
	return parseClaudeSettingsJSONForSuggestion(b)
}

func readClaudeSettingsForSuggestion(home string) (map[string]string, string) {
	baseEnv, _, baseModel, baseOK := readClaudeSettingsFileForSuggestion(filepath.Join(home, "settings.json"))
	localEnv, localCleared, localModel, localOK := readClaudeSettingsFileForSuggestion(filepath.Join(home, "settings.local.json"))
	if !baseOK && !localOK {
		return nil, ""
	}
	merged := make(map[string]string, len(baseEnv)+len(localEnv))
	for k, v := range baseEnv {
		merged[k] = v
	}
	for k := range localCleared {
		delete(merged, k)
	}
	for k, v := range localEnv {
		merged[k] = v
	}
	modelName := baseModel
	if localModel != "" {
		modelName = localModel
	}
	if len(merged) == 0 {
		merged = nil
	}
	return merged, modelName
}

func parseNormalizedSuggestionURL(raw string) (*url.URL, string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, "", false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return nil, "", false
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	hostPort := host
	if strings.Contains(host, ":") {
		hostPort = "[" + host + "]"
	}
	if port != "" {
		hostPort += ":" + port
	}
	return u, scheme + "://" + hostPort, true
}

func hasDotPathSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func cleanSuggestionEscapedPath(u *url.URL) string {
	ep := u.EscapedPath()
	if ep == "" {
		return ""
	}
	cleaned := path.Clean("/" + ep)
	if cleaned == "/" {
		return ""
	}
	return strings.TrimRight(cleaned, "/")
}

// ValidateSuggestionBaseURL checks that raw is a valid http/https URL with a
// non-empty host, no userinfo, no fragment, and no "." or ".." path segments.
// It returns the trimmed URL and a canonical origin+path(+query) identity key
// for strict same-origin matching.
func ValidateSuggestionBaseURL(raw string) (clean, normalizedKey string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if strings.Contains(trimmed, "#") {
		return "", "", false
	}
	u, origin, valid := parseNormalizedSuggestionURL(trimmed)
	if !valid || u.Fragment != "" || u.RawFragment != "" {
		return "", "", false
	}
	if hasDotPathSegment(u.Path) || hasDotPathSegment(u.EscapedPath()) {
		return "", "", false
	}
	normPath := cleanSuggestionEscapedPath(u)
	normKey := origin + normPath
	if u.RawQuery != "" {
		normKey += "?" + u.RawQuery
	}
	return trimmed, normKey, true
}

// BuildSuggestionEndpointURL builds the full Messages or Chat Completions
// endpoint URL for protocol ("anthropic" or "openai") and baseURL.
func BuildSuggestionEndpointURL(protocol, baseURL string) (string, bool) {
	if _, _, ok := ValidateSuggestionBaseURL(baseURL); !ok {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "anthropic":
		return buildAnthropicMessagesURL(baseURL)
	case "openai":
		return buildOpenAIChatURL(baseURL)
	default:
		return "", false
	}
}

// CleanSuggestionBaseURL strips the canonical protocol suffix (/v1/messages or
// /chat/completions) from an endpoint URL so it displays cleanly as a Base URL
// while guaranteeing identical round-tripping through BuildSuggestionEndpointURL.
func CleanSuggestionBaseURL(protocol, rawURL string) string {
	u, origin, ok := parseNormalizedSuggestionURL(rawURL)
	if !ok {
		return strings.TrimSpace(rawURL)
	}
	trimmedPath := cleanSuggestionEscapedPath(u)
	var basePath string
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "anthropic":
		if strings.HasSuffix(trimmedPath, "/v1/messages") {
			basePath = strings.TrimSuffix(trimmedPath, "/v1/messages")
		} else {
			basePath = trimmedPath
		}
	case "openai":
		switch {
		case trimmedPath == "/v1/chat/completions":
			basePath = ""
		case strings.HasSuffix(trimmedPath, "/chat/completions"):
			basePath = strings.TrimSuffix(trimmedPath, "/chat/completions")
		default:
			basePath = trimmedPath
		}
	default:
		basePath = trimmedPath
	}
	out := origin + basePath
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	if rebuilt, ok := BuildSuggestionEndpointURL(protocol, out); ok && rebuilt == strings.TrimSpace(rawURL) {
		return out
	}
	return strings.TrimSpace(rawURL)
}

// BuildCustomSuggestionEndpoint validates custom global suggestion parameters
// and builds a SuggestionEndpoint. For Anthropic endpoints, both APIKey and
// AuthToken are populated so gateways expecting either x-api-key or
// Authorization: Bearer work seamlessly.
func BuildCustomSuggestionEndpoint(protocol, baseURL, modelName, apiKey string) (SuggestionEndpoint, error) {
	proto := strings.ToLower(strings.TrimSpace(protocol))
	if proto != "anthropic" && proto != "openai" {
		return SuggestionEndpoint{}, errors.New("接口协议必须为 anthropic 或 openai")
	}
	endpointURL, ok := BuildSuggestionEndpointURL(proto, baseURL)
	if !ok {
		return SuggestionEndpoint{}, errors.New("接口地址（Base URL）无效：仅支持 http/https 且不能包含用户名或密码")
	}
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return SuggestionEndpoint{}, errors.New("缺少密钥（API Key / Token）")
	}
	if strings.IndexFunc(key, unicode.IsControl) >= 0 {
		return SuggestionEndpoint{}, errors.New("密钥不能包含换行或控制字符")
	}
	modelName = strings.TrimSpace(modelName)
	if modelName != "" && (len(modelName) > 200 || strings.IndexFunc(modelName, unicode.IsControl) >= 0) {
		return SuggestionEndpoint{}, errors.New("模型名称无效（需为单行且不超过 200 个字符）")
	}
	ep := SuggestionEndpoint{
		Kind:   proto,
		URL:    endpointURL,
		Model:  modelName,
		APIKey: key,
	}
	if proto == "anthropic" {
		ep.AuthToken = key
	}
	return ep, nil
}

func buildAnthropicMessagesURL(raw string) (string, bool) {
	u, origin, ok := parseNormalizedSuggestionURL(raw)
	if !ok {
		return "", false
	}
	trimmedPath := cleanSuggestionEscapedPath(u)
	var finalPath string
	switch {
	case strings.HasSuffix(trimmedPath, "/v1/messages"):
		finalPath = trimmedPath
	case strings.HasSuffix(trimmedPath, "/v1"):
		finalPath = trimmedPath + "/messages"
	default:
		finalPath = trimmedPath + "/v1/messages"
	}
	out := origin + finalPath
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out, true
}

func anthropicSourceTarget(get func(string) string) (string, bool) {
	if baseURL := strings.TrimSpace(get("ANTHROPIC_BASE_URL")); baseURL != "" {
		return buildAnthropicMessagesURL(baseURL)
	}
	if strings.TrimSpace(get("ANTHROPIC_API_KEY")) != "" {
		return officialAnthropicMessagesEndpointURL, true
	}
	return "", false
}

func buildAnthropicEndpoint(get func(string) string, topModel string) (SuggestionEndpoint, bool) {
	baseURL := strings.TrimSpace(get("ANTHROPIC_BASE_URL"))
	apiKey := strings.TrimSpace(get("ANTHROPIC_API_KEY"))
	authToken := strings.TrimSpace(get("ANTHROPIC_AUTH_TOKEN"))
	if apiKey == "" && authToken == "" {
		return SuggestionEndpoint{}, false
	}
	if baseURL == "" {
		// Only default to api.anthropic.com when ANTHROPIC_API_KEY is explicitly set.
		if apiKey == "" {
			return SuggestionEndpoint{}, false
		}
		baseURL = officialAnthropicMessagesBaseURL
	}
	endpointURL, ok := buildAnthropicMessagesURL(baseURL)
	if !ok {
		return SuggestionEndpoint{}, false
	}
	modelName := firstNonEmpty(
		strings.TrimSpace(get("ANTHROPIC_SMALL_FAST_MODEL")),
		strings.TrimSpace(get("ANTHROPIC_DEFAULT_HAIKU_MODEL")),
		strings.TrimSpace(get("ANTHROPIC_MODEL")),
		strings.TrimSpace(topModel),
		defaultAnthropicSuggestionModel,
	)
	return SuggestionEndpoint{
		Kind:      "anthropic",
		URL:       endpointURL,
		Model:     modelName,
		APIKey:    apiKey,
		AuthToken: authToken,
	}, true
}

// mergeAnthropicSources combines primary over secondary ONLY when both sources
// explicitly target the exact same normalized Messages endpoint (or both target
// the official Anthropic origin). This guarantees credentials from one source
// are never sent to a different source's base_url.
func mergeAnthropicSources(primary, secondary func(string) string, topModel string) (SuggestionEndpoint, bool) {
	pTarget, pOK := anthropicSourceTarget(primary)
	sTarget, sOK := anthropicSourceTarget(secondary)
	if !pOK || !sOK || pTarget != sTarget {
		return SuggestionEndpoint{}, false
	}
	merged := func(k string) string {
		if v := strings.TrimSpace(primary(k)); v != "" {
			return v
		}
		return strings.TrimSpace(secondary(k))
	}
	return buildAnthropicEndpoint(merged, topModel)
}

func isOfficialAnthropicBaseURL(raw string) bool {
	endpointURL, ok := buildAnthropicMessagesURL(raw)
	return ok && endpointURL == officialAnthropicMessagesEndpointURL
}

func isOfficialOpenAIBaseURL(raw string) bool {
	endpointURL, ok := buildOpenAIChatURL(raw)
	return ok && endpointURL == officialOpenAIChatEndpointURL
}

func claudeSettingsHasCustomBaseURL(env map[string]string) bool {
	raw := strings.TrimSpace(env["ANTHROPIC_BASE_URL"])
	return raw != "" && !isOfficialAnthropicBaseURL(raw)
}

func processEnvHasCustomAnthropicBaseURL() bool {
	raw := strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL"))
	return raw != "" && !isOfficialAnthropicBaseURL(raw)
}

func processEnvHasCustomOpenAIBaseURL() bool {
	raw := strings.TrimSpace(os.Getenv("OPENAI_BASE_URL"))
	return raw != "" && !isOfficialOpenAIBaseURL(raw)
}

func resolveAnthropicSuggestionEndpoint(profileName, nativeHome, settingsFile string) (SuggestionEndpoint, bool) {
	var wenv wrapperEnv
	var profileHome string
	var profileArgs []string
	if p, ok := findSuggestionProfile("claude", profileName); ok {
		profileHome = p.NativeHome
		profileArgs = p.Args
		if !p.Alias {
			if path, err := Executable(p); err == nil {
				wenv = wrapperEnvVars(path)
			}
		}
	}

	claudeHomeUnresolvable := wrapperHomeUnresolvable(wenv, "CLAUDE_CONFIG_DIR")
	claudeSettingsOverride := wenv.claudeSettingsOverride || claudeArgsOverrideSettings(profileArgs)
	processEnvCustomBase := processEnvHasCustomAnthropicBaseURL()
	wrapperAnthropicBase := strings.TrimSpace(wenv.get("ANTHROPIC_BASE_URL"))
	wrapperBlocksOfficialDefault := wenv.isUnknown("ANTHROPIC_BASE_URL") ||
		(wrapperAnthropicBase != "" && !isOfficialAnthropicBaseURL(wrapperAnthropicBase))

	var homes []string
	homes = appendUniqueHome(homes, nativeHome)
	homes = appendUniqueHome(homes, profileHome)
	if !claudeHomeUnresolvable {
		homes = appendUniqueHome(homes, wenv.get("CLAUDE_CONFIG_DIR"))
	}
	if defHome, _ := defaultNativeHome("claude", os.Getenv); defHome != "" {
		homes = appendUniqueHome(homes, defHome)
	}

	wrapperMatchesClaudeHome := func(home string) bool {
		if claudeHomeUnresolvable {
			return false
		}
		if wh := strings.TrimSpace(wenv.get("CLAUDE_CONFIG_DIR")); wh != "" {
			whHomes := appendUniqueHome(nil, wh)
			return len(whHomes) == 1 && whHomes[0] == home
		}
		return true
	}

	var firstTopModel string
	var wrapTopModel string
	type homeSettings struct {
		home     string
		env      map[string]string
		topModel string
	}
	loaded := make([]homeSettings, 0, len(homes))
	anyLoadedHomeCustomBase := false
	for _, h := range homes {
		env, top := readClaudeSettingsForSuggestion(h)
		if firstTopModel == "" && top != "" {
			firstTopModel = top
		}
		if wrapTopModel == "" && top != "" && wrapperMatchesClaudeHome(h) {
			wrapTopModel = top
		}
		if claudeSettingsHasCustomBaseURL(env) {
			anyLoadedHomeCustomBase = true
		}
		loaded = append(loaded, homeSettings{home: h, env: env, topModel: top})
	}

	// 0. Live CLI --settings <file> (highest priority when valid and containing env/model).
	liveBlocksOfficialDefault := false
	if strings.TrimSpace(settingsFile) != "" {
		liveEnv, _, liveModel, liveOK := readValidatedClaudeSettingsFileForSuggestion(settingsFile)
		if liveOK && (len(liveEnv) > 0 || liveModel != "") {
			if liveModel != "" && firstTopModel == "" {
				firstTopModel = liveModel
			}
			liveGet := func(k string) string { return liveEnv[k] }
			liveBase := strings.TrimSpace(liveGet("ANTHROPIC_BASE_URL"))
			liveHasExplicitBase := liveBase != ""
			if liveHasExplicitBase && !isOfficialAnthropicBaseURL(liveBase) {
				liveBlocksOfficialDefault = true
			}
			liveAllowsOfficialDefault := !processEnvCustomBase && !anyLoadedHomeCustomBase && !wrapperBlocksOfficialDefault
			if liveHasExplicitBase || liveAllowsOfficialDefault {
				if ep, ok := buildAnthropicEndpoint(liveGet, liveModel); ok {
					return ep, true
				}
				for _, hs := range loaded {
					if len(hs.env) == 0 {
						continue
					}
					settingsGet := func(k string) string { return hs.env[k] }
					if ep, ok := mergeAnthropicSources(liveGet, settingsGet, firstNonEmpty(liveModel, hs.topModel)); ok {
						return ep, true
					}
				}
				if ep, ok := mergeAnthropicSources(liveGet, os.Getenv, liveModel); ok {
					return ep, true
				}
			}
		}
	}

	// If the wrapper omits ANTHROPIC_BASE_URL, never default its ANTHROPIC_API_KEY
	// to public https://api.anthropic.com when CLAUDE_CONFIG_DIR is unknown or
	// unresolvable, --settings is passed, process env sets a non-official/invalid
	// ANTHROPIC_BASE_URL, or any matching Claude home declares a custom
	// non-official ANTHROPIC_BASE_URL.
	wrapperAllowsOfficialDefault := !claudeHomeUnresolvable && !claudeSettingsOverride && !processEnvCustomBase && !liveBlocksOfficialDefault
	if wrapperAllowsOfficialDefault {
		for _, hs := range loaded {
			if wrapperMatchesClaudeHome(hs.home) && claudeSettingsHasCustomBaseURL(hs.env) {
				wrapperAllowsOfficialDefault = false
				break
			}
		}
	}

	// 1. Wrapper script environment (highest priority for wrapper-configured profiles).
	// If ANTHROPIC_BASE_URL is dynamic/conflicting or --settings overrides it,
	// refuse to build or merge any endpoint from the wrapper's credentials so a
	// private key can never default to https://api.anthropic.com.
	if len(wenv.vals) > 0 && !wenv.isUnknown("ANTHROPIC_BASE_URL") && !claudeSettingsOverride {
		wrapGet := wenv.get
		hasExplicitBase := strings.TrimSpace(wrapGet("ANTHROPIC_BASE_URL")) != ""
		if hasExplicitBase || wrapperAllowsOfficialDefault {
			if ep, ok := buildAnthropicEndpoint(wrapGet, wrapTopModel); ok {
				return ep, true
			}
			for _, hs := range loaded {
				if len(hs.env) == 0 || !wrapperMatchesClaudeHome(hs.home) {
					continue
				}
				settingsGet := func(k string) string { return hs.env[k] }
				if ep, ok := mergeAnthropicSources(wrapGet, settingsGet, firstNonEmpty(hs.topModel, wrapTopModel)); ok {
					return ep, true
				}
			}
			if ep, ok := mergeAnthropicSources(wrapGet, os.Getenv, wrapTopModel); ok {
				return ep, true
			}
		}
	}

	// 2. Candidate Claude homes' settings.json / settings.local.json in priority order.
	settingsAllowOfficialDefault := !processEnvCustomBase && !claudeSettingsOverride && !wrapperBlocksOfficialDefault && !liveBlocksOfficialDefault
	for _, hs := range loaded {
		if len(hs.env) == 0 {
			continue
		}
		hasSettingsBase := strings.TrimSpace(hs.env["ANTHROPIC_BASE_URL"]) != ""
		if !hasSettingsBase && !settingsAllowOfficialDefault {
			continue
		}
		settingsGet := func(k string) string { return hs.env[k] }
		if ep, ok := buildAnthropicEndpoint(settingsGet, hs.topModel); ok {
			return ep, true
		}
		if settingsAllowOfficialDefault || strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL")) != "" {
			if ep, ok := mergeAnthropicSources(settingsGet, os.Getenv, hs.topModel); ok {
				return ep, true
			}
		}
	}

	// 3. Process environment.
	if (claudeSettingsOverride || wrapperBlocksOfficialDefault || liveBlocksOfficialDefault) && strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL")) == "" {
		return SuggestionEndpoint{}, false
	}
	return buildAnthropicEndpoint(os.Getenv, firstTopModel)
}

type codexSuggestionProvider struct {
	BaseURL string `toml:"base_url"`
	EnvKey  string `toml:"env_key"`
}

type codexSuggestionProfile struct {
	Model         string `toml:"model"`
	ModelProvider string `toml:"model_provider"`
	OpenAIBaseURL string `toml:"openai_base_url"`
}

type codexSuggestionConfig struct {
	Model          string                             `toml:"model"`
	ModelProvider  string                             `toml:"model_provider"`
	OpenAIBaseURL  string                             `toml:"openai_base_url"`
	Profile        string                             `toml:"profile"`
	Profiles       map[string]codexSuggestionProfile  `toml:"profiles"`
	ModelProviders map[string]codexSuggestionProvider `toml:"model_providers"`
}

type resolvedCodexConfig struct {
	model      string
	providerID string
	endpoint   string
	envKey     string
	isOfficial bool
	custom     bool
	valid      bool
}

func resolveCodexSuggestionConfig(cfg codexSuggestionConfig) resolvedCodexConfig {
	modelName := strings.TrimSpace(cfg.Model)
	providerID := strings.TrimSpace(cfg.ModelProvider)
	openAIBaseURL := strings.TrimSpace(cfg.OpenAIBaseURL)
	profileOpenAIBaseURL := ""

	if activeProfile := strings.TrimSpace(cfg.Profile); activeProfile != "" {
		if prof, ok := cfg.Profiles[activeProfile]; ok {
			if m := strings.TrimSpace(prof.Model); m != "" {
				modelName = m
			}
			if mp := strings.TrimSpace(prof.ModelProvider); mp != "" {
				providerID = mp
			}
			if u := strings.TrimSpace(prof.OpenAIBaseURL); u != "" {
				profileOpenAIBaseURL = u
				openAIBaseURL = u
			}
		}
	}

	if providerID == "" {
		providerID = "openai"
	}
	isDefaultOpenAI := strings.EqualFold(providerID, "openai")

	prov, hasProv := cfg.ModelProviders[providerID]
	if !hasProv && isDefaultOpenAI {
		if p, ok := cfg.ModelProviders["openai"]; ok {
			prov, hasProv = p, true
		}
	}

	if hasProv {
		baseURL := strings.TrimSpace(prov.BaseURL)
		envKey := strings.TrimSpace(prov.EnvKey)
		if isDefaultOpenAI {
			if profileOpenAIBaseURL != "" {
				baseURL = profileOpenAIBaseURL
			} else if baseURL == "" && openAIBaseURL != "" {
				baseURL = openAIBaseURL
			}
		}
		if baseURL == "" {
			if !isDefaultOpenAI {
				return resolvedCodexConfig{
					model:      modelName,
					providerID: providerID,
					envKey:     envKey,
					custom:     true,
					valid:      false,
				}
			}
			baseURL = officialOpenAIBaseURL
		}
		endpointURL, ok := buildOpenAIChatURL(baseURL)
		if !ok {
			return resolvedCodexConfig{
				model:      modelName,
				providerID: providerID,
				envKey:     envKey,
				custom:     true,
				valid:      false,
			}
		}
		isOfficial := endpointURL == officialOpenAIChatEndpointURL
		if isOfficial && isDefaultOpenAI && openAIBaseURL != "" {
			if topEndpoint, topOK := buildOpenAIChatURL(openAIBaseURL); !topOK || topEndpoint != officialOpenAIChatEndpointURL {
				return resolvedCodexConfig{
					model:      modelName,
					providerID: providerID,
					envKey:     envKey,
					custom:     true,
					valid:      false,
				}
			}
		}
		return resolvedCodexConfig{
			model:      modelName,
			providerID: providerID,
			endpoint:   endpointURL,
			envKey:     envKey,
			isOfficial: isOfficial,
			custom:     !isOfficial,
			valid:      true,
		}
	}

	if !isDefaultOpenAI {
		return resolvedCodexConfig{
			model:      modelName,
			providerID: providerID,
			custom:     true,
			valid:      false,
		}
	}

	if openAIBaseURL != "" {
		endpointURL, ok := buildOpenAIChatURL(openAIBaseURL)
		if !ok {
			return resolvedCodexConfig{
				model:      modelName,
				providerID: providerID,
				custom:     true,
				valid:      false,
			}
		}
		isOfficial := endpointURL == officialOpenAIChatEndpointURL
		return resolvedCodexConfig{
			model:      modelName,
			providerID: providerID,
			endpoint:   endpointURL,
			isOfficial: isOfficial,
			custom:     !isOfficial,
			valid:      true,
		}
	}

	return resolvedCodexConfig{
		model:      modelName,
		providerID: providerID,
		endpoint:   officialOpenAIChatEndpointURL,
		isOfficial: true,
		custom:     false,
		valid:      true,
	}
}

func readCodexConfigForSuggestion(home string) (codexSuggestionConfig, bool) {
	b, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		return codexSuggestionConfig{}, false
	}
	var cfg codexSuggestionConfig
	if err := toml.Unmarshal(b, &cfg); err != nil {
		return codexSuggestionConfig{}, false
	}
	return cfg, true
}

func readCodexAuthForSuggestion(home string) map[string]string {
	b, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		return nil
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out[k] = trimmed
			}
		}
	}
	return out
}

func buildOpenAIChatURL(raw string) (string, bool) {
	u, origin, ok := parseNormalizedSuggestionURL(raw)
	if !ok {
		return "", false
	}
	trimmedPath := cleanSuggestionEscapedPath(u)
	var finalPath string
	switch {
	case strings.HasSuffix(trimmedPath, "/chat/completions"):
		finalPath = trimmedPath
	case trimmedPath == "":
		finalPath = "/v1/chat/completions"
	default:
		finalPath = trimmedPath + "/chat/completions"
	}
	out := origin + finalPath
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out, true
}

func openAISourceTarget(get func(string) string) (string, bool) {
	if baseURL := strings.TrimSpace(get("OPENAI_BASE_URL")); baseURL != "" {
		return buildOpenAIChatURL(baseURL)
	}
	if strings.TrimSpace(get("OPENAI_API_KEY")) != "" {
		return officialOpenAIChatEndpointURL, true
	}
	return "", false
}

func openAISourceAllowsCustomEnvKey(get func(string) string, targetURL string) bool {
	rawBase := strings.TrimSpace(get("OPENAI_BASE_URL"))
	if rawBase == "" {
		return true
	}
	srcTarget, ok := buildOpenAIChatURL(rawBase)
	return ok && srcTarget == targetURL
}

func buildOpenAIEndpoint(get func(string) string, modelOverride string) (SuggestionEndpoint, bool) {
	apiKey := strings.TrimSpace(get("OPENAI_API_KEY"))
	if apiKey == "" {
		return SuggestionEndpoint{}, false
	}
	baseURL := strings.TrimSpace(get("OPENAI_BASE_URL"))
	if baseURL == "" {
		baseURL = officialOpenAIBaseURL
	}
	endpointURL, ok := buildOpenAIChatURL(baseURL)
	if !ok {
		return SuggestionEndpoint{}, false
	}
	modelName := firstNonEmpty(
		strings.TrimSpace(modelOverride),
		strings.TrimSpace(get("OPENAI_MODEL")),
		defaultOpenAISuggestionModel,
	)
	return SuggestionEndpoint{
		Kind:   "openai",
		URL:    endpointURL,
		Model:  modelName,
		APIKey: apiKey,
	}, true
}

func mergeOpenAISources(primary, secondary func(string) string, modelOverride string) (SuggestionEndpoint, bool) {
	pTarget, pOK := openAISourceTarget(primary)
	sTarget, sOK := openAISourceTarget(secondary)
	if !pOK || !sOK || pTarget != sTarget {
		return SuggestionEndpoint{}, false
	}
	merged := func(k string) string {
		if v := strings.TrimSpace(primary(k)); v != "" {
			return v
		}
		return strings.TrimSpace(secondary(k))
	}
	return buildOpenAIEndpoint(merged, modelOverride)
}

func wrapperMatchesCodexHome(home string, wenv wrapperEnv) bool {
	if wrapperHomeUnresolvable(wenv, "CODEX_HOME") {
		return false
	}
	if wh := strings.TrimSpace(wenv.get("CODEX_HOME")); wh != "" {
		whHomes := appendUniqueHome(nil, wh)
		return len(whHomes) == 1 && whHomes[0] == home
	}
	return true
}

func codexHomeHasCustomProvider(home string) bool {
	cfg, hasCfg := readCodexConfigForSuggestion(home)
	if !hasCfg {
		return false
	}
	return resolveCodexSuggestionConfig(cfg).custom
}

func resolveOpenAIFromCodexHome(home string, wenv wrapperEnv, allowOfficialDefault, allowWrapperMerge bool) (SuggestionEndpoint, bool) {
	cfg, hasCfg := readCodexConfigForSuggestion(home)
	authVars := readCodexAuthForSuggestion(home)
	if !hasCfg && len(authVars) == 0 {
		return SuggestionEndpoint{}, false
	}
	wrapperMatchesHome := allowWrapperMerge && wrapperMatchesCodexHome(home, wenv)
	wrapperAllowsBaseURL := !wenv.isUnknown("OPENAI_BASE_URL")

	var modelName string
	if hasCfg {
		resolved := resolveCodexSuggestionConfig(cfg)
		modelName = resolved.model
		if !resolved.isOfficial || resolved.envKey != "" {
			if !resolved.valid || (resolved.isOfficial && !allowOfficialDefault) {
				return SuggestionEndpoint{}, false
			}
			endpointURL := resolved.endpoint
			envKey := resolved.envKey
			var apiKey string
			if envKey != "" && envKey != "OPENAI_API_KEY" {
				// Provider-specific custom env_key declared in config.toml.
				if wrapperMatchesHome && wrapperAllowsBaseURL && len(wenv.vals) > 0 && openAISourceAllowsCustomEnvKey(wenv.get, endpointURL) {
					apiKey = strings.TrimSpace(wenv.get(envKey))
				}
				if apiKey == "" && authVars != nil {
					apiKey = strings.TrimSpace(authVars[envKey])
				}
				if apiKey == "" && openAISourceAllowsCustomEnvKey(os.Getenv, endpointURL) {
					apiKey = strings.TrimSpace(os.Getenv(envKey))
				}
			} else {
				// Standard OPENAI_API_KEY requires strict origin affinity so official or
				// other-origin keys never leak to a custom config.toml base_url.
				if wrapperMatchesHome && wrapperAllowsBaseURL && len(wenv.vals) > 0 {
					if wt, wok := openAISourceTarget(wenv.get); wok && wt == endpointURL {
						apiKey = strings.TrimSpace(wenv.get("OPENAI_API_KEY"))
					}
				}
				if apiKey == "" && resolved.isOfficial && authVars != nil {
					apiKey = strings.TrimSpace(authVars["OPENAI_API_KEY"])
				}
				if apiKey == "" {
					if et, eok := openAISourceTarget(os.Getenv); eok && et == endpointURL {
						apiKey = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
					}
				}
			}
			if apiKey == "" {
				return SuggestionEndpoint{}, false
			}
			return SuggestionEndpoint{
				Kind:   "openai",
				URL:    endpointURL,
				Model:  firstNonEmpty(modelName, defaultOpenAISuggestionModel),
				APIKey: apiKey,
			}, true
		}
	}

	// No custom config.toml provider: auth.json holds an official OpenAI API key
	// and must only target the official OpenAI origin when defaulting is allowed.
	if !allowOfficialDefault {
		return SuggestionEndpoint{}, false
	}
	if apiKey := strings.TrimSpace(authVars["OPENAI_API_KEY"]); apiKey != "" {
		return SuggestionEndpoint{
			Kind:   "openai",
			URL:    officialOpenAIChatEndpointURL,
			Model:  firstNonEmpty(modelName, defaultOpenAISuggestionModel),
			APIKey: apiKey,
		}, true
	}
	return SuggestionEndpoint{}, false
}

func resolveOpenAISuggestionEndpoint(profileName, nativeHome string) (SuggestionEndpoint, bool) {
	var wenv wrapperEnv
	var profileHome string
	var profileArgs []string
	if p, ok := findSuggestionProfile("codex", profileName); ok {
		profileHome = p.NativeHome
		profileArgs = p.Args
		if !p.Alias {
			if path, err := Executable(p); err == nil {
				wenv = wrapperEnvVars(path)
			}
		}
	}

	codexHomeUnresolvable := wrapperHomeUnresolvable(wenv, "CODEX_HOME")
	codexArgsBlockOfficial := wenv.codexRoutingArgs || codexArgsOverrideRouting(profileArgs)
	processEnvCustomBase := processEnvHasCustomOpenAIBaseURL()
	wrapperOpenAIBase := strings.TrimSpace(wenv.get("OPENAI_BASE_URL"))
	wrapperBlocksOfficialDefault := wenv.isUnknown("OPENAI_BASE_URL") ||
		(wrapperOpenAIBase != "" && !isOfficialOpenAIBaseURL(wrapperOpenAIBase))

	var homes []string
	homes = appendUniqueHome(homes, nativeHome)
	homes = appendUniqueHome(homes, profileHome)
	if !codexHomeUnresolvable {
		homes = appendUniqueHome(homes, wenv.get("CODEX_HOME"))
	}
	if defHome, _ := defaultNativeHome("codex", os.Getenv); defHome != "" {
		homes = appendUniqueHome(homes, defHome)
	}

	// If the wrapper omits OPENAI_BASE_URL, never default its OPENAI_API_KEY to
	// public https://api.openai.com when CODEX_HOME is unknown/unresolvable,
	// Codex CLI routing flags (-c/-p) are present, process env sets a
	// non-official/invalid OPENAI_BASE_URL, or any matching Codex home's
	// config.toml declares a custom non-official provider/base_url.
	wrapperAllowsOfficialDefault := !codexHomeUnresolvable && !codexArgsBlockOfficial && !processEnvCustomBase
	if wrapperAllowsOfficialDefault {
		for _, h := range homes {
			if wrapperMatchesCodexHome(h, wenv) && codexHomeHasCustomProvider(h) {
				wrapperAllowsOfficialDefault = false
				break
			}
		}
	}

	// 1. Wrapper script environment (strictly self-contained or exact-origin match).
	// If OPENAI_BASE_URL is dynamic/conflicting, refuse wrapper credentials so a
	// private key can never default to https://api.openai.com.
	if len(wenv.vals) > 0 && !wenv.isUnknown("OPENAI_BASE_URL") {
		wrapGet := wenv.get
		hasExplicitBase := strings.TrimSpace(wrapGet("OPENAI_BASE_URL")) != ""
		if hasExplicitBase || wrapperAllowsOfficialDefault {
			if ep, ok := buildOpenAIEndpoint(wrapGet, ""); ok {
				return ep, true
			}
			if ep, ok := mergeOpenAISources(wrapGet, os.Getenv, ""); ok {
				return ep, true
			}
		}
	}

	// 2. Candidate Codex homes (config.toml / auth.json) with strict origin affinity.
	homeAllowsOfficialDefault := !processEnvCustomBase && !codexArgsBlockOfficial && !wrapperBlocksOfficialDefault
	for _, h := range homes {
		if ep, ok := resolveOpenAIFromCodexHome(h, wenv, homeAllowsOfficialDefault, !codexArgsBlockOfficial); ok {
			return ep, true
		}
	}

	// 3. Process environment (strictly self-contained).
	if (codexArgsBlockOfficial || wrapperBlocksOfficialDefault) && strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")) == "" {
		return SuggestionEndpoint{}, false
	}
	return buildOpenAIEndpoint(os.Getenv, "")
}

var suggestionSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{12,}`),
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._-]{16,}`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
}

func redactSuggestionSecrets(s string) string {
	for _, re := range suggestionSecretPatterns {
		s = re.ReplaceAllString(s, "[REDACTED]")
	}
	return redact.Text(s)
}

func containsSuggestionSecret(s string) bool {
	if redact.Contains(s) {
		return true
	}
	for _, re := range suggestionSecretPatterns {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func containsSuggestionEndpointSecret(s string, ep SuggestionEndpoint) bool {
	if s == "" {
		return false
	}
	if key := strings.TrimSpace(ep.APIKey); key != "" && strings.Contains(s, key) {
		return true
	}
	if tok := strings.TrimSpace(ep.AuthToken); tok != "" && strings.Contains(s, tok) {
		return true
	}
	return false
}

func redactSuggestionEndpointSecrets(s string, ep SuggestionEndpoint) string {
	if s == "" {
		return ""
	}
	key := strings.TrimSpace(ep.APIKey)
	tok := strings.TrimSpace(ep.AuthToken)
	if len(tok) > len(key) {
		key, tok = tok, key
	}
	if key != "" {
		s = strings.ReplaceAll(s, key, "[REDACTED]")
	}
	if tok != "" && tok != key {
		s = strings.ReplaceAll(s, tok, "[REDACTED]")
	}
	return redactSuggestionSecrets(s)
}

func sanitizeEndpointReplySuggestion(raw string, ep SuggestionEndpoint) string {
	if containsSuggestionEndpointSecret(raw, ep) {
		return ""
	}
	s := SanitizeReplySuggestion(raw)
	if containsSuggestionEndpointSecret(s, ep) {
		return ""
	}
	return s
}

func truncateHeadTail(s string, headRunes, tailRunes int) string {
	runes := []rune(s)
	if len(runes) <= headRunes+tailRunes {
		return s
	}
	return string(runes[:headRunes]) + "\n…\n" + string(runes[len(runes)-tailRunes:])
}

// BuildSuggestionExcerpt builds a bounded, secret-redacted prompt excerpt from
// the trailing conversation turns. Returns "" unless turns is non-empty and the
// final turn is a non-empty assistant reply.
func BuildSuggestionExcerpt(turns []SuggestionTurn) string {
	if len(turns) == 0 {
		return ""
	}
	last := turns[len(turns)-1]
	if last.Role != "assistant" || strings.TrimSpace(last.Text) == "" {
		return ""
	}
	filtered := make([]SuggestionTurn, 0, len(turns))
	for _, t := range turns {
		if t.Role != "user" && t.Role != "assistant" {
			continue
		}
		text := strings.TrimSpace(t.Text)
		if text == "" {
			continue
		}
		filtered = append(filtered, SuggestionTurn{Role: t.Role, Text: text})
	}
	if len(filtered) == 0 || filtered[len(filtered)-1].Role != "assistant" {
		return ""
	}
	if len(filtered) > replySuggestionMaxTurns {
		filtered = filtered[len(filtered)-replySuggestionMaxTurns:]
	}
	var b strings.Builder
	for i, t := range filtered {
		if i > 0 {
			b.WriteString("\n\n")
		}
		redacted := redactSuggestionSecrets(t.Text)
		var truncated string
		if t.Role == "assistant" {
			b.WriteString("Assistant:\n")
			truncated = truncateHeadTail(redacted, replySuggestionAssistantHead, replySuggestionAssistantTail)
		} else {
			b.WriteString("User:\n")
			truncated = truncateHeadTail(redacted, replySuggestionUserHead, replySuggestionUserTail)
		}
		b.WriteString(truncated)
	}
	return b.String()
}

var (
	suggestionMarkdownHeadingRe = regexp.MustCompile(`^#{1,6}\s`)
	suggestionMarkdownBulletRe  = regexp.MustCompile(`^(?:[-*+•]|\d+[.)])\s`)
	suggestionDangerousRe       = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\brm\s+-[a-z]*r[a-z]*f\b`),
		regexp.MustCompile(`(?i)\brm\s+-[a-z]*f[a-z]*r\b`),
		regexp.MustCompile(`(?i)\bgit\s+reset\s+--hard\b`),
		regexp.MustCompile(`(?i)\bgit\s+push\b[^\n]*\s--force\b`),
		regexp.MustCompile(`(?i)\bgit\s+push\b[^\n]*\s-f(?:\s|$)`),
		regexp.MustCompile(`(?i)\bdrop\s+table\b`),
	}
)

var suggestionAccidentalPrefixes = []string{
	"建议：",
	"建议:",
	"推荐回复：",
	"推荐回复:",
	"回复建议：",
	"回复建议:",
	"next reply:",
	"next reply：",
	"suggestion:",
	"suggestion：",
	"user:",
	"user：",
}

var suggestionWrapPairs = [][2]string{
	{`"`, `"`},
	{`'`, `'`},
	{"`", "`"},
	{"**", "**"},
	{"“", "”"},
	{"‘", "’"},
	{"「", "」"},
	{"『", "』"},
}

var suggestionRejectedSentinels = map[string]bool{
	"none":    true,
	"无":       true,
	"null":    true,
	"n/a":     true,
	"na":      true,
	"nil":     true,
	"nothing": true,
}

var suggestionPureFillers = map[string]bool{
	"谢谢":         true,
	"谢谢你":        true,
	"多谢":         true,
	"感谢":         true,
	"好的":         true,
	"好":          true,
	"好吧":         true,
	"收到":         true,
	"明白":         true,
	"知道了":        true,
	"thanks":     true,
	"thank you":  true,
	"looks good": true,
	"lgtm":       true,
	"ok":         true,
	"okay":       true,
	"got it":     true,
}

var suggestionAssistantVoicePrefixes = []string{
	"让我",
	"我来",
	"好的，我来",
	"好的, 我来",
	"好的,我来",
	"好的，我将",
	"好的，我先帮",
	"好的，我现在帮",
	"我将",
	"i'll ",
	"i will ",
	"let me ",
	"here is ",
	"here's ",
	"sure, i",
}

func hasMarkdownStructure(s string) bool {
	if strings.Contains(s, "```") {
		return true
	}
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if suggestionMarkdownHeadingRe.MatchString(trimmed) || suggestionMarkdownBulletRe.MatchString(trimmed) {
			return true
		}
	}
	return false
}

func stripSuggestionPrefix(s string) (string, bool) {
	lower := strings.ToLower(s)
	for _, p := range suggestionAccidentalPrefixes {
		if strings.HasPrefix(lower, p) {
			return strings.TrimSpace(s[len(p):]), true
		}
	}
	return s, false
}

func stripWrappingQuotes(s string) (string, bool) {
	for _, pair := range suggestionWrapPairs {
		if len(s) > len(pair[0])+len(pair[1]) && strings.HasPrefix(s, pair[0]) && strings.HasSuffix(s, pair[1]) {
			inner := strings.TrimSpace(s[len(pair[0]) : len(s)-len(pair[1])])
			if pair[0] == "**" && strings.Contains(inner, "**") {
				continue
			}
			return inner, true
		}
	}
	return s, false
}

func trimTrailingPunct(s string) string {
	return strings.TrimRightFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '.' || r == '!' || r == '?' || r == ',' ||
			r == '。' || r == '！' || r == '？' || r == '，' || r == '~' || r == '～'
	})
}

// SanitizeReplySuggestion deterministically normalizes and validates model output,
// returning "" whenever the text is empty, sentinel, filler, assistant-voiced,
// markdown-formatted, out of length bounds, secret-bearing, or destructive.
func SanitizeReplySuggestion(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if containsSuggestionSecret(raw) {
		return ""
	}
	if hasMarkdownStructure(raw) {
		return ""
	}
	s := strings.Join(strings.Fields(raw), " ")
	for range 4 {
		changed := false
		if next, ok := stripSuggestionPrefix(s); ok {
			s = next
			changed = true
		}
		if next, ok := stripWrappingQuotes(s); ok {
			s = next
			changed = true
		}
		s = strings.TrimSpace(s)
		if !changed {
			break
		}
	}
	if s == "" || hasMarkdownStructure(s) || containsSuggestionSecret(s) {
		return ""
	}

	lower := strings.ToLower(s)
	bareLower := trimTrailingPunct(lower)
	if bareLower == "" || suggestionRejectedSentinels[bareLower] || suggestionPureFillers[bareLower] {
		return ""
	}
	for _, prefix := range suggestionAssistantVoicePrefixes {
		if strings.HasPrefix(lower, prefix) {
			return ""
		}
	}
	for _, re := range suggestionDangerousRe {
		if re.MatchString(s) {
			return ""
		}
	}

	n := utf8.RuneCountInString(s)
	if n < replySuggestionMinRunes || n > replySuggestionMaxRunes {
		return ""
	}
	return s
}

type suggestionCacheEntry struct {
	key       string
	value     string
	expiresAt time.Time
}

type suggestionFlight struct {
	ctx    context.Context
	cancel context.CancelFunc
}

type suggestionGatewayState struct {
	modelsCheckedAt time.Time
	fastModels      []string
	unusableModels  map[string]bool
	noThinking      bool
}

type anthropicThinkingParam struct {
	Type string `json:"type"`
}

func suggestionEndpointOrigin(rawURL string) string {
	_, origin, ok := parseNormalizedSuggestionURL(rawURL)
	if !ok {
		return ""
	}
	return origin
}

func isOfficialSuggestionEndpoint(ep SuggestionEndpoint) bool {
	origin := suggestionEndpointOrigin(ep.URL)
	switch ep.Kind {
	case "anthropic":
		return origin == "https://api.anthropic.com"
	case "openai":
		return origin == "https://api.openai.com"
	default:
		return false
	}
}

func modelsURLFromEndpoint(rawURL string) (modelsURL, origin string, ok bool) {
	u, origin, ok := parseNormalizedSuggestionURL(rawURL)
	if !ok {
		return "", "", false
	}
	trimmedPath := cleanSuggestionEscapedPath(u)
	var finalPath string
	switch {
	case strings.HasSuffix(trimmedPath, "/messages"):
		finalPath = strings.TrimSuffix(trimmedPath, "/messages") + "/models"
	case strings.HasSuffix(trimmedPath, "/chat/completions"):
		finalPath = strings.TrimSuffix(trimmedPath, "/chat/completions") + "/models"
	case strings.HasSuffix(trimmedPath, "/v1"):
		finalPath = trimmedPath + "/models"
	default:
		finalPath = trimmedPath + "/v1/models"
	}
	out := origin + finalPath
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out, origin, true
}

func modelNameLetterTokens(modelID string) []string {
	var tokens []string
	start := -1
	for i := 0; i < len(modelID); i++ {
		c := modelID[i]
		isUpper := c >= 'A' && c <= 'Z'
		isLower := c >= 'a' && c <= 'z'
		if !isUpper && !isLower {
			if start >= 0 {
				tokens = append(tokens, strings.ToLower(modelID[start:i]))
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
		} else if isUpper && modelID[i-1] >= 'a' && modelID[i-1] <= 'z' {
			tokens = append(tokens, strings.ToLower(modelID[start:i]))
			start = i
		}
	}
	if start >= 0 {
		tokens = append(tokens, strings.ToLower(modelID[start:]))
	}
	return tokens
}

// fastSuggestionModelTier ranks fast-tier model names:
// 1=haiku, 2=flash, 3=lite, 4=mini, 5=nano, 6=instant, 0=not a fast model.
// Token-boundary matching ensures names such as "gemini-2.5-pro" never match
// "mini" as a raw substring.
func fastSuggestionModelTier(modelID string) int {
	best := 0
	for _, tok := range modelNameLetterTokens(modelID) {
		tier := 0
		switch tok {
		case "haiku":
			tier = 1
		case "flash", "flashlite":
			tier = 2
		case "lite":
			tier = 3
		case "mini":
			tier = 4
		case "nano":
			tier = 5
		case "instant":
			tier = 6
		}
		if tier > 0 && (best == 0 || tier < best) {
			best = tier
		}
	}
	return best
}

func isFastSuggestionModelName(modelID string) bool {
	return fastSuggestionModelTier(modelID) > 0
}

func isNonChatSuggestionModelName(modelID string) bool {
	for _, tok := range modelNameLetterTokens(modelID) {
		switch tok {
		case "embed", "embedding", "embeddings",
			"tts", "whisper", "transcribe", "realtime", "audio",
			"image", "imagen", "dall", "sora", "video",
			"moderation", "rerank", "speech", "ocr", "asr":
			return true
		}
	}
	return false
}

func fastModelPrefixRank(id string) int {
	if !strings.Contains(id, "/") {
		return 0
	}
	if strings.HasPrefix(strings.ToLower(id), "team/") {
		return 2
	}
	return 1
}

func cleanSuggestionModelID(raw string) (string, bool) {
	id := strings.TrimSpace(raw)
	if id == "" || len(id) > 200 || strings.HasPrefix(id, "-") {
		return "", false
	}
	if strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", false
	}
	return id, true
}

// IsFastSuggestionModel reports whether modelID is a fast-tier chat model
// (haiku/flash/lite/mini/nano/instant) and not a non-chat model.
func IsFastSuggestionModel(modelID string) bool {
	id, ok := cleanSuggestionModelID(modelID)
	if !ok || isNonChatSuggestionModelName(id) {
		return false
	}
	return fastSuggestionModelTier(id) > 0
}

func rankGatewayModels(ids []string) []string {
	type ranked struct {
		id         string
		tier       int
		prefixRank int
	}
	seen := make(map[string]bool, len(ids))
	var out []ranked
	for _, raw := range ids {
		id, ok := cleanSuggestionModelID(raw)
		if !ok || seen[id] || isNonChatSuggestionModelName(id) {
			continue
		}
		seen[id] = true
		out = append(out, ranked{
			id:         id,
			tier:       fastSuggestionModelTier(id),
			prefixRank: fastModelPrefixRank(id),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		iFast := out[i].tier > 0
		jFast := out[j].tier > 0
		if iFast != jFast {
			return iFast
		}
		if iFast && out[i].tier != out[j].tier {
			return out[i].tier < out[j].tier
		}
		if iFast {
			return out[i].prefixRank < out[j].prefixRank
		}
		return false
	})
	res := make([]string, len(out))
	for i, r := range out {
		res[i] = r.id
	}
	return res
}

func selectRankedFastModels(ids []string) []string {
	ranked := rankGatewayModels(ids)
	out := make([]string, 0, len(ranked))
	for _, id := range ranked {
		if fastSuggestionModelTier(id) > 0 {
			out = append(out, id)
		}
	}
	return out
}

func parseGatewayModelIDs(respBytes []byte) ([]string, error) {
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(parsed.Data)+len(parsed.Models))
	for _, d := range parsed.Data {
		ids = append(ids, d.ID)
	}
	for _, m := range parsed.Models {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

func formatSuggestionUpstreamError(status int, body []byte, ep SuggestionEndpoint) error {
	if status >= 300 && status < 400 {
		return fmt.Errorf("上游返回 HTTP %d（已禁止重定向）", status)
	}
	var msg string
	var parsed struct {
		Error any    `json:"error"`
		Msg   string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		switch e := parsed.Error.(type) {
		case string:
			msg = e
		case map[string]any:
			if s, ok := e["message"].(string); ok {
				msg = s
			}
		}
		if msg == "" {
			msg = parsed.Msg
		}
	}
	msg = strings.Join(strings.Fields(redactSuggestionEndpointSecrets(strings.TrimSpace(msg), ep)), " ")
	if runes := []rune(msg); len(runes) > 160 {
		msg = string(runes[:160]) + "…"
	}
	if msg != "" {
		return fmt.Errorf("上游返回 HTTP %d：%s", status, msg)
	}
	return fmt.Errorf("上游返回 HTTP %d", status)
}

func pickUsableFastModel(st *suggestionGatewayState) string {
	if st == nil {
		return ""
	}
	for _, m := range st.fastModels {
		if !st.unusableModels[m] {
			return m
		}
	}
	return ""
}

// Predictor coalesces concurrent Tier 2 reply prediction requests with
// singleflight and caches results (including empty results) in a bounded LRU.
type Predictor struct {
	client         *http.Client
	timeout        time.Duration
	modelsTimeout  time.Duration
	modelsCacheTTL time.Duration
	cacheCap       int
	cacheTTL       time.Duration
	now            func() time.Time
	resolve        func(SuggestionRequest) (SuggestionEndpoint, bool)

	mu           sync.Mutex
	cacheGen     uint64
	lru          *list.List
	entries      map[string]*list.Element
	flights      map[string]*suggestionFlight
	modelFlights map[string]*suggestionFlight
	gateways     map[string]*suggestionGatewayState
	sf           singleflight.Group
	modelsSF     singleflight.Group
}

// ClearCache drops all cached reply suggestions and per-gateway discovered
// capability state so updated settings take effect immediately across all
// open sessions.
func (p *Predictor) ClearCache() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cacheGen++
	p.lru.Init()
	clear(p.entries)
	clear(p.gateways)
	for key, fc := range p.flights {
		delete(p.flights, key)
		p.sf.Forget(key)
		fc.cancel()
	}
	for origin, mf := range p.modelFlights {
		delete(p.modelFlights, origin)
		p.modelsSF.Forget(origin)
		mf.cancel()
	}
}

func noSuggestionRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewPredictor returns a Predictor backed by client (or a default 10s HTTP client
// when client is nil). Redirects are disabled so credentials are never forwarded
// to another origin.
func NewPredictor(client *http.Client) *Predictor {
	var c *http.Client
	if client == nil {
		c = &http.Client{
			Timeout:       replySuggestionTimeout,
			CheckRedirect: noSuggestionRedirect,
		}
	} else {
		copied := *client
		if copied.CheckRedirect == nil {
			copied.CheckRedirect = noSuggestionRedirect
		}
		c = &copied
	}
	return &Predictor{
		client:         c,
		timeout:        replySuggestionTimeout,
		modelsTimeout:  replySuggestionModelsTimeout,
		modelsCacheTTL: replySuggestionModelsCacheTTL,
		cacheCap:       replySuggestionCacheCap,
		cacheTTL:       replySuggestionCacheTTL,
		now:            time.Now,
		resolve:        ResolveSuggestionEndpointForRequest,
		lru:            list.New(),
		entries:        make(map[string]*list.Element),
		flights:        make(map[string]*suggestionFlight),
		modelFlights:   make(map[string]*suggestionFlight),
		gateways:       make(map[string]*suggestionGatewayState),
	}
}

func (p *Predictor) gatewayStateLocked(origin string) *suggestionGatewayState {
	if p.gateways == nil {
		p.gateways = make(map[string]*suggestionGatewayState)
	}
	if st, ok := p.gateways[origin]; ok {
		return st
	}
	if len(p.gateways) >= replySuggestionGatewayCap {
		now := p.now()
		evictKey := ""
		for k, st := range p.gateways {
			if evictKey == "" {
				evictKey = k
			}
			if !st.modelsCheckedAt.IsZero() && !now.Before(st.modelsCheckedAt.Add(p.modelsCacheTTL)) {
				evictKey = k
				break
			}
		}
		if evictKey != "" {
			delete(p.gateways, evictKey)
		}
	}
	st := &suggestionGatewayState{}
	p.gateways[origin] = st
	return st
}

func (p *Predictor) gatewayNoThinking(origin string) bool {
	if origin == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.gateways[origin]; st != nil {
		return st.noThinking
	}
	return false
}

func (p *Predictor) markGatewayNoThinking(origin string) {
	if origin == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.gatewayStateLocked(origin)
	st.noThinking = true
}

func (p *Predictor) markFastModelUnusable(rawURL, modelID string) {
	origin := suggestionEndpointOrigin(rawURL)
	if origin == "" || modelID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.gatewayStateLocked(origin)
	if st.unusableModels == nil {
		st.unusableModels = map[string]bool{}
	}
	st.unusableModels[modelID] = true
}

func (p *Predictor) discoverFastModel(ctx context.Context, ep SuggestionEndpoint) string {
	modelsURL, origin, ok := modelsURLFromEndpoint(ep.URL)
	if !ok || origin == "" {
		return ""
	}
	now := p.now()
	p.mu.Lock()
	if st := p.gateways[origin]; st != nil && !st.modelsCheckedAt.IsZero() && now.Before(st.modelsCheckedAt.Add(p.modelsCacheTTL)) {
		selected := pickUsableFastModel(st)
		p.mu.Unlock()
		return selected
	}
	gen := p.cacheGen
	if p.modelFlights == nil {
		p.modelFlights = make(map[string]*suggestionFlight)
	}
	mf := p.modelFlights[origin]
	if mf == nil {
		timeout := p.modelsTimeout
		if timeout <= 0 {
			timeout = replySuggestionModelsTimeout
		}
		fetchCtx, cancel := context.WithTimeout(context.Background(), timeout)
		mf = &suggestionFlight{ctx: fetchCtx, cancel: cancel}
		p.modelFlights[origin] = mf
	}
	ch := p.modelsSF.DoChan(origin, func() (any, error) {
		fastModels := p.fetchGatewayFastModels(mf.ctx, modelsURL, ep)
		p.mu.Lock()
		if p.modelFlights[origin] == mf {
			delete(p.modelFlights, origin)
			p.modelsSF.Forget(origin)
		}
		var selected string
		if p.cacheGen == gen {
			st := p.gatewayStateLocked(origin)
			st.modelsCheckedAt = p.now()
			st.fastModels = fastModels
			st.unusableModels = nil
			selected = pickUsableFastModel(st)
		}
		p.mu.Unlock()
		mf.cancel()
		return selected, nil
	})
	p.mu.Unlock()

	select {
	case res := <-ch:
		if s, ok := res.Val.(string); ok {
			return s
		}
		return ""
	case <-ctx.Done():
		return ""
	}
}

func (p *Predictor) fetchGatewayFastModels(ctx context.Context, modelsURL string, ep SuggestionEndpoint) []string {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return nil
	}
	applySuggestionAuthHeaders(httpReq.Header, ep)

	modelsClient := *p.client
	modelsClient.Timeout = 0
	modelsClient.CheckRedirect = noSuggestionRedirect

	resp, err := modelsClient.Do(httpReq)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, replySuggestionMaxModelsBytes))
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}

	ids, err := parseGatewayModelIDs(respBytes)
	if err != nil {
		return nil
	}
	return selectRankedFastModels(ids)
}

// ListModels queries GET .../models on ep with no redirects and a 256 KiB cap,
// sorting fast-tier chat models first and returning the recommended model
// (best fast model if present, otherwise first model, or "" when empty).
func (p *Predictor) ListModels(ctx context.Context, ep SuggestionEndpoint, timeout time.Duration) ([]string, string, error) {
	if p == nil {
		return nil, "", errors.New("predictor unavailable")
	}
	modelsURL, _, ok := modelsURLFromEndpoint(ep.URL)
	if !ok {
		return nil, "", errors.New("接口地址（Base URL）无效")
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("构造网关模型列表请求失败：%s", redactSuggestionEndpointSecrets(err.Error(), ep))
	}
	applySuggestionAuthHeaders(httpReq.Header, ep)

	modelsClient := *p.client
	modelsClient.Timeout = 0
	modelsClient.CheckRedirect = noSuggestionRedirect

	resp, err := modelsClient.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return nil, "", errors.New("读取模型列表超时")
		}
		if errors.Is(err, context.Canceled) {
			return nil, "", err
		}
		return nil, "", fmt.Errorf("请求网关模型列表失败：%s", redactSuggestionEndpointSecrets(err.Error(), ep))
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, replySuggestionMaxModelsBytes))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return nil, "", errors.New("读取模型列表超时")
		}
		if errors.Is(err, context.Canceled) {
			return nil, "", err
		}
		return nil, "", fmt.Errorf("读取模型列表响应失败：%s", redactSuggestionEndpointSecrets(err.Error(), ep))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", formatSuggestionUpstreamError(resp.StatusCode, respBytes, ep)
	}

	ids, err := parseGatewayModelIDs(respBytes)
	if err != nil {
		return nil, "", errors.New("网关模型列表返回非法的 JSON 格式")
	}
	models := rankGatewayModels(ids)
	recommended := ""
	if len(models) > 0 {
		recommended = models[0]
	}
	return models, recommended, nil
}

var testSuggestionTurns = []SuggestionTurn{
	{Role: "user", Text: "请帮我修复分页接口在最后一页重复返回数据的问题"},
	{Role: "assistant", Text: "已修复分页游标边界并补充了单元测试。需要我现在运行全部测试并提交变更吗？"},
}

// TestEndpoint runs one live prediction request against ep using a fixed 2-turn
// sample conversation (without reading/writing the suggestion cache or running
// /v1/models auto-discovery) and returns the sanitized suggestion and latency.
func (p *Predictor) TestEndpoint(ctx context.Context, ep SuggestionEndpoint) (string, int64, error) {
	if p == nil {
		return "", 0, errors.New("predictor unavailable")
	}
	if ep.Kind != "anthropic" && ep.Kind != "openai" {
		return "", 0, errors.New("接口协议必须为 anthropic 或 openai")
	}
	if _, _, ok := parseNormalizedSuggestionURL(ep.URL); !ok {
		return "", 0, errors.New("接口地址（Base URL）无效")
	}
	if strings.TrimSpace(ep.Model) == "" {
		return "", 0, errors.New("请填写模型名称")
	}
	if strings.TrimSpace(ep.APIKey) == "" && strings.TrimSpace(ep.AuthToken) == "" {
		return "", 0, errors.New("缺少密钥（API Key / Token）")
	}
	excerpt := BuildSuggestionExcerpt(testSuggestionTurns)
	timeout := p.timeout
	if timeout <= 0 {
		timeout = replySuggestionTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := p.now()
	raw, err := p.callEndpoint(callCtx, ep, excerpt)
	latencyMs := p.now().Sub(start).Milliseconds()
	if latencyMs < 0 {
		latencyMs = 0
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return "", latencyMs, errors.New("测试请求超时")
		}
		return "", latencyMs, err
	}
	return sanitizeEndpointReplySuggestion(raw, ep), latencyMs, nil
}

func (p *Predictor) cacheGetLocked(key string, now time.Time) (string, bool) {
	el, ok := p.entries[key]
	if !ok {
		return "", false
	}
	ent := el.Value.(*suggestionCacheEntry)
	if !now.Before(ent.expiresAt) {
		p.lru.Remove(el)
		delete(p.entries, key)
		return "", false
	}
	p.lru.MoveToFront(el)
	return ent.value, true
}

func (p *Predictor) cachePutLocked(key, value string, now time.Time) {
	if key == "" || p.cacheCap <= 0 {
		return
	}
	if el, ok := p.entries[key]; ok {
		ent := el.Value.(*suggestionCacheEntry)
		ent.value = value
		ent.expiresAt = now.Add(p.cacheTTL)
		p.lru.MoveToFront(el)
		return
	}
	if p.lru.Len() >= p.cacheCap {
		if back := p.lru.Back(); back != nil {
			ent := back.Value.(*suggestionCacheEntry)
			p.lru.Remove(back)
			delete(p.entries, ent.key)
		}
	}
	el := p.lru.PushFront(&suggestionCacheEntry{
		key:       key,
		value:     value,
		expiresAt: now.Add(p.cacheTTL),
	})
	p.entries[key] = el
}

// Suggest returns a sanitized next-reply suggestion for req, or "" if disabled,
// ineligible, unconfigured, canceled, or rejected by the sanitizer.
func (p *Predictor) Suggest(ctx context.Context, req SuggestionRequest) string {
	if p == nil || ReplySuggestionDisabled() || ctx.Err() != nil {
		return ""
	}
	excerpt := BuildSuggestionExcerpt(req.Turns)
	if excerpt == "" {
		return ""
	}
	key := req.CacheKey
	if key == "" {
		val, _ := p.execute(ctx, req, excerpt)
		return val
	}

	now := p.now()
	p.mu.Lock()
	if cached, ok := p.cacheGetLocked(key, now); ok {
		p.mu.Unlock()
		return cached
	}
	gen := p.cacheGen
	fc := p.flights[key]
	if fc == nil {
		callCtx, cancel := context.WithTimeout(context.Background(), p.timeout)
		fc = &suggestionFlight{ctx: callCtx, cancel: cancel}
		p.flights[key] = fc
	}
	ch := p.sf.DoChan(key, func() (any, error) {
		val, cacheable := p.execute(fc.ctx, req, excerpt)
		p.mu.Lock()
		if p.flights[key] == fc {
			delete(p.flights, key)
			p.sf.Forget(key)
		}
		if cacheable && p.cacheGen == gen {
			p.cachePutLocked(key, val, p.now())
		}
		p.mu.Unlock()
		fc.cancel()
		return val, nil
	})
	p.mu.Unlock()

	select {
	case res := <-ch:
		if s, ok := res.Val.(string); ok {
			return s
		}
		return ""
	case <-ctx.Done():
		// Keep the bounded (<= p.timeout) singleflight running in the background
		// so transient client aborts (e.g. rapid tab switches or AbortController
		// resets) still populate the LRU cache for instant subsequent hits.
		return ""
	}
}

func (p *Predictor) execute(ctx context.Context, req SuggestionRequest, excerpt string) (val string, cacheable bool) {
	var ep SuggestionEndpoint
	if req.OverrideEndpoint != nil {
		ep = *req.OverrideEndpoint
	} else {
		var ok bool
		ep, ok = p.resolve(req)
		if !ok {
			return "", true
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	if req.OverrideEndpoint == nil && !isOfficialSuggestionEndpoint(ep) && !isFastSuggestionModelName(ep.Model) {
		if fastModel := p.discoverFastModel(callCtx, ep); fastModel != "" && fastModel != ep.Model {
			fastEP := ep
			fastEP.Model = fastModel
			raw, err := p.callEndpoint(callCtx, fastEP, excerpt)
			if err == nil && strings.TrimSpace(raw) != "" {
				return sanitizeEndpointReplySuggestion(raw, fastEP), true
			}
			if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
				return "", false
			}
			p.markFastModelUnusable(ep.URL, fastModel)
			if callCtx.Err() != nil {
				return "", false
			}
		}
	}

	raw, err := p.callEndpoint(callCtx, ep, excerpt)
	if err != nil {
		return "", false
	}
	return sanitizeEndpointReplySuggestion(raw, ep), true
}

func applySuggestionAuthHeaders(h http.Header, ep SuggestionEndpoint) {
	switch ep.Kind {
	case "anthropic":
		h.Set("anthropic-version", "2023-06-01")
		if ep.APIKey != "" {
			h.Set("x-api-key", ep.APIKey)
		}
		if ep.AuthToken != "" {
			h.Set("Authorization", "Bearer "+ep.AuthToken)
		}
	case "openai":
		if ep.APIKey != "" {
			h.Set("Authorization", "Bearer "+ep.APIKey)
		}
	}
}

func (p *Predictor) callEndpoint(ctx context.Context, ep SuggestionEndpoint, excerpt string) (string, error) {
	if ep.Kind == "anthropic" {
		origin := suggestionEndpointOrigin(ep.URL)
		useThinking := !p.gatewayNoThinking(origin)
		raw, status, err := p.doEndpointCall(ctx, ep, excerpt, useThinking)
		if err != nil && useThinking && status == http.StatusBadRequest && ctx.Err() == nil {
			retryRaw, retryStatus, retryErr := p.doEndpointCall(ctx, ep, excerpt, false)
			if retryErr == nil || retryStatus != http.StatusBadRequest {
				if origin != "" {
					p.markGatewayNoThinking(origin)
				}
			}
			return retryRaw, retryErr
		}
		return raw, err
	}
	raw, _, err := p.doEndpointCall(ctx, ep, excerpt, false)
	return raw, err
}

func (p *Predictor) doEndpointCall(ctx context.Context, ep SuggestionEndpoint, excerpt string, disableThinking bool) (string, int, error) {
	var payload []byte
	var err error
	switch ep.Kind {
	case "anthropic":
		body := struct {
			Model       string                  `json:"model"`
			MaxTokens   int                     `json:"max_tokens"`
			Temperature float64                 `json:"temperature"`
			Thinking    *anthropicThinkingParam `json:"thinking,omitempty"`
			System      string                  `json:"system"`
			Messages    []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}{
			Model:       ep.Model,
			MaxTokens:   replySuggestionMaxTokens,
			Temperature: replySuggestionTemperature,
			System:      replySuggestionSystemPrompt,
			Messages: []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			}{
				{Role: "user", Content: excerpt},
			},
		}
		if disableThinking {
			body.Thinking = &anthropicThinkingParam{Type: "disabled"}
		}
		payload, err = json.Marshal(body)
	case "openai":
		body := struct {
			Model       string  `json:"model"`
			MaxTokens   int     `json:"max_tokens"`
			Temperature float64 `json:"temperature"`
			Messages    []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}{
			Model:       ep.Model,
			MaxTokens:   replySuggestionMaxTokens,
			Temperature: replySuggestionTemperature,
			Messages: []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			}{
				{Role: "system", Content: replySuggestionSystemPrompt},
				{Role: "user", Content: excerpt},
			},
		}
		payload, err = json.Marshal(body)
	default:
		return "", 0, errors.New("unsupported suggestion endpoint kind")
	}
	if err != nil {
		return "", 0, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.URL, bytes.NewReader(payload))
	if err != nil {
		return "", 0, fmt.Errorf("构造模型请求失败：%s", redactSuggestionEndpointSecrets(err.Error(), ep))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	applySuggestionAuthHeaders(httpReq.Header, ep)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", 0, err
		}
		return "", 0, fmt.Errorf("请求模型接口失败：%s", redactSuggestionEndpointSecrets(err.Error(), ep))
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, replySuggestionMaxResponseBytes))
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", resp.StatusCode, err
		}
		return "", resp.StatusCode, fmt.Errorf("读取模型响应失败：%s", redactSuggestionEndpointSecrets(err.Error(), ep))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", resp.StatusCode, formatSuggestionUpstreamError(resp.StatusCode, respBytes, ep)
	}

	switch ep.Kind {
	case "anthropic":
		var parsed struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return "", resp.StatusCode, err
		}
		var out strings.Builder
		for _, blk := range parsed.Content {
			if blk.Type == "text" && blk.Text != "" {
				out.WriteString(blk.Text)
			}
		}
		return out.String(), resp.StatusCode, nil
	case "openai":
		var parsed struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return "", resp.StatusCode, err
		}
		if len(parsed.Choices) == 0 {
			return "", resp.StatusCode, nil
		}
		return parsed.Choices[0].Message.Content, resp.StatusCode, nil
	default:
		return "", resp.StatusCode, nil
	}
}
