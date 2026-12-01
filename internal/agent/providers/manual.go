package providers

// Read-only observation of an agent CLI typed by hand into an ordinary
// terminal. The process chain is the authority: an engine is recognised only
// from the terminal's own foreground processes, and a native session is bound
// only from evidence of those processes (an open transcript descriptor, a
// validated native process session record or a native session id in argv),
// never from "the newest session in this directory". When that evidence is absent the CLI is still an unmanaged
// agent; its title and usage stay unknown instead of being invented.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/paths"
	"loom/internal/procid"
)

// ForegroundProcess is one process of a terminal's foreground job, read from
// /proc. It holds metadata only: no environment and no file contents.
type ForegroundProcess struct {
	PID   int
	PPID  int      // parent; who started it inside the job
	Name  string   // comm
	Argv  []string // full command line
	CWD   string   // the process's actual working directory
	Start string   // kernel start identity; empty in synthetic tests
}

// ManualSession is the native conversation an unmanaged CLI is provably
// writing to. HasUsage reports whether the tail holds an accounting record;
// Usage.Model remains available independently. Zero token and window fields
// are unknown, not zero measurements.
type ManualSession struct {
	Engine string
	ID     string
	// PID and ProcessStart identify the process whose evidence bound ID.
	PID          int
	ProcessStart string
	Title        string
	// TitleManual is true only for an explicit Claude custom-title record.
	TitleManual bool
	CWD         string
	Transcript  string
	Usage       model.Usage
	HasUsage    bool
	// Binding names the evidence: "process-fd" (an open transcript),
	// "process-session-file" (Claude's live PID record), "argv-session"
	// (launch arguments), or "new-transcript" (a session change after launch).
	Binding string
	// Started is a precise wall-clock observation, zero when unknown. Records
	// before it belong to an earlier process (a resumed session). Persistent
	// identity uses Identity instead of this reader's clock observation.
	Started time.Time
	// ProcessStatus is Claude Code's live process status ("busy" or "idle")
	// decoded from <config>/sessions/<pid>.json, with ProcessStatusAt its
	// statusUpdatedAt/updatedAt timestamp.
	ProcessStatus   string
	ProcessStatusAt time.Time
}

// Identity binds deferred input to the process and native conversation. The
// absolute kernel-epoch time is stable across readers, unlike Started's precise
// observation used to filter historical records.
func (s ManualSession) Identity() model.TerminalAgentIdentity {
	started, _ := procid.Started(s.ProcessStart)
	return model.TerminalAgentIdentity{Engine: s.Engine, PID: s.PID, Start: s.ProcessStart, Started: started.UTC(), Session: s.ID}
}

const (
	manualTailBytes = 2 << 20   // latest usage for one cache entry
	manualHeadBytes = 256 << 10 // identity records near the start
	// manualWideTailBytes is read once more when the first tail holds no
	// accounting record: a Codex command's output is one record of several
	// MiB, so the latest token_count can lie farther back (2 of 95 real
	// rollouts checked), and the whole popover would otherwise show nothing.
	manualWideTailBytes = 8 << 20
)

// UnmanagedProcessEngine recognises an agent CLI among the terminal's
// foreground processes. Interpreter processes (node/python/shell wrappers)
// also contribute their script/module arguments, because the terminal's
// foreground group leader is often the wrapper rather than the CLI. Only
// path-like arguments are inspected, so prompt text in an argument never
// becomes an identity.
func UnmanagedProcessEngine(procs []ForegroundProcess) (engine, process string) {
	return processEngine(procs, UnmanagedEngine)
}

// ProcessClassifier is UnmanagedProcessEngine for many processes at once: the
// Agent profiles are read once, not once per process. MayBeAgent tells, from
// comm alone, whether a process needs its argv read to be classified.
type ProcessClassifier struct {
	commands map[string]string // command basename → engine
}

// commLen is the kernel's comm limit (TASK_COMM_LEN - 1).
const commLen = 15

// NewProcessClassifier snapshots the profiles and the CLI catalog.
func NewProcessClassifier() ProcessClassifier {
	c := ProcessClassifier{commands: map[string]string{}}
	for _, s := range agentCatalog {
		for _, cmd := range s.Commands {
			c.commands[cmd] = s.Engine
		}
	}
	for name, engine := range commandEngines() {
		c.commands[name] = engine
	}
	return c
}

// commandEngines maps a command's basename to its engine: every profile's
// command (the first profile of a name wins), then the symlink aliases of the
// detected CLIs (another command name for the same file), which are the same
// file and so the same engine, unless the catalog already names them.
// Process observation consumes the saved catalog; it must not launch probes.
func commandEngines() map[string]string {
	out := map[string]string{}
	if profiles, err := SnapshotProfiles(); err == nil {
		for _, p := range profiles {
			name := filepath.Base(p.Command)
			if _, seen := out[name]; !seen && p.Command != "" && p.Engine != "" {
				out[name] = p.Engine
			}
		}
	}
	for _, d := range cachedDetectedCLIs() {
		engine := out[filepath.Base(d.Command)]
		if engine == "" {
			engine = d.Engine
		}
		for _, link := range d.Links {
			if _, seen := out[link]; seen {
				continue
			}
			if _, _, _, known := knownCLI(link); !known {
				out[link] = engine
			}
		}
	}
	return out
}

func (c ProcessClassifier) engine(name string) string {
	switch e := c.commands[filepath.Base(strings.TrimSpace(name))]; e {
	case "claude", "codex", "other":
		return e
	}
	return ""
}

// MayBeAgent reports whether a process with this comm can be an agent CLI or
// an interpreter running one.
func (c ProcessClassifier) MayBeAgent(comm string) bool {
	if isInterpreterProcess(comm) || c.engine(comm) != "" {
		return true
	}
	if len(comm) == commLen {
		for cmd := range c.commands {
			if len(cmd) > commLen && cmd[:commLen] == comm {
				return true
			}
		}
	}
	return false
}

// Known reports name as the command of a known CLI (the catalog, a detected
// wrapper, a profile) of engine.
func (c ProcessClassifier) Known(name, engine string) bool {
	return name != "" && c.engine(name) == engine
}

// Engine classifies one process exactly as UnmanagedProcessEngine would.
func (c ProcessClassifier) Engine(p ForegroundProcess) (engine, process string) {
	return processEngine([]ForegroundProcess{p}, c.engine)
}

func processEngine(procs []ForegroundProcess, engineOf func(string) string) (engine, process string) {
	for _, p := range procs {
		candidates := []string{p.Name}
		if len(p.Argv) > 0 {
			candidates = append(candidates, filepath.Base(p.Argv[0]))
		}
		interpreter := isInterpreterProcess(p.Name)
		if len(p.Argv) > 0 {
			interpreter = interpreter || isInterpreterProcess(filepath.Base(p.Argv[0]))
		}
		if interpreter {
			// Only the interpreter's actual script/module argument is an
			// entrypoint. Later argv entries are that script's data and must
			// never turn into an engine (e.g. `python helper.py /tmp/claude`).
			entry := interpreterEntrypoint(p.Argv)
			if e := packageEntrypointEngine(entry); e != "" {
				name := filepath.Base(entry)
				if spec, ok := agentPackageSpec(entry); ok {
					name = spec.Commands[0]
				}
				return e, name
			}
			if name := scriptEntrypointName(entry); name != "" {
				if e := engineOf(name); e != "" {
					return e, name
				}
			}
		}
		for _, name := range candidates {
			if name == "" {
				continue
			}
			if e := engineOf(name); e != "" {
				return e, filepath.Base(name)
			}
		}
	}
	return "", ""
}

func isInterpreterProcess(name string) bool {
	return classifyInterpreter(name) != interpreterUnknown
}

func scriptEntrypointName(tok string) string {
	if tok == "" || strings.HasPrefix(tok, "-") {
		return ""
	}
	name := filepath.Base(tok)
	for _, ext := range []string{".js", ".mjs", ".cjs", ".py", ".pyw"} {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			name = name[:len(name)-len(ext)]
			break
		}
	}
	return name
}

// interpreterEntrypoint returns the one argument an interpreter actually
// executes: the script path, or `python -m <module>`. It parses only options
// whose arity this file knows. An unknown option has an unknown value
// boundary, so nothing after it is treated as a script; that keeps data paths
// such as `python -W /tmp/claude helper.py` from naming an engine. A child the
// interpreter actually spawns is still observed as its own foreground process.
func interpreterEntrypoint(argv []string) string {
	if i := interpreterEntrypointIndex(argv); i >= 0 {
		return argv[i]
	}
	return ""
}

// InvocationArgs returns a classified CLI's arguments after its executable
// or interpreter script/module. It shares detection's option-arity parser;
// option values and inline source never become CLI invocation modes.
func InvocationArgs(argv []string) []string {
	if len(argv) == 0 {
		return nil
	}
	if classifyInterpreter(argv[0]) == interpreterUnknown {
		return argv[1:]
	}
	if i := interpreterEntrypointIndex(argv); i >= 0 {
		return argv[i+1:]
	}
	return nil
}

func interpreterEntrypointIndex(argv []string) int {
	if len(argv) == 0 {
		return -1
	}
	kind := classifyInterpreter(argv[0])
	if kind == interpreterUnknown {
		return -1
	}
	table := interpreterOptions(kind)
	for i := 1; i < len(argv); i++ {
		tok := argv[i]
		if tok == "" {
			continue
		}
		if tok == "--" {
			// Options end here; the next token is the script even if it starts
			// with a dash.
			if i+1 < len(argv) {
				return i + 1
			}
			return -1
		}
		plus := kind == interpreterShell && strings.HasPrefix(tok, "+")
		if !strings.HasPrefix(tok, "-") && !plus {
			return i
		}
		arity, attached := interpreterOption(table, tok)
		switch arity {
		case arityInline:
			// -c/-e/... carries inline source; there is no script identity.
			return -1
		case arityModule:
			if i+1 < len(argv) {
				return i + 1
			}
			return -1
		case arityValue:
			if attached {
				continue
			}
			if i+1 >= len(argv) {
				return -1
			}
			i++ // the next token is this option's value
		case arityFlag:
			continue
		default:
			// Unknown option: its value boundary cannot be proven, so do not
			// guess that the next non-flag token is the script.
			return -1
		}
	}
	return -1
}

type interpreterKind uint8

const (
	interpreterUnknown interpreterKind = iota
	interpreterNode
	interpreterPython
	interpreterShell
)

type optionArity uint8

const (
	arityUnknown optionArity = iota
	arityFlag
	arityValue
	arityInline
	arityModule
)

func classifyInterpreter(name string) interpreterKind {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(name)))
	base = strings.TrimSuffix(base, ".exe")
	switch base {
	case "node", "nodejs":
		return interpreterNode
	case "bash", "dash", "sh", "zsh", "ksh":
		return interpreterShell
	}
	if strings.HasPrefix(base, "python") {
		for _, r := range strings.TrimPrefix(base, "python") {
			if r != '.' && (r < '0' || r > '9') {
				return interpreterUnknown
			}
		}
		return interpreterPython
	}
	return interpreterUnknown
}

func interpreterOptions(kind interpreterKind) map[string]optionArity {
	switch kind {
	case interpreterNode:
		return nodeOptions
	case interpreterPython:
		return pythonOptions
	case interpreterShell:
		return shellOptions
	}
	return nil
}

func interpreterOption(table map[string]optionArity, tok string) (optionArity, bool) {
	if strings.HasPrefix(tok, "--") {
		name, _, hasValue := strings.Cut(tok, "=")
		if arity, ok := table[name]; ok {
			return arity, hasValue
		}
		return arityUnknown, false
	}
	if arity, ok := table[tok]; ok {
		return arity, false
	}
	if len(tok) > 2 {
		// Attached short-option value/source: -Werror, -Xdev, -cprint(1).
		if arity, ok := table[tok[:2]]; ok && (arity == arityValue || arity == arityInline) {
			return arity, true
		}
		// Combined boolean flags, e.g. python -OO or bash -eu. Every character
		// must itself be a known flag; anything else stays unknown.
		if strings.HasPrefix(tok, "-") {
			allFlags := true
			for _, r := range tok[1:] {
				if table["-"+string(r)] != arityFlag {
					allFlags = false
					break
				}
			}
			if allFlags {
				return arityFlag, false
			}
		}
	}
	return arityUnknown, false
}

// nodeOptions covers the documented node CLI option arities this project needs
// to find a script entrypoint. Unknown/omitted options are deliberately not
// guessed; the foreground child process remains observable.
var nodeOptions = map[string]optionArity{
	"-e": arityInline, "--eval": arityInline, "-p": arityInline, "--print": arityInline,
	"--check": arityInline, "-c": arityInline,
	"-r": arityValue, "--require": arityValue, "--import": arityValue,
	"--loader": arityValue, "--experimental-loader": arityValue,
	"--icu-data-dir": arityValue, "--env-file": arityValue, "--openssl-config": arityValue,
	"--redirect-warnings": arityValue, "--diagnostic-dir": arityValue, "--title": arityValue,
	"--inspect-port": arityValue, "--trace-event-file-pattern": arityValue,
	"--heapsnapshot-signal": arityValue, "--snapshot-blob": arityValue,
	"--build-snapshot-config": arityValue, "--experimental-policy": arityValue,
	"--dns-result-order": arityValue, "--test-reporter": arityValue,
	"--test-name-pattern": arityValue, "--watch-path": arityValue,
	"--max-old-space-size": arityValue, "--max-semi-space-size": arityValue,
	"--stack-size": arityValue, "--v8-pool-size": arityValue,
	"--max-http-header-size": arityValue, "--unhandled-rejections": arityValue,
	"--heapsnapshot-near-heap-limit": arityValue, "--report-directory": arityValue,
	"--report-filename": arityValue, "--report-signal": arityValue,
	"--allow-fs-read": arityValue, "--allow-fs-write": arityValue,
	"--disable-warning": arityValue,
	"-v":                arityFlag, "--version": arityFlag, "-h": arityFlag, "--help": arityFlag,
	"--no-warnings": arityFlag, "--trace-warnings": arityFlag, "--trace-uncaught": arityFlag,
	"--enable-source-maps": arityFlag, "--watch": arityFlag, "--watch-preserve-output": arityFlag,
	"--test": arityFlag, "--test-only": arityFlag, "--inspect": arityFlag,
	"--inspect-brk": arityFlag, "--inspect-wait": arityFlag,
	"--preserve-symlinks": arityFlag, "--preserve-symlinks-main": arityFlag,
	"--no-deprecation": arityFlag, "--pending-deprecation": arityFlag,
	"--throw-deprecation": arityFlag, "--trace-deprecation": arityFlag,
	"--zero-fill-buffers": arityFlag, "--abort-on-uncaught-exception": arityFlag,
	"--experimental-vm-modules": arityFlag, "--openssl-legacy-provider": arityFlag,
	"--use-bundled-ca": arityFlag, "--use-openssl-ca": arityFlag,
	"--no-node-snapshot": arityFlag, "--permission": arityFlag,
	"--experimental-permission": arityFlag, "--allow-child-process": arityFlag,
	"--allow-worker": arityFlag, "--allow-addons": arityFlag,
}

// pythonOptions covers CPython's CLI arities. The prompt case `python -W
// /tmp/claude helper.py` relies on -W consuming its value before the script.
var pythonOptions = map[string]optionArity{
	"-c": arityInline, "-m": arityModule,
	"-W": arityValue, "-X": arityValue, "-Q": arityValue,
	"--check-hash-based-pycs": arityValue,
	"-u":                      arityFlag, "-O": arityFlag, "-OO": arityFlag, "-B": arityFlag,
	"-b": arityFlag, "-bb": arityFlag, "-d": arityFlag, "-E": arityFlag,
	"-I": arityFlag, "-i": arityFlag, "-q": arityFlag, "-R": arityFlag,
	"-s": arityFlag, "-S": arityFlag, "-t": arityFlag, "-v": arityFlag,
	"-V": arityFlag, "-h": arityFlag, "-P": arityFlag,
	"--version": arityFlag, "--help": arityFlag, "--isolated": arityFlag,
	"--dev": arityFlag, "--utf8": arityFlag, "--safe-path": arityFlag,
	"--dont-write-bytecode": arityFlag, "--no-user-site": arityFlag,
	"--ignore-environment": arityFlag, "--no-site": arityFlag,
	"--verbose": arityFlag, "--quiet": arityFlag, "--optimize": arityFlag,
}

// shellOptions covers the Bourne-compatible shells used by the known wrapper
// scripts. Fish/pwsh deliberately classify as unknown (see classifyInterpreter)
// rather than being parsed with the wrong arity table.
var shellOptions = map[string]optionArity{
	"-c": arityInline,
	"-o": arityValue, "+o": arityValue, "-O": arityValue, "+O": arityValue,
	"--rcfile": arityValue, "--init-file": arityValue, "--init-command": arityValue,
	"-i": arityFlag, "-l": arityFlag, "--login": arityFlag, "-s": arityFlag,
	"-x": arityFlag, "-v": arityFlag, "-e": arityFlag, "-u": arityFlag,
	"-n": arityFlag, "-r": arityFlag, "-D": arityFlag, "-a": arityFlag,
	"-f": arityFlag, "-h": arityFlag, "-m": arityFlag, "-p": arityFlag,
	"-t": arityFlag, "-B": arityFlag, "-C": arityFlag, "-H": arityFlag,
	"-P": arityFlag, "-T": arityFlag,
	"--noprofile": arityFlag, "--norc": arityFlag, "--posix": arityFlag,
	"--restricted": arityFlag, "--noediting": arityFlag, "--verbose": arityFlag,
	"--debugger": arityFlag, "--dump-strings": arityFlag, "--dump-po-strings": arityFlag,
	"--pretty-print": arityFlag,
}

func packageEntrypointEngine(tok string) string {
	if spec, ok := agentPackageSpec(tok); ok {
		return spec.Engine
	}
	return ""
}

// DetectManualSession binds an engine to the native conversation its
// foreground processes prove. Multiple different native ids are ambiguous
// and yield no binding. managedSessions are already owned by managed runs:
// they are excluded from the new-transcript discovery used for /clear.
func DetectManualSession(engine string, procs []ForegroundProcess, managedSessions ...string) (ManualSession, bool) {
	return manualSession(engine, procs, true, managedSessions)
}

// BindManualSession is DetectManualSession without the title and usage, which
// read up to 2 MiB of the transcript tail: the binding evidence only, for a
// caller that keeps its own incremental record index.
func BindManualSession(engine string, procs []ForegroundProcess) (ManualSession, bool) {
	return manualSession(engine, procs, false, nil)
}

// BindManualSessionWithManaged is BindManualSession while excluding
// managedSessions from new-transcript discovery (as in DetectManualSession),
// without performing transcript tail enrichment reads.
func BindManualSessionWithManaged(engine string, procs []ForegroundProcess, managedSessions ...string) (ManualSession, bool) {
	return manualSession(engine, procs, false, managedSessions)
}

func manualSession(engine string, procs []ForegroundProcess, enrich bool, managedSessions []string) (ManualSession, bool) {
	if len(procs) == 0 {
		return ManualSession{}, false
	}
	// Only processes that themselves prove this engine are candidates. This
	// keeps Darwin's lsof reads scoped to the confirmed CLI process instead
	// of the idle shell or an unrelated foreground helper.
	candidates := make([]ForegroundProcess, 0, len(procs))
	for _, p := range procs {
		if e, _ := UnmanagedProcessEngine([]ForegroundProcess{p}); e == engine {
			candidates = append(candidates, p)
		}
	}
	if len(candidates) == 0 {
		return ManualSession{}, false
	}
	var found map[manualSessionKey]ManualSession
	switch engine {
	case "codex":
		found = codexManualSession(candidates, enrich)
	case "claude":
		found = claudeManualSession(candidates, enrich, managedSessions)
	}
	return singleManualSession(found, procs)
}

// sessionFacts reads start, cwd and open files from one observation. Linux
// reads /proc; Darwin runs one bounded lsof. A failure yields no binding; it
// never mixes a later cwd or fd read with an earlier identity.
func sessionFacts(p ForegroundProcess) (string, []string) {
	start, cwd, fds, ok := procid.Observe(p.PID)
	if !ok || start == "" {
		return "", nil
	}
	if p.Start != "" && start != p.Start {
		return "", nil
	}
	if p.Start == "" && p.CWD != "" {
		cwd = p.CWD
	}
	return cwd, fds
}

type manualSessionKey struct {
	ID  string
	PID int
}

func codexManualSession(procs []ForegroundProcess, enrich bool) map[manualSessionKey]ManualSession {
	found := map[manualSessionKey]ManualSession{}
	for _, p := range procs {
		cwd, fds := sessionFacts(p)
		for _, path := range fds {
			if !strings.HasSuffix(path, ".jsonl") {
				continue
			}
			meta, err := readCodexMeta(path)
			if err != nil {
				continue
			}
			// Subagent rollouts belong to their parent thread's conversation.
			if str(meta["parent_thread_id"]) != "" ||
				str(nested(meta["source"], "subagent", "thread_spawn", "parent_thread_id")) != "" {
				continue
			}
			id, metaCWD := str(meta["id"]), str(meta["cwd"])
			if id == "" || metaCWD == "" || cwd == "" || !paths.SameDir(metaCWD, cwd) {
				continue
			}
			s := ManualSession{Engine: "codex", ID: id, PID: p.PID, ProcessStart: p.Start, CWD: cwd, Transcript: path, Binding: "process-fd"}
			s.Started, _ = procid.StartedAt(p.PID)
			if enrich {
				s.Title = codexThreadTitle(codexHomeFor(path), id)
				u, hasUsage := manualUsage("codex", path)
				s.Usage, s.HasUsage = u, hasUsage
			}
			found[manualSessionKey{id, p.PID}] = s
		}
	}
	return found
}

func claudeManualSession(procs []ForegroundProcess, enrich bool, managedSessions []string) map[manualSessionKey]ManualSession {
	found := map[manualSessionKey]ManualSession{}
	add := func(p ForegroundProcess, id, cwd, path, binding string, rec claudeProcRecord) {
		s := ManualSession{
			Engine:          "claude",
			ID:              id,
			PID:             p.PID,
			ProcessStart:    p.Start,
			CWD:             cwd,
			Transcript:      path,
			Binding:         binding,
			ProcessStatus:   rec.status,
			ProcessStatusAt: rec.statusAt,
		}
		s.Started, _ = procid.StartedAt(p.PID)
		if enrich {
			metadata := manualAnalysis("claude", path)
			s.Title, s.TitleManual = metadata.title, metadata.titleManual
			u, hasUsage := manualUsage("claude", path)
			s.Usage, s.HasUsage = u, hasUsage
		}
		found[manualSessionKey{id, p.PID}] = s
	}
	for _, p := range procs {
		cwd, fds := sessionFacts(p)
		procRec, config := claudeProcessSession(p, cwd)
		id := procRec.sessionID
		// Open descriptors and the validated live PID record both describe
		// current activity. If they disagree, no identity is safe to bind
		// during the transition. Neither may be overridden by launch argv.
		held := false
		for _, path := range fds {
			if !strings.HasSuffix(path, ".jsonl") || strings.Contains(filepath.ToSlash(path), "/subagents/") {
				continue
			}
			fdID, headCWD, tailCWD, ok := claudeTranscriptCWDs(path)
			if !ok || cwd == "" || !claudeTranscriptMatchesCWD(headCWD, tailCWD, cwd) {
				continue
			}
			if id != "" && fdID != id {
				return nil
			}
			add(p, fdID, cwd, path, "process-fd", procRec)
			held = true
		}
		if held {
			continue
		}
		if id != "" {
			add(p, id, cwd, findClaudeTranscriptIn(config, id, cwd), "process-session-file", procRec)
			continue
		}
		if config == "" {
			continue // without the observed process home there is no safe fallback
		}
		ids := claudeSessionArgs(p.Argv)
		argvIDs := ids
		fork := claudeForksSession(p.Argv)
		if fork {
			// `--resume SRC --fork-session` writes a new session: SRC is the
			// source it copied, not the conversation this CLI is in.
			ids = nil
		}
		argvBound := ""
		for _, id := range ids {
			if path := findClaudeTranscriptIn(config, id, cwd); path != "" {
				add(p, id, cwd, path, "argv-session", claudeProcRecord{})
				argvBound = id
			}
		}
		if len(ids) == 0 && !fork {
			continue // no evidence of which conversation this CLI is in
		}
		// A session this process created since it started: the fork itself, or
		// the one /clear (or /resume) moved it to. The newest one is current.
		if id, path := newClaudeTranscript(p, cwd, config, append(slices.Clone(argvIDs), managedSessions...)); id != "" {
			if argvBound != "" {
				delete(found, manualSessionKey{argvBound, p.PID})
			}
			add(p, id, cwd, path, "new-transcript", claudeProcRecord{})
		}
	}
	return found
}

type claudeProcRecord struct {
	sessionID string
	status    string
	statusAt  time.Time
}

// Claude Code maintains this record and subscribes to session-id changes
// (/clear, its /new alias, and /resume). The live record takes precedence over
// launch argv, which continues to name the original session after a switch.
// Resolve its location from the observed process, never loomd's environment.
// ClaudeProcessHome resolves the native registry home from a live process's
// own start-fenced environment. Identity binding and delivery share it.
func ClaudeProcessHome(p ForegroundProcess, cwd string) string {
	if cwd == "" {
		return ""
	}
	env, ok := procid.Env(p.PID, p.Start, "CLAUDE_CONFIG_DIR", "HOME")
	if !ok {
		return ""
	}
	config := env["CLAUDE_CONFIG_DIR"]
	if config == "" {
		if !filepath.IsAbs(env["HOME"]) {
			return ""
		}
		config = filepath.Join(env["HOME"], ".claude")
	} else if !filepath.IsAbs(config) {
		config = filepath.Join(cwd, config)
	}
	return config
}

func claudeProcessSession(p ForegroundProcess, cwd string) (claudeProcRecord, string) {
	if p.Start == "" {
		// Older callers and synthetic observations may omit Start. The kernel's
		// current token still lets Env fence both sides of its read.
		p.Start = procid.Start(p.PID)
	}
	config := ClaudeProcessHome(p, cwd)
	if config == "" {
		return claudeProcRecord{}, ""
	}
	b, err := readFileRange(filepath.Join(config, "sessions", strconv.Itoa(p.PID)+".json"), 0, manualHeadBytes)
	if err != nil {
		return claudeProcRecord{}, config
	}
	var record struct {
		PID             int    `json:"pid"`
		ProcStart       string `json:"procStart"`
		SessionID       string `json:"sessionId"`
		CWD             string `json:"cwd"`
		Status          string `json:"status"`
		StatusUpdatedAt any    `json:"statusUpdatedAt"`
		UpdatedAt       any    `json:"updatedAt"`
	}
	// Linux stores /proc stat's exact start token. Claude on Darwin uses
	// LC_ALL=C TZ=UTC ps lstart, at seconds precision; render the kernel start
	// in that format without executing ps or weakening the process identity.
	wantStart := p.Start
	if runtime.GOOS == "darwin" {
		started, ok := procid.Started(p.Start)
		if !ok {
			return claudeProcRecord{}, config
		}
		wantStart = started.UTC().Format(time.ANSIC)
	}
	if json.Unmarshal(b, &record) != nil || record.PID != p.PID || record.ProcStart != wantStart ||
		!manualSessionID(record.SessionID) || record.CWD == "" || !paths.SameDir(record.CWD, cwd) || procid.Start(p.PID) != p.Start {
		return claudeProcRecord{}, config
	}
	out := claudeProcRecord{sessionID: record.SessionID}
	switch strings.ToLower(strings.TrimSpace(record.Status)) {
	case "busy":
		out.status = "busy"
	case "idle":
		out.status = "idle"
	}
	if at := parseSessionTimestamp(record.StatusUpdatedAt); !at.IsZero() {
		out.statusAt = at
	} else if at := parseSessionTimestamp(record.UpdatedAt); !at.IsZero() {
		out.statusAt = at
	}
	return out, config
}

func parseSessionTimestamp(v any) time.Time {
	switch x := v.(type) {
	case float64:
		if x <= 0 {
			return time.Time{}
		}
		if x >= 1e12 {
			return time.UnixMilli(int64(x)).UTC()
		}
		return time.Unix(int64(x), 0).UTC()
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return time.Time{}
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC()
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			if n >= 1e12 {
				return time.UnixMilli(n).UTC()
			}
			return time.Unix(n, 0).UTC()
		}
	}
	return time.Time{}
}

// claudeForksSession reports `--fork-session`: the launch starts a new
// session that copies the one --resume names.
func claudeForksSession(argv []string) bool {
	for _, tok := range argv {
		if tok == "--fork-session" || strings.HasPrefix(tok, "--fork-session=") {
			return true
		}
	}
	return false
}

// newClaudeTranscript finds, in the observed process's config for cwd, the
// newest transcript created after the process started other than those in skip.
// Without the process start time, config, project directory, or file birth times
// there is no answer.
func newClaudeTranscript(p ForegroundProcess, cwd, config string, skip []string) (id, path string) {
	started, ok := procid.StartedAt(p.PID)
	if !ok || config == "" || cwd == "" {
		return "", ""
	}
	files, _ := filepath.Glob(filepath.Join(config, "projects", ClaudeProjectPath(cwd), "*.jsonl"))
	var newest time.Time
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		if slices.Contains(skip, name) || !manualSessionID(name) {
			continue
		}
		born, ok := fileBirth(f)
		if !ok || born.Before(started) {
			continue
		}
		if _, transcriptCWD, ok := claudeTranscriptIdentity(f); !ok || !paths.SameDir(transcriptCWD, cwd) {
			continue
		}
		info, err := os.Stat(f)
		if err != nil {
			continue
		}
		if info.ModTime().After(newest) {
			newest, id, path = info.ModTime(), name, f
		}
	}
	return id, path
}

// A helper can inherit the CLI's argv and transcript fd. Among processes
// proving the same native id, only their proven ancestor owns the binding;
// scan order must not let a transient child replace its PID. Independent
// processes or different native ids remain ambiguous.
func singleManualSession(found map[manualSessionKey]ManualSession, procs []ForegroundProcess) (ManualSession, bool) {
	id := ""
	for _, s := range found {
		if id != "" && s.ID != id {
			return ManualSession{}, false
		}
		id = s.ID
	}
	parents := make(map[int]int, len(procs))
	for _, p := range procs {
		parents[p.PID] = p.PPID
	}
	for _, candidate := range found {
		owner := true
		for _, other := range found {
			pid := other.PID
			for n := 0; n < len(procs) && pid > 0 && pid != candidate.PID; n++ {
				pid = parents[pid]
			}
			if pid != candidate.PID {
				owner = false
				break
			}
		}
		if owner {
			return candidate, true
		}
	}
	return ManualSession{}, false
}

// claudeSessionArgs reads the native id the user (or a wrapper CLI)
// passed on the command line. Only --session-id/--resume forms count; a
// prompt that mentions a UUID does not.
func claudeSessionArgs(argv []string) []string {
	var ids []string
	for i := 0; i < len(argv); i++ {
		tok := argv[i]
		var value string
		switch {
		case tok == "--session-id" || tok == "--resume" || tok == "-r":
			if i+1 < len(argv) {
				value = argv[i+1]
				i++
			}
		case strings.HasPrefix(tok, "--session-id="):
			value = strings.TrimPrefix(tok, "--session-id=")
		case strings.HasPrefix(tok, "--resume="):
			value = strings.TrimPrefix(tok, "--resume=")
		}
		if value = strings.TrimSpace(value); manualSessionID(value) {
			ids = append(ids, value)
		}
	}
	return ids
}

func manualSessionID(id string) bool {
	if id == "" || len(id) > 128 || id[0] == '-' {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func findClaudeTranscriptIn(home, id, cwd string) string {
	direct := filepath.Join(home, "projects", ClaudeProjectPath(cwd), id+".jsonl")
	if verifyClaudeTranscript(direct, id, cwd) {
		return direct
	}
	matches, _ := filepath.Glob(filepath.Join(home, "projects", "*", id+".jsonl"))
	for _, path := range matches {
		if verifyClaudeTranscript(path, id, cwd) {
			return path
		}
	}
	return ""
}

func verifyClaudeTranscript(path, id, cwd string) bool {
	gotID, headCWD, tailCWD, ok := claudeTranscriptCWDs(path)
	return ok && gotID == id && claudeTranscriptMatchesCWD(headCWD, tailCWD, cwd)
}

func claudeTranscriptMatchesCWD(headCWD, tailCWD, cwd string) bool {
	return (tailCWD != "" && paths.SameDir(tailCWD, cwd)) || (headCWD != "" && paths.SameDir(headCWD, cwd))
}

// claudeTranscriptIdentity reads the session id near the start and the latest
// cwd near the end. The start may still describe an earlier cwd after a
// resume, so the tail wins when both exist.
func claudeTranscriptIdentity(path string) (id, cwd string, ok bool) {
	id, headCWD, tailCWD, ok := claudeTranscriptCWDs(path)
	if tailCWD != "" {
		return id, tailCWD, ok
	}
	return id, headCWD, ok
}

var (
	manualMarkerSessionID     = []byte(`"sessionId"`)
	manualMarkerCWD           = []byte(`"cwd"`)
	manualMarkerAssistant     = []byte(`"assistant"`)
	manualMarkerMessage       = []byte(`"message"`)
	manualMarkerTurnContext   = []byte(`"turn_context"`)
	manualMarkerTokenCount    = []byte(`"token_count"`)
	manualMarkerThreadSetting = []byte(`"thread_settings_applied"`)
	manualMarkerModel         = []byte(`"model"`)
)

func scanLines(b []byte, visit func(line []byte)) {
	for len(b) > 0 {
		line := b
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			b = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			visit(line)
		}
	}
}

// claudeTranscriptCWDs returns both the initial cwd recorded in the head and
// the latest cwd recorded in the tail. A Bash tool `cd` inside Claude Code
// updates the virtual shell cwd on tail records while the CLI process's OS cwd
// and sessions/<pid>.json stay at the launch directory (headCWD).
func claudeTranscriptCWDs(path string) (id, headCWD, tailCWD string, ok bool) {
	head, err := readFileRange(path, 0, manualHeadBytes)
	if err != nil {
		return "", "", "", false
	}
	var meta struct {
		SessionID string `json:"sessionId"`
		CWD       string `json:"cwd"`
	}
	scanLines(head, func(line []byte) {
		if !bytes.Contains(line, manualMarkerSessionID) && !bytes.Contains(line, manualMarkerCWD) {
			return
		}
		meta.SessionID, meta.CWD = "", ""
		if json.Unmarshal(line, &meta) != nil {
			return
		}
		if id == "" {
			id = meta.SessionID
		}
		if meta.CWD != "" {
			if headCWD == "" {
				headCWD = meta.CWD
			}
			tailCWD = meta.CWD
		}
	})
	tail, err := readTail(path, manualHeadBytes)
	if err == nil {
		scanLines(tail, func(line []byte) {
			if !bytes.Contains(line, manualMarkerCWD) {
				return
			}
			meta.CWD = ""
			if json.Unmarshal(line, &meta) == nil && meta.CWD != "" {
				tailCWD = meta.CWD
			}
		})
	}
	return id, headCWD, tailCWD, id != "" && (headCWD != "" || tailCWD != "")
}

func codexHomeFor(transcript string) string {
	dir := filepath.Dir(transcript)
	for {
		if filepath.Base(dir) == "sessions" {
			return filepath.Dir(dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return home
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// --- transcript tail reading (metadata only) ---

type manualFileEntry struct {
	size        int64
	mod         time.Time
	usage       model.Usage
	hasUsage    bool
	title       string
	titleManual bool
	titles      *manualTitleReader
	// scanComplete is independent of warnings/count availability. A completed
	// scan with skipped records is cached too; only new bytes restart reads.
	scanComplete bool
	scanner      *CompactionScanner
}

var manualCache = struct {
	sync.Mutex
	files map[string]*manualFileEntry
}{files: map[string]*manualFileEntry{}}

func manualAnalysis(engine, path string) manualFileEntry {
	info, err := os.Stat(path)
	if err != nil {
		return manualFileEntry{}
	}
	key := engine + "\x00" + path
	manualCache.Lock()
	cached, seen := manualCache.files[key]
	if seen && cached.size == info.Size() && cached.mod.Equal(info.ModTime()) && cached.scanComplete {
		out := *cached
		manualCache.Unlock()
		return out
	}
	if !seen {
		cached = &manualFileEntry{}
		manualCache.files[key] = cached
	}
	// The scanner is created under the lock: two polls of one transcript
	// must share it, or each would count the file from its start.
	if engine != "claude" && cached.scanner == nil {
		cached.scanner = NewCompactionScanner(engine, path, 0)
	}
	if engine == "claude" && cached.titles == nil {
		cached.titles = &manualTitleReader{file: jsonlFile{path: path, maxOffset: compactScanMaxBytes, deadline: compactScanDeadline}}
	}
	e := *cached
	if len(manualCache.files) > 64 {
		for k := range manualCache.files {
			if k != key {
				delete(manualCache.files, k)
				break
			}
		}
	}
	manualCache.Unlock()

	e.size, e.mod = info.Size(), info.ModTime()
	if b, err := readTail(path, manualTailBytes); err == nil {
		e.usage, e.hasUsage = usageFromRecords(engine, b)
	}
	if !e.hasUsage && info.Size() > manualTailBytes {
		if b, err := readTail(path, manualWideTailBytes); err == nil {
			e.usage, e.hasUsage = usageFromRecords(engine, b)
		}
	}
	// Claude titles and compactions share this metadata pass: keeping an early
	// custom title adds no second scan of a long transcript. Both engines only
	// read appended metadata after the first bounded scan reached EOF.
	var count CompactionCount
	var scanErr error
	if e.titles != nil {
		e.title, e.titleManual, count, scanErr = e.titles.read()
	} else {
		count, scanErr = e.scanner.Read()
	}
	e.scanComplete = count.Known
	if count.Known && scanErr == nil {
		e.usage.Compactions = count.Count
		e.usage.CompactionNote = ""
	} else {
		e.usage.Compactions = -1
		if e.scanComplete && scanErr != nil {
			e.usage.CompactionNote = "原生记录读取警告：" + model.OneLine(scanErr.Error())
		} else {
			e.usage.CompactionNote = compactionPendingNote(count.Offset, info.Size(), errors.Is(scanErr, errTruncated))
		}
	}

	manualCache.Lock()
	entryCopy := e
	manualCache.files[key] = &entryCopy
	manualCache.Unlock()
	return e
}

func manualUsage(engine, path string) (model.Usage, bool) {
	e := manualAnalysis(engine, path)
	return e.usage, e.hasUsage
}

func manualClaudeTitle(path string) string {
	return manualAnalysis("claude", path).title
}

// ClaudeTailTitle is the native title of a Claude transcript (custom, AI or
// summary; cached by size and mtime). The historical name is kept for callers;
// title records are read incrementally so an early rename survives long logs.
func ClaudeTailTitle(path string) string { return manualClaudeTitle(path) }

// usageFromRecords keeps the latest native accounting in the tail. A tail
// without an accounting record is "unknown" (false), never zero usage.
// Compactions starts unknown: manualAnalysis fills it from the incremental
// CompactionScanner, which can prove the whole session's count unlike a tail.
func usageFromRecords(engine string, b []byte) (model.Usage, bool) {
	var u model.Usage
	u.Compactions = -1
	found := false
	scanLines(b, func(line []byte) {
		switch engine {
		case "claude":
			if !bytes.Contains(line, manualMarkerAssistant) || !bytes.Contains(line, manualMarkerMessage) {
				return
			}
		case "codex":
			if !bytes.Contains(line, manualMarkerTokenCount) && !bytes.Contains(line, manualMarkerTurnContext) &&
				!bytes.Contains(line, manualMarkerThreadSetting) && !bytes.Contains(line, manualMarkerModel) {
				return
			}
		}
		var o object
		if json.Unmarshal(line, &o) != nil {
			return
		}
		switch engine {
		case "claude":
			if str(o["type"]) != "assistant" {
				return
			}
			if name := claudeModel(obj(o["message"])); name != "" {
				u.Model = name
			}
			usage := obj(obj(o["message"])["usage"])
			if usage == nil {
				return
			}
			if total := claudeContextTokens(usage); total > 0 {
				u.Context = total
				u.At = when(o["timestamp"])
				found = true
			}
		case "codex":
			if name := codexCurrentModel(o); name != "" {
				u.Model = name
			}
			if str(o["type"]) == "turn_context" {
				return
			}
			if str(o["type"]) != "event_msg" {
				return
			}
			p := obj(o["payload"])
			if str(p["type"]) != "token_count" {
				return
			}
			info := obj(p["info"])
			if total, ok := nested(info, "last_token_usage", "total_tokens").(float64); ok {
				u.Context = int(total)
				u.At = when(o["timestamp"])
				u.Source = "codex"
				found = true
			}
			if window, ok := info["model_context_window"].(float64); ok {
				u.Window = int(window)
			}
			// The total is cumulative, so the tail's last one is the whole
			// session's; how many calls made it is not in the tail.
			if total, ok := codexTokensOf(info["total_token_usage"]); ok {
				u.Telemetry, u.Cache = total.telemetry(-1), total.cache(-1, -1)
			}
		}
	})
	return u, found
}

// manualTitleReader shares the managed title rules and the existing bounded
// JSONL reader. Titles and compaction counts use one bounded metadata scan;
// later reads continue from the held offset, never rescanning on append.
type manualTitleReader struct {
	sync.Mutex
	file        jsonlFile
	titles      claudeTitles
	compactions int
}

func (r *manualTitleReader) read() (string, bool, CompactionCount, error) {
	r.Lock()
	defer r.Unlock()
	read := func() error {
		return r.file.read(func(line []byte) bool {
			return bytes.Contains(line, []byte(`"custom-title"`)) ||
				bytes.Contains(line, []byte(`"ai-title"`)) || bytes.Contains(line, []byte(`"summary"`)) || compactionRelevant(line)
		}, func(o object) {
			r.titles.apply(o)
			if str(o["type"]) == "system" && str(o["subtype"]) == "compact_boundary" {
				r.compactions++
			}
		})
	}
	err := read()
	if errors.Is(err, errTruncated) {
		r.file = jsonlFile{path: r.file.path, maxOffset: r.file.maxOffset, deadline: r.file.deadline}
		r.titles = claudeTitles{}
		r.compactions = 0
		err = read()
	}
	// Completion controls caching; the separate warning still makes the
	// caller present the count as unknown when records had to be skipped.
	count := CompactionCount{Count: r.compactions, Known: r.file.eof, Offset: r.file.offset}
	return r.titles.title(), r.titles.customTitle != "", count, err
}

func scanRecords(b []byte, visit func(object)) {
	for len(b) > 0 {
		line := b
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			b = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var o object
		if json.Unmarshal(line, &o) == nil {
			visit(o)
		}
	}
}

func readTail(path string, max int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	start := info.Size() - max
	if start < 0 {
		start = 0
	}
	b, err := readFileRange(path, start, max)
	if err != nil {
		return nil, err
	}
	if start > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return nil, nil
		}
		b = b[i+1:]
	}
	return b, nil
}

func readFileRange(path string, offset, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(f, max))
}
