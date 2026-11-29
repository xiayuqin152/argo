package main

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"loom/internal/control"
)

// usageErrorFrom runs one native module entry with a typo and returns its
// usage error. Every case must fail at the dispatch switch, before any
// provider or daemon access, so no e2e harness is needed.
func suggestErr(t *testing.T, entry func([]string) error, args ...string) *control.Error {
	t.Helper()
	err := entry(args)
	var ce *control.Error
	if !errors.As(err, &ce) || ce.Code != control.CodeUsage {
		t.Fatalf("%v: %v", args, err)
	}
	return ce
}

func TestUnknownSubcommandSuggests(t *testing.T) {
	cases := []struct {
		name      string
		entry     func([]string) error
		args      []string
		wantHint  string
		groupPath string
	}{
		{"task typo", taskCommand, []string{"strt"}, "start", "task"},
		{"task stop typo", taskCommand, []string{"stp"}, "stop", "task"},
		{"race typo", taskRace, []string{"strt"}, "start", "task race"},
		{"worktree typo", worktreeCommand, []string{"remvoe"}, "remove", "worktree"},
		{"ledger typo", ledgerCommand, []string{"lits"}, "list", "ledger"},
		{"slot typo", slotCommandSafe, []string{"runn"}, "run", "slot"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ce := suggestErr(t, tc.entry, tc.args...)
			if !strings.Contains(ce.Msg, "你是不是想用 \""+tc.wantHint+"\"") {
				t.Fatalf("missing suggestion %q: %s", tc.wantHint, ce.Msg)
			}
			if !strings.Contains(ce.Msg, tc.groupPath+" --help") {
				t.Fatalf("missing one-line usage: %s", ce.Msg)
			}
			if strings.Contains(ce.Msg, "\n\n") {
				t.Fatalf("error dumps a help block instead of one line: %s", ce.Msg)
			}
			if len(ce.Msg) > 200 {
				t.Fatalf("friendly error is %d bytes, want a single line: %s", len(ce.Msg), ce.Msg)
			}
		})
	}
}

// slotCommand takes writers; wrap it so the table stays uniform.
func slotCommandSafe(args []string) error {
	return slotCommand(args, io.Discard, io.Discard)
}

func TestUnknownSubcommandNoHintWhenUnrelated(t *testing.T) {
	for _, tc := range []struct {
		entry func([]string) error
		args  []string
	}{
		{taskCommand, []string{"zzzz"}},
		{worktreeCommand, []string{"frobnicate"}},
		{ledgerCommand, []string{"xyzzy"}},
	} {
		ce := suggestErr(t, tc.entry, tc.args...)
		if strings.Contains(ce.Msg, "你是不是想用") {
			t.Fatalf("unrelated typo got a confident hint: %s", ce.Msg)
		}
		if !strings.Contains(ce.Msg, "--help") {
			t.Fatalf("still needs a help pointer: %s", ce.Msg)
		}
	}
}

func TestSuggestionCarriesMachineReadableDetails(t *testing.T) {
	ce := suggestErr(t, taskCommand, "strt")
	if len(ce.Details) == 0 {
		t.Fatal("usage error has no JSON details for --json callers")
	}
	details := string(ce.Details)
	for _, want := range []string{`"typed":"strt"`, `"suggestion":"start"`, `"group":"task"`} {
		if !strings.Contains(details, want) {
			t.Fatalf("details %s missing %s", details, want)
		}
	}
}

func TestWorktreeDeleteAliasDispatches(t *testing.T) {
	// Both spellings must reach the same parser. A missing absolute path is
	// rejected after dispatch, proving the alias was recognised rather than
	// treated as an unknown command.
	for _, alias := range []string{"rm", "delete"} {
		err := worktreeCommand([]string{alias, "relative/path"})
		if err == nil || !strings.Contains(err.Error(), "绝对路径") {
			t.Fatalf("alias %q did not dispatch to remove: %v", alias, err)
		}
	}
	// An unknown spelling still gets a suggestion, proving the switch did not
	// silently widen into a catch-all.
	ce := suggestErr(t, worktreeCommand, "deleet")
	if !strings.Contains(ce.Msg, "你是不是想用") {
		t.Fatalf("close typo should still suggest: %s", ce.Msg)
	}
}

func TestTopLevelSuggestion(t *testing.T) {
	err := suggestTopLevelError("worhtree")
	var ce *control.Error
	if !errors.As(err, &ce) {
		t.Fatal(err)
	}
	if !strings.Contains(ce.Msg, "你是不是想用 \"worktree\"") {
		t.Fatalf("top-level hint: %s", ce.Msg)
	}
}

func TestArgoCLIGroupAndActionSuggestion(t *testing.T) {
	// Unknown group: closest registered group.
	err := argoCLI([]string{"workspce", "list"}, nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "你是不是想用 \"workspace\"") {
		t.Fatalf("group hint: %v", err)
	}
	// Known group, mistyped action: action-level hint, no full help dump.
	err = argoCLI([]string{"host", "lsit"}, nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "你是不是想用 \"list\"") {
		t.Fatalf("action hint: %v", err)
	}
}

// TestArgoCLIActionsOnlySuggestRunnableLegacyAliases guards P2-1: a legacy
// spelling (update/delete/new) is a candidate only when the group implements
// the canonical action it renames onto, so a hint always leads to a command the
// dispatcher can actually run.
func TestArgoCLIActionsOnlySuggestRunnableLegacyAliases(t *testing.T) {
	has := func(group, action string) bool {
		for _, a := range argoCLIActions(group) {
			if a == action {
				return true
			}
		}
		return false
	}
	// host only implements list: none of the set/remove/create aliases apply.
	for _, alias := range []string{"update", "delete", "new"} {
		if has("host", alias) {
			t.Errorf("host must not suggest non-runnable legacy alias %q", alias)
		}
	}
	if !has("host", "list") {
		t.Error("host must still suggest its real action list")
	}
	// files implements tree/search only.
	for _, alias := range []string{"update", "delete", "new"} {
		if has("files", alias) {
			t.Errorf("files must not suggest non-runnable legacy alias %q", alias)
		}
	}
	// project implements set/remove/create, so all three legacy spellings stay.
	for _, alias := range []string{"update", "delete", "new"} {
		if !has("project", alias) {
			t.Errorf("project should still suggest accepted legacy alias %q", alias)
		}
	}
	// automation implements set/remove/create as well.
	if !has("automation", "update") || !has("automation", "delete") || !has("automation", "new") {
		t.Error("automation should suggest update/delete/new")
	}
	// session supports remove but not set/create: only "delete" applies.
	if !has("session", "delete") {
		t.Error("session should suggest delete (renames to the existing remove)")
	}
	if has("session", "update") || has("session", "new") {
		t.Error("session must not suggest update/new without set/create routes")
	}
	// profile supports set only: only "update" applies.
	if !has("profile", "update") {
		t.Error("profile should suggest update (renames to the existing set)")
	}
	if has("profile", "delete") || has("profile", "new") {
		t.Error("profile must not suggest delete/new without remove/create routes")
	}
}

// TestArgoCLISuggestionKeepsOriginalTyped guards P2-2: when the typed word is a
// legacy alias that has no route in this group, the error and its JSON details
// must echo what the user actually wrote rather than the renamed canonical form.
func TestArgoCLISuggestionKeepsOriginalTyped(t *testing.T) {
	// host has no remove route: "delete" cannot dispatch and must be reported
	// as "delete", not the renamed canonical "remove".
	err := argoCLI([]string{"host", "delete"}, nil, io.Discard, io.Discard)
	var ce *control.Error
	if !errors.As(err, &ce) || ce.Code != control.CodeUsage {
		t.Fatalf("want usage error, got %v", err)
	}
	if !strings.Contains(ce.Msg, `未知命令 host "delete"`) {
		t.Fatalf("message must echo the original typed word: %s", ce.Msg)
	}
	if strings.Contains(ce.Msg, `"remove"`) {
		t.Fatalf("message must not claim the user typed the canonical name: %s", ce.Msg)
	}
	var details suggestionDetails
	if err := json.Unmarshal(ce.Details, &details); err != nil {
		t.Fatalf("details not JSON: %v (%s)", err, ce.Details)
	}
	if details.Typed != "delete" {
		t.Fatalf("data.typed must preserve original input, got %q", details.Typed)
	}
	if details.Group != "host" {
		t.Fatalf("data.group = %q, want host", details.Group)
	}
}

// TestFirstUsageLinePicksRunnableCommand guards P3-1: the compact agent-context
// help keeps a real, executable usage line and never the prose title or an
// internal FT/UT reference.
func TestFirstUsageLinePicksRunnableCommand(t *testing.T) {
	cases := []struct {
		name string
		help string
		want string
	}{
		{
			"em-dash title then indented usage",
			"argo-cli slot — machine-wide places for heavy work (FT20-04)\n\n  argo-cli slot run [--priority high] NAME -- COMMAND\n",
			"argo-cli slot run [--priority high] NAME -- COMMAND",
		},
		{
			"Usage header then indented usage with internal code in title",
			"argo-cli index — look up symbols (read-only, FT161-01)\n\nUsage:\n  argo-cli index def <name> [--json]\n",
			"argo-cli index def <name> [--json]",
		},
		{
			"inline Chinese usage prefix",
			"argo-cli browser — 浏览器\n\n用法：argo-cli browser [--json] <命令> …\n",
			"argo-cli browser [--json] <命令> …",
		},
		{
			"help whose first line is the Usage header",
			"Usage:\n  argo-cli app dir        print the directory\n",
			"argo-cli app dir        print the directory",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := firstUsageLine(tc.help)
			if got != tc.want {
				t.Fatalf("firstUsageLine =\n%q\nwant\n%q", got, tc.want)
			}
			if strings.Contains(got, "—") || regexp.MustCompile(`FT|UT|BG`).MatchString(got) {
				t.Fatalf("compact line leaked a title or internal code: %q", got)
			}
		})
	}
}

func TestJSONWanted(t *testing.T) {
	for in, want := range map[string]bool{
		"--json": true, "--json=true": true, "--json=1": true,
		"--json=false": false, "--file": false, "x--json": false,
	} {
		if got := jsonWanted([]string{"task", "strt", in}); got != want {
			t.Errorf("jsonWanted(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestTopLevelRegistryMatchesRun keeps the suggestion registry from drifting
// away from the real dispatcher: every public top-level case in run() must be
// a suggestion candidate, and every candidate must be a real case. Internal
// underscore verbs and the help flags are deliberately excluded.
func TestTopLevelRegistryMatchesRun(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "run" {
			return true
		}
		ast.Inspect(fn.Body, func(inner ast.Node) bool {
			cc, ok := inner.(*ast.CaseClause)
			if !ok {
				return true
			}
			for _, expr := range cc.List {
				lit, ok := expr.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				value := strings.Trim(lit.Value, `"`)
				if strings.HasPrefix(value, "_") || strings.HasPrefix(value, "-") || value == "help" {
					continue
				}
				cases[value] = true
			}
			return true
		})
		return false
	})
	registered := map[string]bool{}
	for _, name := range topLevelCommands {
		registered[name] = true
		if !cases[name] {
			t.Errorf("topLevelCommands has %q but run() has no such case", name)
		}
	}
	for name := range cases {
		if !registered[name] {
			t.Errorf("run() accepts %q but topLevelCommands cannot suggest it", name)
		}
	}
}

// TestE2ESuggestionAndJSONEnvelope drives the real binary so the process-level
// error path (main's stderr writer and the --json envelope) is covered too.
func TestE2ESuggestionAndJSONEnvelope(t *testing.T) {
	e := newE2E(t)
	alias := filepath.Join(filepath.Dir(e.bin), "argo-cli")
	if err := os.Symlink(e.bin, alias); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, int) {
		t.Helper()
		c := exec.Command(alias, args...)
		c.Env = e.env
		b, err := c.CombinedOutput()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return string(b), code
	}

	out, code := run("task", "strt")
	if code != control.CodeUsage {
		t.Fatalf("exit code %d: %s", code, out)
	}
	if !strings.Contains(out, "你是不是想用 \"start\"") || strings.Contains(out, "\n\n") {
		t.Fatalf("text error is not a one-line hint: %q", out)
	}
	if len(out) > 200 {
		t.Fatalf("friendly error is %d bytes, want under 200: %q", len(out), out)
	}

	// --json turns the same error into a machine-readable envelope whose data
	// carries the suggestion, so an Agent never has to scrape prose.
	out, code = run("task", "strt", "--json")
	if code != control.CodeUsage {
		t.Fatalf("json exit code %d: %s", code, out)
	}
	var envelope struct {
		Error string `json:"error"`
		Code  int    `json:"code"`
		Data  struct {
			Typed      string `json:"typed"`
			Suggestion string `json:"suggestion"`
			Group      string `json:"group"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &envelope); err != nil {
		t.Fatalf("not a JSON envelope: %v %s", err, out)
	}
	if envelope.Data.Typed != "strt" || envelope.Data.Suggestion != "start" || envelope.Data.Group != "task" {
		t.Fatalf("envelope data mismatch: %+v", envelope.Data)
	}

	// The delete alias reaches the same parser as remove: it fails later on the
	// path validation, not at dispatch with an unknown-command error.
	out, code = run("worktree", "delete", "relative/path")
	if code != control.CodeUsage || !strings.Contains(out, "绝对路径") {
		t.Fatalf("delete alias not dispatched to remove: code=%d %s", code, out)
	}

	// P2-1/P2-2 end-to-end. host implements only "list", so a dead legacy alias
	// must never be suggested, and a typed "delete" that cannot dispatch is
	// echoed verbatim instead of being reported as the canonical "remove".
	// These all fail at the in-process dispatch switch, before any socket call.
	out, code = run("host", "delete")
	if code != control.CodeUsage {
		t.Fatalf("host delete exit code %d: %s", code, out)
	}
	if !strings.Contains(out, `未知命令 host "delete"`) || strings.Contains(out, `"remove"`) {
		t.Fatalf("typed word not preserved: %q", out)
	}
	out, code = run("host", "upate")
	if code != control.CodeUsage {
		t.Fatalf("host upate exit code %d: %s", code, out)
	}
	if strings.Contains(out, "update") {
		t.Fatalf("host must not suggest the non-runnable alias update: %q", out)
	}
	out, code = run("host", "delete", "--json")
	if code != control.CodeUsage {
		t.Fatalf("json host delete exit code %d: %s", code, out)
	}
	var hostEnvelope struct {
		Code int `json:"code"`
		Data struct {
			Typed      string `json:"typed"`
			Group      string `json:"group"`
			Suggestion string `json:"suggestion"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &hostEnvelope); err != nil {
		t.Fatalf("host envelope not JSON: %v %s", err, out)
	}
	if hostEnvelope.Data.Typed != "delete" || hostEnvelope.Data.Group != "host" || hostEnvelope.Data.Suggestion != "" {
		t.Fatalf("host envelope data mismatch: %+v", hostEnvelope.Data)
	}

	// agent-context default is compact: one usage line per group plus a hint
	// pointing at --group for the full prose. The grouped form stays complete.
	full, _ := run("agent-context")
	grouped, _ := run("agent-context", "--group", "terminal")
	var fullDoc, groupedDoc struct {
		Commands []map[string]any  `json:"commands"`
		Help     map[string]string `json:"help"`
		HelpHint string            `json:"helpHint"`
		Aliases  map[string]string `json:"aliases"`
	}
	if err := json.Unmarshal([]byte(full), &fullDoc); err != nil {
		t.Fatalf("default agent-context: %v", err)
	}
	if err := json.Unmarshal([]byte(grouped), &groupedDoc); err != nil {
		t.Fatalf("grouped agent-context: %v", err)
	}
	if fullDoc.HelpHint == "" {
		t.Fatal("default output must tell callers about --group")
	}
	if len(fullDoc.Commands) < 100 {
		t.Fatalf("compaction dropped commands: %d remain", len(fullDoc.Commands))
	}
	if strings.Contains(fullDoc.Help["task"], "\n") {
		t.Fatalf("default task help must be one line: %q", fullDoc.Help["task"])
	}
	// P3-1: every compact line is a real, executable usage line — never the
	// prose title (em-dash) or an internal FT/UT/BG reference, across all groups.
	internalCode := regexp.MustCompile(`(FT|UT|BG)\d`)
	for g, line := range fullDoc.Help {
		if line == "" || strings.Contains(line, "\n") {
			t.Fatalf("compact help for %q must be one non-empty line: %q", g, line)
		}
		if strings.Contains(line, "—") || internalCode.MatchString(line) {
			t.Fatalf("compact help for %q kept a title or internal code: %q", g, line)
		}
	}
	for g, wantPrefix := range map[string]string{
		"task":  "argo-cli task ",
		"slot":  "argo-cli slot ",
		"index": "argo-cli index ",
		"app":   "argo-cli app ",
	} {
		if !strings.HasPrefix(fullDoc.Help[g], wantPrefix) {
			t.Fatalf("compact help for %q must be a runnable usage line, got %q", g, fullDoc.Help[g])
		}
	}
	if !strings.Contains(groupedDoc.Help["terminal"], "terminal split") {
		t.Fatalf("grouped help lost its full prose: %q", groupedDoc.Help["terminal"])
	}
	if fullDoc.Aliases["worktree delete"] != "worktree remove" {
		t.Fatalf("native alias missing from schema: %+v", fullDoc.Aliases)
	}
}
