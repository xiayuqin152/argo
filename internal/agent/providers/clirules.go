package providers

import (
	"bytes"
	"cmp"
	"container/list"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/perfmode"
)

// CLIRuleSet is the declarative rule table extensions contribute via
// cli_rules.json so Argo can classify external CLI calls, read declared waits,
// track ephemeral test environments, parse instance-command transcripts, and
// extract build/lane metadata without hardcoding any vendor or internal CLI.
type CLIRuleSet struct {
	CLIs             []CLIDef           `json:"clis,omitempty"`
	EphemeralEnvs    []EphemeralEnvRule `json:"ephemeral_envs,omitempty"`
	InstanceCommands []InstanceCmdRule  `json:"instance_commands,omitempty"`
	SCMBuilds        []SCMBuildRule     `json:"scm_builds,omitempty"`
	Lanes            []LaneRule         `json:"lanes,omitempty"`
}

// CLIDef classifies one external CLI binary's subcommands and declared waits.
type CLIDef struct {
	Binary       string            `json:"binary"`
	ValueFlags   []string          `json:"value_flags,omitempty"`
	HelpText     string            `json:"help_text,omitempty"`
	DefaultText  string            `json:"default_text,omitempty"`
	BareText     string            `json:"bare_text,omitempty"`
	EffectVerbs  []string          `json:"effect_verbs,omitempty"`
	DeclaredWait *DeclaredWaitRule `json:"declared_wait,omitempty"`
	Rules        []CLISubRule      `json:"rules,omitempty"`
}

// DeclaredWaitRule declares how a CLI communicates its own timeout/wait budget.
type DeclaredWaitRule struct {
	TimeoutFlag     string                    `json:"timeout_flag,omitempty"`
	SubcommandWaits map[string]SubcommandWait `json:"subcommand_waits,omitempty"`
}

// SubcommandWait specifies a subcommand's wait flag and default duration.
type SubcommandWait struct {
	Flag           string `json:"flag,omitempty"`
	DefaultSeconds int    `json:"default_seconds,omitempty"`
}

// CLISubRule matches one subcommand path of a CLI.
type CLISubRule struct {
	Path            []string          `json:"path,omitempty"`
	SubIn           []string          `json:"sub_in,omitempty"`
	SubContains     []string          `json:"sub_contains,omitempty"`
	SubSuffix       string            `json:"sub_suffix,omitempty"`
	SubNot          string            `json:"sub_not,omitempty"`
	Text            string            `json:"text,omitempty"`
	TargetFlag      []string          `json:"target_flag,omitempty"`
	TargetPos       int               `json:"target_pos,omitempty"`
	TargetPosWhen   string            `json:"target_pos_when_sub,omitempty"`
	TargetRegex     string            `json:"target_regex,omitempty"`
	TargetPrefix    string            `json:"target_prefix,omitempty"`
	EnvPrefix       string            `json:"env_prefix,omitempty"`
	IDTrunc         int               `json:"id_trunc,omitempty"`
	External        bool              `json:"external,omitempty"`
	DryRunSuffix    string            `json:"dry_run_suffix,omitempty"`
	ServiceOffset   int               `json:"service_offset,omitempty"`
	APIText         string            `json:"api_text,omitempty"`
	FallbackText    string            `json:"fallback_text,omitempty"`
	Nouns           map[string]string `json:"nouns,omitempty"`
	SearchPrefix    string            `json:"search_prefix,omitempty"`
	SendPrefix      string            `json:"send_prefix,omitempty"`
	WritePrefix     string            `json:"write_prefix,omitempty"`
	ReadPrefix      string            `json:"read_prefix,omitempty"`
}

// EphemeralEnvRule describes a CLI that manages ephemeral test environments.
type EphemeralEnvRule struct {
	Binary      string   `json:"binary"`
	ValueFlags  []string `json:"value_flags,omitempty"`
	Groups      []string `json:"groups,omitempty"`
	RawPrefix   string   `json:"raw_prefix,omitempty"`
	IDFlags     []string `json:"id_flags,omitempty"`
	IDRegex     string   `json:"id_regex,omitempty"`
	URLIDRegex  string   `json:"url_id_regex,omitempty"`
	ServiceFlag string   `json:"service_flag,omitempty"`
	TTLFlag     string   `json:"ttl_flag,omitempty"`
	DeploySubs  []string `json:"deploy_subs,omitempty"`
	ReleaseSubs []string `json:"release_subs,omitempty"`
	RenewSubs   []string `json:"renew_subs,omitempty"`
	PressGroup  string   `json:"press_group,omitempty"`
	PressSub    string   `json:"press_sub,omitempty"`
}

// InstanceCmdRule describes a remote instance command shape inside Claude transcripts.
type InstanceCmdRule struct {
	QuickTokens []string `json:"quick_tokens,omitempty"`
	MatchRegex  string   `json:"match_regex"`
	JobFlag     string   `json:"job_flag,omitempty"`
	RegionFlag  string   `json:"region_flag,omitempty"`
	CommandFlag string   `json:"command_flag,omitempty"`
}

// SCMBuildRule extracts submitted remote builds from shell commands.
type SCMBuildRule struct {
	Binary      string   `json:"binary"`
	ValueFlags  []string `json:"value_flags,omitempty"`
	Path        []string `json:"path,omitempty"`
	RepoPos     int      `json:"repo_pos"`
	BranchFlags []string `json:"branch_flags,omitempty"`
	TypeFlags   []string `json:"type_flags,omitempty"`
	SiteFlags   []string `json:"site_flags,omitempty"`
	DefaultType string   `json:"default_type,omitempty"`
}

// LaneRule extracts environment lanes read by log commands.
type LaneRule struct {
	Binary     string   `json:"binary"`
	QuickToken string   `json:"quick_token,omitempty"`
	ValueFlags []string `json:"value_flags,omitempty"`
	Path       []string `json:"path,omitempty"`
	EnvFlag    string   `json:"env_flag"`
	EnvRegex   string   `json:"env_regex"`
	PSMPos     int      `json:"psm_pos"`
}

type compiledCLI struct {
	def        CLIDef
	valueFlags map[string]bool
	regexes    []*regexp.Regexp
}

type compiledEphemeral struct {
	rule       EphemeralEnvRule
	binary     []byte
	valueFlags map[string]bool
	idRE       *regexp.Regexp
	urlIDRE    *regexp.Regexp
}

type compiledInstanceCmd struct {
	rule        InstanceCmdRule
	quickTokens [][]byte
	matchRE     *regexp.Regexp
	flagRE      *regexp.Regexp
	cmdRE       *regexp.Regexp
}

type compiledLane struct {
	rule       LaneRule
	valueFlags map[string]bool
	envRE      *regexp.Regexp
}

type compiledBuild struct {
	rule       SCMBuildRule
	valueFlags map[string]bool
}

type compiledRuleStore struct {
	clis      map[string]compiledCLI
	ephemeral []compiledEphemeral
	instances []compiledInstanceCmd
	builds    []compiledBuild
	lanes     []compiledLane
}

var (
	cliRulesMu    sync.RWMutex
	cliRulesState = compiledRuleStore{clis: map[string]compiledCLI{}}
	cliRulesGen   uint64

	clirulesToolResultNeedle          = []byte(`"tool_result"`)
	clirulesPersistedOutputPathNeedle = []byte(`"persistedOutputPath"`)
	clirulesCommandKeyNeedle          = []byte(`"command"`)
)

func toFlagSet(flags []string) map[string]bool {
	m := make(map[string]bool, len(flags))
	for _, f := range flags {
		m[f] = true
	}
	return m
}

// RegisterCLIRules merges one extension's declarative CLI rules into the
// provider registry. Safe for concurrent calls.
func RegisterCLIRules(set CLIRuleSet) {
	cliRulesMu.Lock()
	defer cliRulesMu.Unlock()
	for _, c := range set.CLIs {
		if c.Binary == "" {
			continue
		}
		cc := compiledCLI{def: c, valueFlags: toFlagSet(c.ValueFlags), regexes: make([]*regexp.Regexp, len(c.Rules))}
		for i, r := range c.Rules {
			if r.TargetRegex != "" {
				cc.regexes[i], _ = regexp.Compile(r.TargetRegex)
			}
		}
		cliRulesState.clis[c.Binary] = cc
	}
	for _, e := range set.EphemeralEnvs {
		if e.Binary == "" {
			continue
		}
		ce := compiledEphemeral{rule: e, binary: []byte(e.Binary), valueFlags: toFlagSet(e.ValueFlags)}
		if e.IDRegex != "" {
			ce.idRE, _ = regexp.Compile(e.IDRegex)
		}
		if e.URLIDRegex != "" {
			ce.urlIDRE, _ = regexp.Compile(e.URLIDRegex)
		}
		cliRulesState.ephemeral = append(cliRulesState.ephemeral, ce)
	}
	for _, ic := range set.InstanceCommands {
		if ic.MatchRegex == "" {
			continue
		}
		re, err := regexp.Compile(ic.MatchRegex)
		if err != nil {
			continue
		}
		jobF := cmp.Or(ic.JobFlag, "job-id")
		regF := cmp.Or(ic.RegionFlag, "region")
		cmdF := cmp.Or(ic.CommandFlag, "command")
		flagRE, _ := regexp.Compile(`--(` + regexp.QuoteMeta(jobF) + `|` + regexp.QuoteMeta(regF) + `)(?:=|\s+)([^\s;|&]+)`)
		cmdRE, _ := regexp.Compile(`--` + regexp.QuoteMeta(cmdF) + `(?:=|\s+)`)
		qt := make([][]byte, len(ic.QuickTokens))
		for i, tok := range ic.QuickTokens {
			qt[i] = []byte(tok)
		}
		cliRulesState.instances = append(cliRulesState.instances, compiledInstanceCmd{
			rule: ic, quickTokens: qt, matchRE: re, flagRE: flagRE, cmdRE: cmdRE,
		})
	}
	for _, b := range set.SCMBuilds {
		if b.Binary == "" {
			continue
		}
		cliRulesState.builds = append(cliRulesState.builds, compiledBuild{rule: b, valueFlags: toFlagSet(b.ValueFlags)})
	}
	for _, l := range set.Lanes {
		if l.Binary == "" || l.EnvRegex == "" {
			continue
		}
		re, err := regexp.Compile(l.EnvRegex)
		if err != nil {
			continue
		}
		cliRulesState.lanes = append(cliRulesState.lanes, compiledLane{rule: l, valueFlags: toFlagSet(l.ValueFlags), envRE: re})
	}
	cliRulesGen++
}

// ClearCLIRules resets all registered declarative CLI rules (primarily for tests).
func ClearCLIRules() {
	cliRulesMu.Lock()
	cliRulesState = compiledRuleStore{clis: map[string]compiledCLI{}}
	cliRulesGen++
	cliRulesMu.Unlock()

	clirulesInstanceCmdCache.mu.Lock()
	for _, e := range clirulesInstanceCmdCache.byPath {
		e.elem = nil
		e.accountedBytes = 0
	}
	clear(clirulesInstanceCmdCache.byPath)
	clirulesInstanceCmdCache.order.Init()
	clirulesInstanceCmdCache.totalBytes = 0
	clirulesInstanceCmdCache.mu.Unlock()
}

// classifyCLIRule returns a human-readable description and whether the command
// acts on an external service, using extension-registered CLI rules.
func classifyCLIRule(name string, rest []string) (text string, external bool, ok bool) {
	cliRulesMu.RLock()
	cc, found := cliRulesState.clis[name]
	cliRulesMu.RUnlock()
	if !found {
		return "", false, false
	}
	if asksHelp(rest) {
		if cc.def.HelpText != "" {
			return cc.def.HelpText, false, true
		}
		return "看 " + name + " 帮助", false, true
	}
	path := cliPath(rest, cc.valueFlags)
	if len(path) == 0 && cc.def.BareText != "" {
		return cc.def.BareText, false, true
	}
	dry := slices.Contains(rest, "--dry-run")
	for i, r := range cc.def.Rules {
		if !matchSubRule(path, r) {
			continue
		}
		if len(r.Nouns) > 0 {
			return formatNounAction(path, r), false, true
		}
		out := expandRuleTemplate(r.Text, path)
		target := extractRuleTarget(rest, path, r, cc.regexes[i])
		if target != "" {
			out = dotTarget(out, target)
		}
		if r.External {
			if dry && r.DryRunSuffix != "" {
				return out + r.DryRunSuffix, false, true
			}
			return out, !dry, true
		}
		return out, false, true
	}
	if cc.def.DefaultText != "" {
		out := cc.def.DefaultText
		out = strings.ReplaceAll(out, "{{group}}", safeWord(path, 0))
		out = strings.ReplaceAll(out, "{{sub}}", safeWord(path, 1))
		return strings.TrimSpace(out), false, true
	}
	return strings.TrimSpace(name + " " + safeWord(path, 0) + " " + safeWord(path, 1)), false, true
}

func matchSubRule(path []string, r CLISubRule) bool {
	if len(path) < len(r.Path) {
		return false
	}
	for i, want := range r.Path {
		if want != "*" && safeWord(path, i) != want {
			return false
		}
	}
	sub := safeWord(path, len(r.Path))
	if len(r.SubIn) > 0 && !slices.Contains(r.SubIn, sub) {
		return false
	}
	if len(r.SubContains) > 0 {
		matched := false
		for _, w := range path[len(r.Path):] {
			for _, needle := range r.SubContains {
				if strings.Contains(w, needle) {
					matched = true
					break
				}
			}
		}
		if !matched {
			return false
		}
	}
	if r.SubSuffix != "" && !strings.HasSuffix(sub, r.SubSuffix) {
		return false
	}
	if r.SubNot != "" && sub == r.SubNot {
		return false
	}
	return true
}

func expandRuleTemplate(tmpl string, path []string) string {
	out := tmpl
	for i := range 4 {
		out = strings.ReplaceAll(out, "{{path"+strconv.Itoa(i)+"}}", safeWord(path, i))
	}
	return strings.TrimSpace(out)
}

func extractRuleTarget(rest, path []string, r CLISubRule, re *regexp.Regexp) string {
	var raw string
	var matchedFlag string
	for _, flag := range r.TargetFlag {
		if v := flagValue(rest, flag); v != "" {
			raw = v
			matchedFlag = flag
			break
		}
	}
	if raw == "" && r.TargetPos > 0 && len(path) > r.TargetPos {
		if r.TargetPosWhen == "" || safeWord(path, 1) == r.TargetPosWhen {
			raw = path[r.TargetPos]
		}
	}
	if raw == "" {
		return ""
	}
	if re != nil {
		if !re.MatchString(raw) {
			return ""
		}
		if r.TargetPrefix != "" {
			if m := re.FindString(raw); m != "" {
				return r.TargetPrefix + m
			}
		}
	}
	if r.EnvPrefix != "" && matchedFlag == "--env-id" {
		if !envIDRE.MatchString(raw) {
			return ""
		}
		return r.EnvPrefix + raw
	}
	if r.IDTrunc > 0 && matchedFlag != "--psm" {
		if len(raw) > r.IDTrunc {
			raw = raw[:r.IDTrunc]
		}
	}
	if r.TargetPrefix != "" {
		return r.TargetPrefix + raw
	}
	return raw
}

func formatNounAction(path []string, r CLISubRule) string {
	off := r.ServiceOffset
	service := safeWord(path, off)
	if service == "api" && r.APIText != "" {
		return r.APIText
	}
	noun, ok := r.Nouns[service]
	if !ok {
		return cmp.Or(r.FallbackText, service)
	}
	action := strings.TrimPrefix(safeWord(path, off+1), "+")
	if len(path) > off+2 {
		action += " " + safeWord(path, off+2)
	}
	switch {
	case strings.Contains(action, "search"):
		return r.SearchPrefix + noun
	case containsAny(action, "send", "reply", "forward"):
		return r.SendPrefix + noun
	case containsAny(action, "create", "insert", "update", "delete", "upload", "edit", "patch", "write", "add", "remove", "move"):
		return r.WritePrefix + noun
	}
	return r.ReadPrefix + noun
}

func cliRuleDeclaredWait(name string, rest []string) time.Duration {
	cliRulesMu.RLock()
	cc, found := cliRulesState.clis[name]
	cliRulesMu.RUnlock()
	if !found || cc.def.DeclaredWait == nil {
		return 0
	}
	dw := cc.def.DeclaredWait
	var d time.Duration
	if dw.TimeoutFlag != "" {
		d = flagDuration(flagValue(rest, dw.TimeoutFlag))
	}
	if len(dw.SubcommandWaits) > 0 {
		path := cliPath(rest, cc.valueFlags)
		for sub, sw := range dw.SubcommandWaits {
			if slices.Contains(path, sub) {
				wait := time.Duration(sw.DefaultSeconds) * time.Second
				if sw.Flag != "" {
					if v := flagValue(rest, sw.Flag); v != "" {
						wait = flagDuration(v)
					}
				}
				d = max(d, wait)
			}
		}
	}
	return d
}

func cliRuleEffect(name string, rest []string) effect {
	if text, external, ok := classifyCLIRule(name, rest); ok && external {
		return effect{effectExternal, text}
	}
	cliRulesMu.RLock()
	cc, found := cliRulesState.clis[name]
	cliRulesMu.RUnlock()
	if !found || len(cc.def.EffectVerbs) == 0 {
		return effect{}
	}
	if slices.Contains(rest, "--dry-run") {
		return effect{}
	}
	words := args(rest)
	if len(words) < 2 {
		return effect{}
	}
	for _, w := range words[1:] {
		for _, verb := range cc.def.EffectVerbs {
			if w == verb || strings.HasPrefix(w, verb+"-") || strings.HasSuffix(w, "-"+verb) {
				return effect{effectExternal, name + " " + words[0] + " " + w}
			}
		}
	}
	return effect{}
}

// ---------- Declarative ephemeral environment tracking ----------

type ephemeralOp struct {
	Op     string
	Envs   []string
	DryRun bool
	TTL    int
}

type ephemeralCall struct {
	ops []ephemeralOp
	at  time.Time
}

func ephemeralOps(command string) []ephemeralOp {
	cliRulesMu.RLock()
	rules := cliRulesState.ephemeral
	cliRulesMu.RUnlock()
	if len(rules) == 0 {
		return nil
	}
	matched := false
	for _, r := range rules {
		if strings.Contains(command, r.rule.Binary) {
			matched = true
			break
		}
	}
	if !matched {
		return nil
	}
	command = strings.ReplaceAll(command, "\\\n", " ")
	var ops []ephemeralOp
	for _, line := range strings.Split(command, "\n") {
		for _, segment := range splitCommands(line) {
			words := shellWords(segment)
			for i, w := range words {
				base := filepath.Base(w)
				for _, r := range rules {
					if base == r.rule.Binary {
						if op, ok := parseEphemeralOp(words[i+1:], r); ok {
							ops = append(ops, op)
						}
						break
					}
				}
			}
		}
	}
	return ops
}

func ephemeralOutputCandidate(prefix []byte) bool {
	cliRulesMu.RLock()
	rules := cliRulesState.ephemeral
	cliRulesMu.RUnlock()
	for _, r := range rules {
		if bytes.Contains(prefix, r.binary) {
			return true
		}
	}
	return false
}

func parseEphemeralOp(words []string, ce compiledEphemeral) (ephemeralOp, bool) {
	i := 0
	for i < len(words) && strings.HasPrefix(words[i], "-") {
		if ce.valueFlags[words[i]] {
			i++
		}
		i++
	}
	if i+1 >= len(words) {
		return ephemeralOp{}, false
	}
	group, name, rest := words[i], words[i+1], words[i+2:]
	if len(ce.rule.Groups) > 0 && !slices.Contains(ce.rule.Groups, group) {
		return ephemeralOp{}, false
	}
	if group == "raw" && ce.rule.RawPrefix != "" {
		if name != "run" || len(rest) == 0 || !strings.HasPrefix(rest[0], ce.rule.RawPrefix) {
			return ephemeralOp{}, false
		}
		name = "query-env"
	}
	op := ephemeralOp{Op: "other"}
	pass := ""
	service := false
	for j := 0; j < len(rest); j++ {
		w := rest[j]
		key, value, inline := strings.Cut(w, "=")
		if !inline && j+1 < len(rest) {
			value = rest[j+1]
		}
		switch {
		case w == "--" && j+1 < len(rest) && !strings.HasPrefix(rest[j+1], "-") && pass == "":
			pass = rest[j+1]
		case slices.Contains(ce.rule.IDFlags, key):
			if ce.urlIDRE != nil {
				if m := ce.urlIDRE.FindStringSubmatch(value); m != nil {
					value = m[1]
				}
			}
			if ce.idRE == nil || ce.idRE.MatchString(value) {
				op.Envs = append(op.Envs, value)
			}
		case w == "--help" || w == "-h":
			return ephemeralOp{}, false
		case w == "--dry-run":
			op.DryRun = true
		case ce.rule.ServiceFlag != "" && key == ce.rule.ServiceFlag:
			service = true
		case ce.rule.TTLFlag != "" && key == ce.rule.TTLFlag:
			op.TTL, _ = strconv.Atoi(value)
		}
	}
	compound := name
	if pass != "" {
		compound = name + ":" + pass
	}
	switch {
	case slices.Contains(ce.rule.DeploySubs, name) || slices.Contains(ce.rule.DeploySubs, compound):
		op.Op = "deploy"
	case slices.Contains(ce.rule.ReleaseSubs, name) || (!service && slices.Contains(ce.rule.ReleaseSubs, compound)):
		op.Op = "release"
	case slices.Contains(ce.rule.RenewSubs, name) || slices.Contains(ce.rule.RenewSubs, compound):
		op.Op = "renew"
	case ce.rule.PressGroup != "" && group == ce.rule.PressGroup && name == ce.rule.PressSub && pass == "":
		op.Op = "press"
	}
	return op, true
}

func noteEphemeralEnv(a *model.Agent, call ephemeralCall, output string, failed bool, end time.Time) {
	objects := decodeLineJSONObjects(clipEphemeralOutput(output))
	readings := readEphemeralReadings(objects)
	outFailed := failed || ephemeralOutputFailed(objects)
	for _, op := range call.ops {
		for _, id := range op.Envs {
			e := model.EphemeralEnv{ID: id, Seen: end}
			switch op.Op {
			case "release":
				if !op.DryRun && !outFailed {
					e.Released = true
				}
			case "renew":
				if !op.DryRun && !outFailed {
					e.Renewed = true
				}
			case "press":
				if !op.DryRun && !outFailed && op.TTL > 0 && !call.at.IsZero() {
					e.PressUntil = call.at.Add(time.Duration(op.TTL) * time.Minute)
				}
			}
			a.NoteEphemeralEnv(e)
		}
		if (op.Op == "deploy" || op.Op == "renew") && !op.DryRun && !outFailed {
			a.EphemeralDeployed = true
		}
		if op.Op == "deploy" && !op.DryRun && !outFailed {
			for _, r := range readings {
				if r.id != "" {
					a.NoteEphemeralEnv(model.EphemeralEnv{ID: r.id, Deployed: true, Seen: end})
				}
			}
		}
	}
	for _, r := range readings {
		e := model.EphemeralEnv{ID: r.id, Expired: r.expired, Seen: end}
		if !r.expires.IsZero() {
			e.ExpiresAt = r.expires
			e.QueriedAt = end
			if !r.now.IsZero() {
				e.QueriedAt = r.now
			}
		}
		a.NoteEphemeralEnv(e)
	}
}

type ephemeralReading struct {
	id      string
	expires time.Time
	now     time.Time
	expired bool
}

func readEphemeralReadings(objects []object) []ephemeralReading {
	var out []ephemeralReading
	for _, o := range objects {
		data := obj(o["data"])
		if data == nil || str(o["status"]) == "error" {
			continue
		}
		if r, ok := readEphemeralObject(data); ok {
			out = append(out, r)
		}
		if inner := obj(nested(data, "response", "data")); inner != nil {
			if r, ok := readEphemeralObject(inner); ok {
				if r.id == "" {
					r.id = ephemeralIDOf(data)
				}
				if r.id != "" {
					out = append(out, r)
				}
			}
		}
	}
	return out
}

var genericEnvIDRE = regexp.MustCompile(`^[0-9]{3,12}$`)

func ephemeralIDOf(o object) string {
	for _, k := range []string{"env_id", "env_task_id"} {
		if v := strings.TrimSpace(scalarString(o[k])); genericEnvIDRE.MatchString(v) {
			return v
		}
	}
	return ""
}

func scalarString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case json.Number:
		return x.String()
	}
	return ""
}

func readEphemeralObject(o object) (ephemeralReading, bool) {
	r := ephemeralReading{id: ephemeralIDOf(o)}
	if b, ok := o["is_expired"].(bool); ok {
		r.expired = b
	}
	for _, k := range []string{"expiration_time", "release_time"} {
		if t, ok := parseUTCTime(str(o[k])); ok {
			r.expires = t
			break
		}
	}
	if t, ok := parseUTCTime(str(o["now"])); ok {
		r.now = t
	}
	if r.expires.IsZero() && !r.now.IsZero() {
		if sec, ok := o["remaining_seconds"].(float64); ok {
			r.expires = r.now.Add(time.Duration(sec) * time.Second)
		}
	}
	return r, r.id != "" || !r.expires.IsZero()
}

func parseUTCTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func decodeLineJSONObjects(s string) []object {
	var out []object
	for i := 0; i < len(s); {
		if s[i] == '{' && (i == 0 || s[i-1] == '\n') {
			dec := json.NewDecoder(strings.NewReader(s[i:]))
			var o object
			if err := dec.Decode(&o); err == nil && o != nil {
				out = append(out, o)
				i += int(dec.InputOffset())
				continue
			}
		}
		nl := strings.IndexByte(s[i:], '\n')
		if nl < 0 {
			break
		}
		i += nl + 1
	}
	return out
}

func ephemeralOutputFailed(objects []object) bool {
	for _, o := range objects {
		if str(o["status"]) == "error" || o["error"] != nil {
			return true
		}
	}
	return false
}

func clipEphemeralOutput(s string) string {
	const limit = 256 << 10
	if len(s) <= limit {
		return s
	}
	return s[len(s)-limit:]
}

// ---------- Generic Instance Command Reader (replaces sdpcommands.go) ----------

// InstanceCommand is one remote instance command call read from a transcript.
type InstanceCommand struct {
	ID         string    `json:"id"`
	At         time.Time `json:"at"`
	Bash       string    `json:"bash"`
	Command    string    `json:"command,omitempty"`
	JobID      string    `json:"jobId,omitempty"`
	Region     string    `json:"region,omitempty"`
	State      string    `json:"state"` // ok, error, action, text, running
	Code       string    `json:"code,omitempty"`
	Message    string    `json:"message,omitempty"`
	DurationMs int64     `json:"durationMs,omitempty"`
	Output     string    `json:"output"`
	Raw        string    `json:"raw"`
	Truncated  bool      `json:"truncated,omitempty"`
	Omitted    bool      `json:"omitted,omitempty"`
	Masked     bool      `json:"masked,omitempty"`
}

// MaxCommandOutput bounds one result read from a tool-results file.
const MaxCommandOutput = 1 << 20

type clirulesPendingInstanceCmd struct {
	idx    int
	needle []byte // quoted JSON literal `"id"` for plain ASCII IDs; nil means wildcard fallback
}

type clirulesInstanceCmdCacheEntry struct {
	mu              sync.Mutex
	path            string        // immutable key in byPath
	elem            *list.Element // guarded by clirulesInstanceCmdCache.mu; nil once evicted/cleared
	accountedBytes  int64         // bytes counted in totalBytes, guarded by clirulesInstanceCmdCache.mu
	rulesGen        uint64
	file            jsonlFile
	pending         map[string]clirulesPendingInstanceCmd
	pendingWildcard int
	out             []InstanceCommand
	toolResultsDir  string
	cachedBytes     int64
}

const (
	defaultCLIRulesMaxInstanceCmdEntries = 1024
	ecoCLIRulesMaxInstanceCmdEntries     = 128
	defaultCLIRulesMaxInstanceCmdBytes   = int64(256 << 20)
	ecoCLIRulesMaxInstanceCmdBytes       = int64(64 << 20)
)

var (
	clirulesMaxInstanceCmdCacheEntries = defaultCLIRulesMaxInstanceCmdEntries
	clirulesMaxInstanceCmdCacheBytes   = defaultCLIRulesMaxInstanceCmdBytes
)

func effectiveCLIRulesMaxInstanceCmdCacheEntries() int {
	if clirulesMaxInstanceCmdCacheEntries == defaultCLIRulesMaxInstanceCmdEntries {
		return perfmode.Pick(defaultCLIRulesMaxInstanceCmdEntries, ecoCLIRulesMaxInstanceCmdEntries)
	}
	return clirulesMaxInstanceCmdCacheEntries
}

func effectiveCLIRulesMaxInstanceCmdCacheBytes() int64 {
	if clirulesMaxInstanceCmdCacheBytes == defaultCLIRulesMaxInstanceCmdBytes {
		return perfmode.Pick(defaultCLIRulesMaxInstanceCmdBytes, ecoCLIRulesMaxInstanceCmdBytes)
	}
	return clirulesMaxInstanceCmdCacheBytes
}

var clirulesInstanceCmdCache = struct {
	mu         sync.Mutex
	byPath     map[string]*clirulesInstanceCmdCacheEntry
	order      list.List // MRU at Front, LRU at Back
	totalBytes int64
}{byPath: map[string]*clirulesInstanceCmdCacheEntry{}}

func clirulesEvictInstanceCmdCacheLocked(keep *clirulesInstanceCmdCacheEntry) {
	maxEntries := effectiveCLIRulesMaxInstanceCmdCacheEntries()
	if maxEntries < 1 {
		maxEntries = 1
	}
	maxBytes := effectiveCLIRulesMaxInstanceCmdCacheBytes()
	if maxBytes < 0 {
		maxBytes = 0
	}
	for len(clirulesInstanceCmdCache.byPath) > maxEntries || clirulesInstanceCmdCache.totalBytes > maxBytes {
		victim := clirulesInstanceCmdCache.order.Back()
		if victim == nil {
			break
		}
		ev := victim.Value.(*clirulesInstanceCmdCacheEntry)
		if ev == keep {
			prev := victim.Prev()
			if prev == nil {
				break
			}
			victim = prev
			ev = victim.Value.(*clirulesInstanceCmdCacheEntry)
		}
		clirulesInstanceCmdCache.order.Remove(victim)
		ev.elem = nil
		delete(clirulesInstanceCmdCache.byPath, ev.path)
		clirulesInstanceCmdCache.totalBytes -= ev.accountedBytes
		ev.accountedBytes = 0
	}
}

func (e *clirulesInstanceCmdCacheEntry) reset(path string, gen uint64) {
	e.file = jsonlFile{path: path, maxSize: 32 << 20}
	e.rulesGen = gen
	e.pending = nil
	e.pendingWildcard = 0
	e.out = nil
	e.toolResultsDir = ""
	e.syncCachedBytes(0)
}

func (e *clirulesInstanceCmdCacheEntry) syncCachedBytes(next int64) {
	if next == e.cachedBytes {
		return
	}
	e.cachedBytes = next
	clirulesInstanceCmdCache.mu.Lock()
	if e.elem != nil {
		maxBytes := effectiveCLIRulesMaxInstanceCmdCacheBytes()
		if maxBytes < 0 {
			maxBytes = 0
		}
		if next > maxBytes {
			// A single entry exceeding the whole byte budget is removed rather
			// than flushing every other cached entry and still exceeding the cap.
			clirulesInstanceCmdCache.order.Remove(e.elem)
			e.elem = nil
			delete(clirulesInstanceCmdCache.byPath, e.path)
			clirulesInstanceCmdCache.totalBytes -= e.accountedBytes
			e.accountedBytes = 0
		} else {
			clirulesInstanceCmdCache.totalBytes += next - e.accountedBytes
			e.accountedBytes = next
			clirulesInstanceCmdCache.order.MoveToFront(e.elem)
			if clirulesInstanceCmdCache.totalBytes > maxBytes {
				clirulesEvictInstanceCmdCacheLocked(e)
			}
		}
	}
	clirulesInstanceCmdCache.mu.Unlock()
}

func clirulesInstanceCmdBytes(c InstanceCommand) int64 {
	return int64(len(c.Bash) + len(c.Command) + len(c.Message) + len(c.Output) + len(c.Raw))
}

func clirulesPlainJSONQuotedNeedle(id string) []byte {
	if id == "" {
		return nil
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if b < 0x20 || b > 0x7e || b == '"' || b == '\\' || b == '<' || b == '>' || b == '&' {
			return nil
		}
	}
	needle := make([]byte, len(id)+2)
	needle[0] = '"'
	copy(needle[1:], id)
	needle[len(needle)-1] = '"'
	return needle
}

func clirulesMatchesAnyInstanceRule(line []byte, rules []compiledInstanceCmd) bool {
	for i := range rules {
		ok := true
		for _, tok := range rules[i].quickTokens {
			if !bytes.Contains(line, tok) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func (e *clirulesInstanceCmdCacheEntry) matchesPending(line []byte) bool {
	if len(e.pending) == 0 || !bytes.Contains(line, clirulesToolResultNeedle) {
		return false
	}
	if e.pendingWildcard > 0 {
		return true
	}
	for _, p := range e.pending {
		if bytes.Contains(line, p.needle) {
			return true
		}
	}
	return false
}

type clirulesOptionalString string

func (s *clirulesOptionalString) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || data[0] != '"' {
		*s = ""
		return nil
	}
	var v string
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*s = clirulesOptionalString(v)
	return nil
}

type clirulesOptionalBool bool

func (b *clirulesOptionalBool) UnmarshalJSON(data []byte) error {
	*b = clirulesOptionalBool(bytes.Equal(data, []byte("true")))
	return nil
}

type clirulesPersistedOutputPathField struct {
	PersistedOutputPath clirulesOptionalString `json:"persistedOutputPath"`
}

func (p *clirulesPersistedOutputPathField) UnmarshalJSON(data []byte) error {
	p.PersistedOutputPath = ""
	if len(data) == 0 || data[0] != '{' || !bytes.Contains(data, clirulesPersistedOutputPathNeedle) {
		return nil
	}
	var raw struct {
		PersistedOutputPath clirulesOptionalString `json:"persistedOutputPath"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.PersistedOutputPath = raw.PersistedOutputPath
	return nil
}

type clirulesBashCommandInput struct {
	Command clirulesOptionalString `json:"command"`
}

func (in *clirulesBashCommandInput) UnmarshalJSON(data []byte) error {
	in.Command = ""
	if len(data) == 0 || data[0] != '{' || !bytes.Contains(data, clirulesCommandKeyNeedle) {
		return nil
	}
	var raw struct {
		Command clirulesOptionalString `json:"command"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	in.Command = raw.Command
	return nil
}

type clirulesToolResultTextBlock struct {
	Type clirulesOptionalString `json:"type"`
	Text clirulesOptionalString `json:"text"`
}

func (b *clirulesToolResultTextBlock) UnmarshalJSON(data []byte) error {
	*b = clirulesToolResultTextBlock{}
	if len(data) == 0 || data[0] != '{' {
		return nil
	}
	type alias clirulesToolResultTextBlock
	return json.Unmarshal(data, (*alias)(b))
}

type clirulesToolResultContent struct {
	Text string
}

func (c *clirulesToolResultContent) UnmarshalJSON(data []byte) error {
	c.Text = ""
	if len(data) == 0 {
		return nil
	}
	switch data[0] {
	case '"':
		return json.Unmarshal(data, &c.Text)
	case '[':
		var blocks []clirulesToolResultTextBlock
		if err := json.Unmarshal(data, &blocks); err != nil {
			return err
		}
		var parts []string
		for _, blk := range blocks {
			switch string(blk.Type) {
			case "input_text", "output_text", "text", "Text":
				if t := string(blk.Text); t != "" {
					parts = append(parts, t)
				}
			}
		}
		c.Text = strings.Join(parts, "\n")
	}
	return nil
}

type clirulesInstanceCmdChunk struct {
	Type      clirulesOptionalString    `json:"type"`
	ID        clirulesOptionalString    `json:"id"`
	Name      clirulesOptionalString    `json:"name"`
	ToolUseID clirulesOptionalString    `json:"tool_use_id"`
	Input     clirulesBashCommandInput  `json:"input"`
	Content   clirulesToolResultContent `json:"content"`
	IsError   clirulesOptionalBool      `json:"is_error"`
}

func (c *clirulesInstanceCmdChunk) UnmarshalJSON(data []byte) error {
	*c = clirulesInstanceCmdChunk{}
	if len(data) == 0 || data[0] != '{' {
		return nil
	}
	type alias clirulesInstanceCmdChunk
	return json.Unmarshal(data, (*alias)(c))
}

type clirulesInstanceCmdContentList []clirulesInstanceCmdChunk

func (l *clirulesInstanceCmdContentList) UnmarshalJSON(data []byte) error {
	*l = nil
	if len(data) == 0 || data[0] != '[' {
		return nil
	}
	var raw []clirulesInstanceCmdChunk
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*l = raw
	return nil
}

type clirulesInstanceCmdMessage struct {
	Content clirulesInstanceCmdContentList `json:"content"`
}

func (m *clirulesInstanceCmdMessage) UnmarshalJSON(data []byte) error {
	m.Content = nil
	if len(data) == 0 || data[0] != '{' {
		return nil
	}
	var raw struct {
		Content clirulesInstanceCmdContentList `json:"content"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Content = raw.Content
	return nil
}

type clirulesInstanceCmdRecord struct {
	Timestamp     clirulesOptionalString           `json:"timestamp"`
	Message       clirulesInstanceCmdMessage       `json:"message"`
	ToolUseResult clirulesPersistedOutputPathField `json:"toolUseResult"`
}

func clirulesScanInstanceCommands(entry *clirulesInstanceCmdCacheEntry, path string, rules []compiledInstanceCmd) error {
	var fullChecked bool
	var addedBytes int64
	defer func() {
		entry.syncCachedBytes(entry.cachedBytes + addedBytes)
	}()
	keep := func(prefix []byte) bool {
		t := leadingTypes(prefix, func([]string) string { return "" })
		switch t[0] {
		case "", "assistant", "user":
		default:
			return false
		}
		if t[0] == "user" && len(entry.pending) == 0 {
			return false
		}
		if len(prefix) > 0 && prefix[len(prefix)-1] == '\n' {
			fullChecked = true
			switch t[0] {
			case "assistant":
				return clirulesMatchesAnyInstanceRule(prefix, rules)
			case "user":
				return entry.matchesPending(prefix)
			default:
				return clirulesMatchesAnyInstanceRule(prefix, rules) || entry.matchesPending(prefix)
			}
		}
		fullChecked = false
		return true
	}
	return entry.file.readRecords(keep, func(line []byte) error {
		if !fullChecked {
			if !clirulesMatchesAnyInstanceRule(line, rules) && !entry.matchesPending(line) {
				return nil
			}
		}
		var rec clirulesInstanceCmdRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return err
		}
		for i := range rec.Message.Content {
			c := &rec.Message.Content[i]
			switch string(c.Type) {
			case "tool_use":
				if string(c.Name) != "Bash" {
					continue
				}
				cmd := string(c.Input.Command)
				var matched *compiledInstanceCmd
				for j := range rules {
					if rules[j].matchRE.MatchString(cmd) {
						matched = &rules[j]
						break
					}
				}
				if matched == nil {
					continue
				}
				ic := InstanceCommand{ID: string(c.ID), At: when(string(rec.Timestamp)), Bash: cmd, State: "running"}
				ic.Command, ic.JobID, ic.Region = instanceCmdArgs(cmd, *matched)
				if entry.pending == nil {
					entry.pending = map[string]clirulesPendingInstanceCmd{}
				}
				if prev, existed := entry.pending[ic.ID]; existed && prev.needle == nil {
					entry.pendingWildcard--
				}
				needle := clirulesPlainJSONQuotedNeedle(ic.ID)
				if needle == nil {
					entry.pendingWildcard++
				}
				entry.pending[ic.ID] = clirulesPendingInstanceCmd{idx: len(entry.out), needle: needle}
				entry.out = append(entry.out, ic)
				addedBytes += clirulesInstanceCmdBytes(ic)
			case "tool_result":
				toolUseID := string(c.ToolUseID)
				p, ok := entry.pending[toolUseID]
				if !ok {
					continue
				}
				delete(entry.pending, toolUseID)
				if p.needle == nil {
					entry.pendingWildcard--
				}
				text := c.Content.Text
				truncated := false
				if saved := string(rec.ToolUseResult.PersistedOutputPath); saved != "" {
					if full, cut, err := persistedOutput(path, saved, &entry.toolResultsDir); err == nil {
						text, truncated = full, cut
					}
				}
				before := clirulesInstanceCmdBytes(entry.out[p.idx])
				parseInstanceCmdResult(&entry.out[p.idx], text, bool(c.IsError))
				entry.out[p.idx].Truncated = entry.out[p.idx].Truncated || truncated
				addedBytes += clirulesInstanceCmdBytes(entry.out[p.idx]) - before
			}
		}
		return nil
	})
}

// ClaudeInstanceCommands reads remote instance command calls from a Claude
// transcript using extension-registered InstanceCmdRules. With no rules
// registered it returns an empty slice.
func ClaudeInstanceCommands(path string) (cmds []InstanceCommand, warning string, err error) {
	cliRulesMu.RLock()
	rules := slices.Clone(cliRulesState.instances)
	gen := cliRulesGen
	cliRulesMu.RUnlock()
	if len(rules) == 0 {
		return nil, "", nil
	}

	clirulesInstanceCmdCache.mu.Lock()
	entry := clirulesInstanceCmdCache.byPath[path]
	if entry != nil {
		if entry.elem != nil {
			clirulesInstanceCmdCache.order.MoveToFront(entry.elem)
		}
	} else {
		entry = &clirulesInstanceCmdCacheEntry{path: path}
		entry.elem = clirulesInstanceCmdCache.order.PushFront(entry)
		clirulesInstanceCmdCache.byPath[path] = entry
		clirulesEvictInstanceCmdCacheLocked(entry)
	}
	clirulesInstanceCmdCache.mu.Unlock()

	entry.mu.Lock()
	defer entry.mu.Unlock()

	if entry.rulesGen != gen || entry.file.path != path {
		entry.reset(path, gen)
	}
	if entry.file.identity != nil {
		if info, statErr := os.Stat(path); statErr == nil && info.Size() == entry.file.offset && os.SameFile(entry.file.identity, info) {
			if info.ModTime().Equal(entry.file.identity.ModTime()) {
				if skipped := entry.file.err(); skipped != nil {
					return slices.Clone(entry.out), skipped.Error(), nil
				}
				return slices.Clone(entry.out), "", nil
			}
			entry.reset(path, gen)
		}
	}

	err = clirulesScanInstanceCommands(entry, path, rules)
	if errors.Is(err, errTruncated) {
		entry.reset(path, gen)
		err = clirulesScanInstanceCommands(entry, path, rules)
	}
	if errors.Is(err, os.ErrNotExist) {
		entry.reset(path, gen)
		return nil, "", err
	}
	if skipped := entry.file.err(); skipped != nil && err != nil && err.Error() == skipped.Error() {
		return slices.Clone(entry.out), err.Error(), nil
	}
	return slices.Clone(entry.out), "", err
}

func instanceCmdArgs(cmd string, r compiledInstanceCmd) (command, job, region string) {
	at := r.matchRE.FindStringIndex(cmd)
	if at == nil {
		return "", "", ""
	}
	rest := cmd[at[1]:]
	jobF := cmp.Or(r.rule.JobFlag, "job-id")
	regF := cmp.Or(r.rule.RegionFlag, "region")
	if r.flagRE != nil {
		for _, m := range r.flagRE.FindAllStringSubmatch(rest, -1) {
			v, _ := shellWord(m[2])
			if m[1] == jobF && job == "" {
				job = v
			} else if m[1] == regF && region == "" {
				region = v
			}
		}
	}
	if r.cmdRE != nil {
		if loc := r.cmdRE.FindStringIndex(rest); loc != nil {
			command, _ = shellWord(rest[loc[1]:])
		}
	}
	return command, job, region
}

func persistedOutput(transcript, saved string, cachedDir *string) (string, bool, error) {
	var dir string
	if cachedDir != nil && *cachedDir != "" {
		dir = *cachedDir
	} else {
		var err error
		dir, err = filepath.EvalSymlinks(filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "tool-results"))
		if err != nil {
			return "", false, err
		}
		if cachedDir != nil {
			*cachedDir = dir
		}
	}
	real, err := filepath.EvalSymlinks(saved)
	if err != nil {
		return "", false, err
	}
	if filepath.Dir(real) != dir {
		return "", false, os.ErrPermission
	}
	f, err := os.Open(real)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "", false, os.ErrPermission
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxCommandOutput+1))
	if err != nil {
		return "", false, err
	}
	if len(b) > MaxCommandOutput {
		n := MaxCommandOutput
		for n > 0 && !utf8.RuneStart(b[n]) {
			n--
		}
		return string(b[:n]), true, nil
	}
	return string(b), false, nil
}

func shellWord(s string) (word string, ok bool) {
	var b strings.Builder
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				b.WriteString(s[i+1:])
				return b.String(), false
			}
			b.WriteString(s[i+1 : i+1+j])
			i += j + 2
		case c == '$' && i+1 < len(s) && s[i+1] == '\'':
			i += 2
			for i < len(s) && s[i] != '\'' {
				if s[i] == '\\' && i+1 < len(s) {
					b.WriteString(ansiEscape(s[i+1]))
					i += 2
					continue
				}
				b.WriteByte(s[i])
				i++
			}
			if i >= len(s) {
				return b.String(), false
			}
			i++
		case c == '"':
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`\n", s[i+1]) >= 0 {
					if s[i+1] != '\n' {
						b.WriteByte(s[i+1])
					}
					i += 2
					continue
				}
				b.WriteByte(s[i])
				i++
			}
			if i >= len(s) {
				return b.String(), false
			}
			i++
		case c == '\\' && i+1 < len(s):
			if s[i+1] != '\n' {
				b.WriteByte(s[i+1])
			}
			i += 2
		case c == ' ' || c == '\t' || c == '\n' || c == ';' || c == '|' || c == '&' || c == ')' || c == '<' || c == '>':
			return b.String(), true
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), true
}

func ansiEscape(c byte) string {
	switch c {
	case 'n':
		return "\n"
	case 't':
		return "\t"
	case 'r':
		return "\r"
	case '\'', '"', '\\':
		return string(c)
	}
	return "\\" + string(c)
}

func parseInstanceCmdResult(ic *InstanceCommand, text string, failed bool) {
	ic.Raw = text
	body := strings.TrimLeft(text, " \n")
	var j object
	err := json.Unmarshal([]byte(body), &j)
	if err != nil {
		if i := strings.IndexByte(body, '{'); i > 0 {
			err = json.Unmarshal([]byte(body[i:]), &j)
		}
	}
	data := obj(j["data"])
	switch {
	case err == nil && str(j["status"]) == "success" && data != nil:
		ic.State = "ok"
		ic.Output = str(data["output"])
		ic.DurationMs = int64(numValue(data["durationMs"]))
		ic.Truncated, _ = data["truncated"].(bool)
		if r := str(data["region"]); r != "" {
			ic.Region = r
		}
	case err == nil && str(j["status"]) == "error":
		e := obj(j["error"])
		ic.State, ic.Code, ic.Message = "error", str(e["code"]), str(e["message"])
	case err == nil && str(j["event"]) == "action_required":
		ic.State, ic.Code, ic.Message = "action", str(data["code"]), firstNonEmpty(str(data["title"]), str(data["message"]))
	default:
		ic.State, ic.Output = "text", text
		if failed {
			ic.State = "error"
		}
	}
}

func numValue(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}

// ---------- Declarative CommandReader for builds and lanes ----------

var (
	ruleBuildVersionRE = regexp.MustCompile(`["']version_version["']\s*:\s*["'](\d+\.\d+\.\d+\.\d+)["']`)
	ruleVersionWordRE  = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)
)

// RuleCommandReader implements CommandReader using the registered CLIRuleSet's
// SCMBuilds and Lanes rules.
type RuleCommandReader struct {
	Enabled func() bool
}

func (r RuleCommandReader) on() bool {
	return r.Enabled == nil || r.Enabled()
}

func (r RuleCommandReader) Started(a *model.Agent, call, command string, at time.Time) {
	cliRulesMu.RLock()
	builds := cliRulesState.builds
	lanes := cliRulesState.lanes
	cliRulesMu.RUnlock()
	if len(builds) == 0 && len(lanes) == 0 {
		return
	}
	var buildsOut []model.SCMBuild
	if len(builds) > 0 && strings.Contains(command, "build") {
		EachCommand(command, func(name string, rest []string) {
			if AsksHelp(rest) {
				return
			}
			for _, cb := range builds {
				if cb.rule.Binary != name {
					continue
				}
				path := CLIPath(rest, cb.valueFlags)
				if len(path) <= cb.rule.RepoPos || len(path) < len(cb.rule.Path) {
					continue
				}
				match := true
				for i, seg := range cb.rule.Path {
					if path[i] != seg {
						match = false
						break
					}
				}
				if !match || strings.HasPrefix(path[cb.rule.RepoPos], "-") {
					continue
				}
				b := model.SCMBuild{
					Repo:   path[cb.rule.RepoPos],
					Branch: FlagValue(rest, cb.rule.BranchFlags...),
					Type:   cmp.Or(FlagValue(rest, cb.rule.TypeFlags...), cb.rule.DefaultType),
					Site:   FlagValue(rest, cb.rule.SiteFlags...),
				}
				buildsOut = append(buildsOut, b)
			}
		})
	}
	var lanesOut []model.LaneUse
	if len(lanes) > 0 {
		for _, cl := range lanes {
			if cl.rule.QuickToken != "" && !strings.Contains(command, cl.rule.QuickToken) {
				continue
			}
			EachCommand(command, func(name string, rest []string) {
				if name != cl.rule.Binary || AsksHelp(rest) {
					return
				}
				path := CLIPath(rest, cl.valueFlags)
				if len(path) < len(cl.rule.Path) {
					return
				}
				for i, seg := range cl.rule.Path {
					if path[i] != seg {
						return
					}
				}
				env := FlagValue(rest, cl.rule.EnvFlag)
				if !cl.envRE.MatchString(env) {
					return
				}
				u := model.LaneUse{Env: env}
				if cl.rule.PSMPos > 0 && len(path) > cl.rule.PSMPos && psmRE.MatchString(path[cl.rule.PSMPos]) && strings.Contains(path[cl.rule.PSMPos], ".") {
					u.PSM = path[cl.rule.PSMPos]
				}
				lanesOut = append(lanesOut, u)
			})
		}
	}
	if len(buildsOut) == 0 && len(lanesOut) == 0 {
		return
	}
	if !r.on() {
		return
	}
	if len(buildsOut) > 0 {
		a.AddSCMBuilds(call, at, buildsOut)
	}
	if len(lanesOut) > 0 {
		a.AddLanes(lanesOut)
	}
}

func (r RuleCommandReader) Returned(a *model.Agent, call string, result func() (bool, string)) {
	if !a.AwaitsSCMResult(call) || !r.on() {
		return
	}
	if failed, out := result(); failed {
		a.SetSCMResult(call, model.SCMRejected, "")
	} else {
		a.SetSCMResult(call, model.SCMSubmitted, extractBuildVersion(out))
	}
}

func extractBuildVersion(out string) string {
	if strings.Contains(out, `\\`) {
		out = strings.ReplaceAll(out, `\\`, `\`)
	}
	if strings.Contains(out, `\"`) {
		out = strings.ReplaceAll(out, `\"`, `"`)
		if strings.Contains(out, `\"`) {
			out = strings.ReplaceAll(out, `\"`, `"`)
		}
	}
	seen := map[string]bool{}
	for _, m := range ruleBuildVersionRE.FindAllStringSubmatch(out, -1) {
		seen[m[1]] = true
	}
	if len(seen) == 1 {
		for v := range seen {
			return strings.Clone(v)
		}
	}
	if len(seen) > 1 {
		return ""
	}
	for rest := out; len(rest) > 0; {
		var line string
		if i := strings.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		} else {
			line, rest = rest, ""
		}
		var v struct {
			Data struct {
				Version string `json:"version"`
			} `json:"data"`
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &v) == nil && ruleVersionWordRE.MatchString(v.Data.Version) {
			return v.Data.Version
		}
	}
	return ""
}
