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
	Transcript string
	Usage      model.Usage
	HasUsage   bool
	Effort     string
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
	// configDir and procStart retain the resolved Claude config directory and
	// start token so RefreshManualSessionProcess can re-read sessions/<pid>.json
	// without lsof, /proc, or env inspection.
	configDir string
	procStart string
}

// Identity binds deferred input to the process and native conversation. The
// absolute kernel-epoch time is stable across readers, unlike Started's precise
// observation used to filter historical records.
func (s ManualSession) Identity() model.TerminalAgentIdentity {
	started, _ := procid.Started(s.ProcessStart)
	return model.TerminalAgentIdentity{Engine: s.Engine, PID: s.PID, Start: s.ProcessStart, Started: started.UTC(), Session: s.ID}
}

const (
	manualTailBytes  = 2 << 20   // latest usage for one cache entry
	manualHeadBytes  = 256 << 10 // identity records near the start
	manualProbeBytes = 16 << 10  // initial small probe for transcript head/tail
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
	return processEngine(procs, NewProcessClassifier().engine)
}

// ProcessClassifier is UnmanagedProcessEngine for many processes at once: the
// Agent profiles are read once, not once per process. MayBeAgent tells, from
// comm alone, whether a process needs its argv read to be classified.
type ProcessClassifier struct {
	commands map[string]string // command basename → engine
}

// commLen is the kernel's comm limit (TASK_COMM_LEN - 1).
const commLen = 15

type classifierConfigKey struct {
	path   string
	exists bool
	stamp  string
	ok     bool
}

var classifierCache struct {
	mu       sync.Mutex
	valid    bool
	cfg      classifierConfigKey
	pathEnv  string
	homeDir  string
	detected []CLI
	commands map[string]string
}

func classifierConfigStat() classifierConfigKey {
	path, err := ConfigPath()
	if err != nil {
		return classifierConfigKey{}
	}
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return classifierConfigKey{path: path, exists: false, ok: true}
	}
	if err != nil || !info.Mode().IsRegular() {
		return classifierConfigKey{path: path, exists: true, ok: false}
	}
	return classifierConfigKey{path: path, exists: true, stamp: taskFileStamp(info), ok: true}
}

func classifierCLIEqual(a, b []CLI) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name ||
			a[i].Engine != b[i].Engine ||
			a[i].Command != b[i].Command ||
			a[i].Path != b[i].Path ||
			a[i].Version != b[i].Version ||
			a[i].Available != b[i].Available ||
			a[i].Source != b[i].Source ||
			a[i].Alias != b[i].Alias ||
			a[i].real != b[i].real ||
			!slices.Equal(a[i].Links, b[i].Links) {
			return false
		}
	}
	return true
}

// classifierBuildCommands builds an immutable map from command basename to its
// engine: configured/detected profiles first (first profile of a command wins),
// then symlink aliases of detected CLIs (unless the catalog already names them),
// and finally agentCatalog defaults for unseen keys.
func classifierBuildCommands(detected []CLI) (map[string]string, bool) {
	out := map[string]string{}
	list, err := catalog(func() []CLI { return detected })
	if err == nil {
		for _, p := range list {
			name := filepath.Base(p.Command)
			if _, seen := out[name]; !seen && p.Command != "" && p.Engine != "" {
				out[name] = p.Engine
			}
		}
	}
	for _, d := range detected {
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
	for _, s := range agentCatalog {
		for _, cmd := range s.Commands {
			if _, seen := out[cmd]; !seen {
				out[cmd] = s.Engine
			}
		}
	}
	return out, err == nil
}

func classifierCachedCommands() map[string]string {
	detected := cachedDetectedCLIs()
	cfg := classifierConfigStat()
	pathEnv := os.Getenv("PATH")
	homeDir, _ := os.UserHomeDir()

	if cfg.ok {
		classifierCache.mu.Lock()
		if classifierCache.valid &&
			classifierCache.cfg == cfg &&
			classifierCache.pathEnv == pathEnv &&
			classifierCache.homeDir == homeDir &&
			classifierCLIEqual(classifierCache.detected, detected) {
			cmds := classifierCache.commands
			classifierCache.mu.Unlock()
			return cmds
		}
		classifierCache.mu.Unlock()
	}

	cmds, catalogOK := classifierBuildCommands(detected)

	if catalogOK && cfg.ok && classifierConfigStat() == cfg {
		saved := make([]CLI, len(detected))
		for i, d := range detected {
			d.Links = slices.Clone(d.Links)
			saved[i] = d
		}
		classifierCache.mu.Lock()
		classifierCache.valid = true
		classifierCache.cfg = cfg
		classifierCache.pathEnv = pathEnv
		classifierCache.homeDir = homeDir
		classifierCache.detected = saved
		classifierCache.commands = cmds
		classifierCache.mu.Unlock()
	}
	return cmds
}

// NewProcessClassifier snapshots the profiles and the CLI catalog.
func NewProcessClassifier() ProcessClassifier {
	return ProcessClassifier{commands: classifierCachedCommands()}
}

func (c ProcessClassifier) engine(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == "/" {
		return ""
	}
	switch e := c.commands[base]; e {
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
	s, ok, _ := manualSession(engine, procs, true, managedSessions)
	return s, ok
}

// BindManualSession is DetectManualSession without the title and usage, which
// read up to 2 MiB of the transcript tail: the binding evidence only, for a
// caller that keeps its own incremental record index.
func BindManualSession(engine string, procs []ForegroundProcess) (ManualSession, bool) {
	s, ok, _ := manualSession(engine, procs, false, nil)
	return s, ok
}

// BindManualSessionWithManaged is BindManualSession while excluding
// managedSessions from new-transcript discovery (as in DetectManualSession),
// without performing transcript tail enrichment reads.
func BindManualSessionWithManaged(engine string, procs []ForegroundProcess, managedSessions ...string) (ManualSession, bool) {
	s, ok, _ := manualSession(engine, procs, false, managedSessions)
	return s, ok
}

// BindManualSessionProbe is BindManualSessionWithManaged that also reports
// probeDegraded when no session was bound and at least one candidate process
// experienced a transient FD probe failure (e.g. Darwin lsof truncation or
// timeout). Callers may use probeDegraded to preserve a live same-incarnation
// cached binding instead of clobbering it.
func BindManualSessionProbe(engine string, procs []ForegroundProcess, managedSessions ...string) (ManualSession, bool, bool) {
	return manualSession(engine, procs, false, managedSessions)
}

// EnrichManualSession attaches transcript title and (when wantUsage is true)
// usage metadata to a bound ManualSession. Codex always populates the
// stat-cached thread title and only scans rollout usage when wantUsage is true;
// Claude runs manualAnalysis only when wantUsage is true.
func EnrichManualSession(s ManualSession, wantUsage bool) ManualSession {
	switch s.Engine {
	case "codex":
		if s.Transcript != "" {
			s.Title = codexThreadTitle(codexHomeFor(s.Transcript), s.ID)
			if wantUsage {
				metadata := manualAnalysis("codex", s.Transcript)
				s.Usage, s.HasUsage, s.Effort = metadata.usage, metadata.hasUsage, metadata.effort
			}
		}
	case "claude":
		if wantUsage && s.Transcript != "" {
			metadata := manualAnalysis("claude", s.Transcript)
			s.Title, s.TitleManual = metadata.title, metadata.titleManual
			s.Usage, s.HasUsage, s.Effort = metadata.usage, metadata.hasUsage, metadata.effort
		}
	}
	return s
}

// RefreshManualSessionProcess refreshes Claude's live process status from
// <configDir>/sessions/<pid>.json without lsof, /proc, or env inspection. It
// returns (_, false) when the cached binding is invalidated (for example,
// sessionId changed or a process-session-file record vanished/became invalid),
// and is a no-op when configDir is empty.
func RefreshManualSessionProcess(s ManualSession) (ManualSession, bool) {
	if s.Engine != "claude" || s.configDir == "" || s.PID <= 0 {
		return s, true
	}
	start := s.ProcessStart
	if start == "" {
		start = s.procStart
	}
	if start == "" {
		return s, true
	}
	rec, ok := readClaudeProcRecord(s.configDir, s.PID, start, s.CWD)
	if !ok {
		if s.Binding == "process-session-file" {
			return ManualSession{}, false
		}
		s.ProcessStatus = ""
		s.ProcessStatusAt = time.Time{}
		return s, true
	}
	if rec.sessionID != s.ID {
		return ManualSession{}, false
	}
	s.ProcessStatus = rec.status
	s.ProcessStatusAt = rec.statusAt
	return s, true
}

func manualSession(engine string, procs []ForegroundProcess, enrich bool, managedSessions []string) (ManualSession, bool, bool) {
	if len(procs) == 0 {
		return ManualSession{}, false, false
	}
	// Only processes that themselves prove this engine are candidates. This
	// keeps Darwin's lsof reads scoped to the confirmed CLI process instead
	// of the idle shell or an unrelated foreground helper.
	classify := NewProcessClassifier()
	candidates := make([]ForegroundProcess, 0, len(procs))
	for _, p := range procs {
		if e, _ := classify.Engine(p); e == engine {
			candidates = append(candidates, p)
		}
	}
	if len(candidates) == 0 {
		return ManualSession{}, false, false
	}
	var found map[manualSessionKey]ManualSession
	var degraded bool
	switch engine {
	case "codex":
		found, degraded = codexManualSession(candidates, enrich)
	case "claude":
		found, degraded = claudeManualSession(candidates, enrich, managedSessions)
	}
	if ms, ok := singleManualSession(found, procs); ok {
		return ms, true, false
	}
	return ManualSession{}, false, degraded
}

var observeProcessFDs = procid.ObserveFDs

// sessionFacts reads start, cwd and open files from one observation. Linux
// reads /proc; Darwin resolves cwd via PROC_PIDVNODEPATHINFO and runs one
// bounded filtered lsof. fdsOK reports whether the open-FD probe succeeded.
func sessionFacts(p ForegroundProcess) (cwd string, fds []string, fdsOK bool) {
	start, cwd, fds, fdsOK, ok := observeProcessFDs(p.PID)
	if !ok || start == "" {
		return "", nil, false
	}
	if p.Start != "" && start != p.Start {
		return "", nil, false
	}
	if p.Start == "" && p.CWD != "" {
		cwd = p.CWD
	}
	return cwd, fds, fdsOK
}

type manualSessionKey struct {
	ID  string
	PID int
}

func codexManualSession(procs []ForegroundProcess, enrich bool) (map[manualSessionKey]ManualSession, bool) {
	found := map[manualSessionKey]ManualSession{}
	degraded := false
	add := func(p ForegroundProcess, id, cwd, path, binding string) {
		s := ManualSession{Engine: "codex", ID: id, PID: p.PID, ProcessStart: p.Start, CWD: cwd, Transcript: path, Binding: binding}
		if p.Start != "" {
			s.Started, _ = procid.StartedAtToken(p.Start)
		} else {
			s.Started, _ = procid.StartedAt(p.PID)
		}
		if enrich {
			s = EnrichManualSession(s, true)
		}
		found[manualSessionKey{id, p.PID}] = s
	}
	for _, p := range procs {
		cwd, fds, fdsOK := sessionFacts(p)
		bound := false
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
			add(p, id, cwd, path, "process-fd")
			bound = true
		}
		if !bound && cwd != "" {
			if ids := codexResumeArgs(p.Argv); len(ids) > 0 {
				if home := CodexProcessHome(p, cwd); home != "" {
					for _, id := range ids {
						path := codexFindTranscriptFallback(home, id)
						if path == "" {
							continue
						}
						meta, err := readCodexMeta(path)
						if err != nil {
							continue
						}
						if str(meta["parent_thread_id"]) != "" ||
							str(nested(meta["source"], "subagent", "thread_spawn", "parent_thread_id")) != "" {
							continue
						}
						metaID, metaCWD := str(meta["id"]), str(meta["cwd"])
						if metaID != id || metaCWD == "" || !paths.SameDir(metaCWD, cwd) {
							continue
						}
						add(p, id, cwd, path, "argv-session")
						bound = true
					}
				}
			}
		}
		if !bound && !fdsOK {
			degraded = true
		}
	}
	return found, degraded
}

func claudeManualSession(procs []ForegroundProcess, enrich bool, managedSessions []string) (map[manualSessionKey]ManualSession, bool) {
	found := map[manualSessionKey]ManualSession{}
	degraded := false
	add := func(p ForegroundProcess, id, cwd, path, binding, configDir, procStart string, rec claudeProcRecord) {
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
			configDir:       configDir,
			procStart:       procStart,
		}
		if p.Start != "" {
			s.Started, _ = procid.StartedAtToken(p.Start)
		} else {
			s.Started, _ = procid.StartedAt(p.PID)
		}
		if enrich {
			s = EnrichManualSession(s, true)
		}
		found[manualSessionKey{id, p.PID}] = s
	}
	for _, p := range procs {
		cwd, fds, fdsOK := sessionFacts(p)
		procRec, config, procStart := claudeProcessSession(p, cwd)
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
				return nil, false
			}
			add(p, fdID, cwd, path, "process-fd", config, procStart, procRec)
			held = true
		}
		if held {
			continue
		}
		if id != "" {
			path := findClaudeTranscriptIn(config, id, cwd)
			if path == "" && config != "" && cwd != "" {
				path = ClaudeTranscriptPath(config, cwd, id)
			}
			add(p, id, cwd, path, "process-session-file", config, procStart, procRec)
			continue
		}
		bound := false
		if config != "" {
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
					add(p, id, cwd, path, "argv-session", config, procStart, claudeProcRecord{})
					argvBound = id
					bound = true
				}
			}
			if len(ids) > 0 || fork {
				// A session this process created since it started: the fork itself, or
				// the one /clear (or /resume) moved it to. The newest one is current.
				if id, path := newClaudeTranscript(p, cwd, config, append(slices.Clone(argvIDs), managedSessions...)); id != "" {
					if argvBound != "" {
						delete(found, manualSessionKey{argvBound, p.PID})
					}
					add(p, id, cwd, path, "new-transcript", config, procStart, claudeProcRecord{})
					bound = true
				}
			}
		}
		if !bound && !fdsOK {
			degraded = true
		}
	}
	return found, degraded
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
// CodexProcessHome resolves Codex's native home directory from a live
// process's own start-fenced environment (CODEX_HOME, else $HOME/.codex).
func CodexProcessHome(p ForegroundProcess, cwd string) string {
	if cwd == "" {
		return ""
	}
	if p.Start == "" {
		p.Start = procid.Start(p.PID)
	}
	env, ok := procid.Env(p.PID, p.Start, "CODEX_HOME", "HOME")
	if !ok {
		return ""
	}
	home := env["CODEX_HOME"]
	if home == "" {
		if !filepath.IsAbs(env["HOME"]) {
			return ""
		}
		home = filepath.Join(env["HOME"], ".codex")
	} else if !filepath.IsAbs(home) {
		home = filepath.Join(cwd, home)
	}
	return home
}

func isCodexValueFlag(tok string) bool {
	switch tok {
	case "-c", "--config", "-m", "--model", "-p", "--profile", "-C", "--cd",
		"-s", "--sandbox", "-a", "--ask-for-approval", "--add-dir", "-i", "--image":
		return true
	}
	return false
}

// codexResumeArgs extracts an explicit session ID from `codex [opts] resume [opts] <id>`.
// It skips known value-taking flags, returns nil on `--last` (no explicit ID),
// and validates candidates with manualSessionID (rejecting flags and paths).
func codexResumeArgs(argv []string) []string {
	args := InvocationArgs(argv)
	if len(args) == 0 {
		return nil
	}
	resumeIdx := -1
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "" {
			continue
		}
		if tok == "--" {
			return nil
		}
		if isCodexValueFlag(tok) {
			i++
			continue
		}
		if strings.HasPrefix(tok, "-") {
			continue
		}
		if tok == "resume" {
			resumeIdx = i
		}
		break
	}
	if resumeIdx < 0 {
		return nil
	}
	var candidate string
	afterDashDash := false
	for i := resumeIdx + 1; i < len(args); i++ {
		tok := args[i]
		if tok == "" {
			continue
		}
		if !afterDashDash {
			if tok == "--" {
				afterDashDash = true
				continue
			}
			if tok == "--last" || strings.HasPrefix(tok, "--last=") {
				return nil
			}
			if isCodexValueFlag(tok) {
				i++
				continue
			}
			if strings.HasPrefix(tok, "-") {
				continue
			}
		}
		if candidate == "" {
			candidate = strings.TrimSpace(tok)
		}
	}
	if !manualSessionID(candidate) {
		return nil
	}
	return []string{candidate}
}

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

func claudeProcessSession(p ForegroundProcess, cwd string) (claudeProcRecord, string, string) {
	if p.Start == "" {
		// Older callers and synthetic observations may omit Start. The kernel's
		// current token still lets Env fence both sides of its read.
		p.Start = procid.Start(p.PID)
	}
	config := ClaudeProcessHome(p, cwd)
	if config == "" {
		return claudeProcRecord{}, "", p.Start
	}
	rec, ok := readClaudeProcRecord(config, p.PID, p.Start, cwd)
	if !ok || procid.Start(p.PID) != p.Start {
		return claudeProcRecord{}, config, p.Start
	}
	return rec, config, p.Start
}

func readClaudeProcRecord(config string, pid int, start, cwd string) (claudeProcRecord, bool) {
	b, err := readFileRange(filepath.Join(config, "sessions", strconv.Itoa(pid)+".json"), 0, manualHeadBytes)
	if err != nil {
		return claudeProcRecord{}, false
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
	wantStart := start
	if runtime.GOOS == "darwin" {
		started, ok := procid.Started(start)
		if !ok {
			return claudeProcRecord{}, false
		}
		wantStart = started.UTC().Format(time.ANSIC)
	}
	if json.Unmarshal(b, &record) != nil || record.PID != pid || record.ProcStart != wantStart ||
		!manualSessionID(record.SessionID) || record.CWD == "" || (cwd != "" && !paths.SameDir(record.CWD, cwd)) {
		return claudeProcRecord{}, false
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
	return out, true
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
	var started time.Time
	var ok bool
	if p.Start != "" {
		started, ok = procid.StartedAtToken(p.Start)
	} else {
		started, ok = procid.StartedAt(p.PID)
	}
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
		if _, headCWD, tailCWD, ok := claudeTranscriptCWDs(f); !ok || !claudeTranscriptMatchesCWD(headCWD, tailCWD, cwd) {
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
	if cwd != "" {
		if realCWD, err := filepath.EvalSymlinks(cwd); err == nil && realCWD != "" && realCWD != cwd {
			realDirect := filepath.Join(home, "projects", ClaudeProjectPath(realCWD), id+".jsonl")
			if verifyClaudeTranscript(realDirect, id, cwd) {
				return realDirect
			}
		}
	}
	for _, path := range claudeCandidateTranscripts(home, id) {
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

var (
	manualMarkerSessionID     = []byte(`"sessionId"`)
	manualMarkerCWD           = []byte(`"cwd"`)
	manualMarkerAssistant     = []byte(`"assistant"`)
	manualMarkerMessage       = []byte(`"message"`)
	manualMarkerTurnContext   = []byte(`"turn_context"`)
	manualMarkerTokenCount         = []byte(`"token_count"`)
	manualMarkerThreadSetting      = []byte(`"thread_settings_applied"`)
	manualMarkerLocalCommandStdout = []byte(`local-command-stdout`)
	manualMarkerEffort             = []byte(`"effort"`)
	manualMarkerReasoningEffort    = []byte(`"reasoning_effort"`)
)

// manualScanLinesReverse visits non-empty trimmed lines in b from last to first.
// Returning false stops the scan early.
func manualScanLinesReverse(b []byte, visit func(line []byte) bool) {
	for len(b) > 0 {
		var line []byte
		if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
			line, b = b[i+1:], b[:i]
		} else {
			line, b = b, nil
		}
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			if !visit(line) {
				return
			}
		}
	}
}

type claudeTranscriptCWDCacheEntry struct {
	size    int64
	modNano int64
	id      string
	headCWD string
	tailCWD string
	ok      bool
}

var claudeTranscriptCWDCache = struct {
	mu      sync.Mutex
	entries map[string]claudeTranscriptCWDCacheEntry
}{}

// claudeTranscriptCWDs returns both the initial cwd recorded in the head and
// the latest cwd recorded in the tail. A Bash tool `cd` inside Claude Code
// updates the virtual shell cwd on tail records while the CLI process's OS cwd
// and sessions/<pid>.json stay at the launch directory (headCWD).
func claudeTranscriptCWDs(path string) (id, headCWD, tailCWD string, ok bool) {
	statInfo, err := os.Stat(path)
	if err != nil || statInfo.Size() <= 0 {
		return "", "", "", false
	}
	claudeTranscriptCWDCache.mu.Lock()
	if claudeTranscriptCWDCache.entries != nil {
		if ent, hit := claudeTranscriptCWDCache.entries[path]; hit && ent.size == statInfo.Size() && ent.modNano == statInfo.ModTime().UnixNano() {
			claudeTranscriptCWDCache.mu.Unlock()
			return ent.id, ent.headCWD, ent.tailCWD, ent.ok
		}
	}
	claudeTranscriptCWDCache.mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return "", "", "", false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", "", "", false
	}
	size := info.Size()
	if size <= 0 {
		return "", "", "", false
	}

	var meta struct {
		SessionID string `json:"sessionId"`
		CWD       string `json:"cwd"`
	}
	scanHead := func(b []byte) {
		for len(b) > 0 && (id == "" || headCWD == "") {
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
			if !bytes.Contains(line, manualMarkerSessionID) && !bytes.Contains(line, manualMarkerCWD) {
				continue
			}
			meta.SessionID, meta.CWD = "", ""
			if json.Unmarshal(line, &meta) != nil {
				continue
			}
			if id == "" {
				id = meta.SessionID
			}
			if headCWD == "" && meta.CWD != "" {
				headCWD = meta.CWD
			}
		}
	}
	findTailCWD := func(b []byte) string {
		var found string
		manualScanLinesReverse(b, func(line []byte) bool {
			if !bytes.Contains(line, manualMarkerCWD) {
				return true
			}
			meta.CWD = ""
			if json.Unmarshal(line, &meta) == nil && meta.CWD != "" {
				found = meta.CWD
				return false
			}
			return true
		})
		return found
	}

	headLimit := min(size, int64(manualHeadBytes))
	probeLen := min(headLimit, int64(manualProbeBytes))
	head, err := manualReadAtMost(f, 0, probeLen)
	if err != nil {
		return "", "", "", false
	}
	scanHead(head)

	fullHeadLoaded := int64(len(head)) >= headLimit
	if (id == "" || headCWD == "") && !fullHeadLoaded {
		fullHead, err := manualReadAtMost(f, 0, headLimit)
		if err != nil {
			return "", "", "", false
		}
		head = fullHead
		fullHeadLoaded = true
		id, headCWD = "", ""
		scanHead(head)
	}

	if int64(len(head)) >= size {
		tailCWD = findTailCWD(head)
	} else {
		readTailSlice := func(limit int64) []byte {
			start := size - limit
			if start < 0 {
				start = 0
			}
			b, err := manualReadAtMost(f, start, size-start)
			if err != nil {
				return nil
			}
			if start > 0 {
				i := bytes.IndexByte(b, '\n')
				if i < 0 {
					return nil
				}
				b = b[i+1:]
			}
			return b
		}
		tailCWD = findTailCWD(readTailSlice(manualProbeBytes))
		if tailCWD == "" && size > manualProbeBytes {
			tailCWD = findTailCWD(readTailSlice(manualHeadBytes))
		}
		if tailCWD == "" {
			if !fullHeadLoaded {
				if fullHead, err := manualReadAtMost(f, 0, headLimit); err == nil {
					head = fullHead
					fullHeadLoaded = true
				}
			}
			tailCWD = findTailCWD(head)
		}
	}

	resOK := id != "" && (headCWD != "" || tailCWD != "")
	claudeTranscriptCWDCache.mu.Lock()
	if claudeTranscriptCWDCache.entries == nil {
		claudeTranscriptCWDCache.entries = map[string]claudeTranscriptCWDCacheEntry{}
	}
	if len(claudeTranscriptCWDCache.entries) >= 4096 {
		clear(claudeTranscriptCWDCache.entries)
	}
	claudeTranscriptCWDCache.entries[path] = claudeTranscriptCWDCacheEntry{
		size:    size,
		modNano: info.ModTime().UnixNano(),
		id:      id,
		headCWD: headCWD,
		tailCWD: tailCWD,
		ok:      resOK,
	}
	claudeTranscriptCWDCache.mu.Unlock()
	return id, headCWD, tailCWD, resOK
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
	size           int64
	mod            time.Time
	identity       os.FileInfo
	usageOffset    int64
	usageAnchor    [64]byte
	usageAnchorLen int
	usage          model.Usage
	hasUsage       bool
	effort         string
	title          string
	titleManual    bool
	titles         *manualTitleReader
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
	sameFile := seen && cached.identity != nil && os.SameFile(cached.identity, info) && cached.size == info.Size() && cached.mod.Equal(info.ModTime())
	if sameFile && cached.scanComplete {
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

	// Fast-path 1: !scanComplete and file unchanged — reuse e.usage as-is and
	// only advance the incremental title/compaction scanner.
	// Fast-path 2: same inode grew within manualTailBytes and trailing 64-byte
	// anchor at usageOffset matches — reverse-scan only the appended delta.
	deltaOK := false
	if !sameFile && e.identity != nil && e.usageAnchorLen > 0 && os.SameFile(e.identity, info) && info.Size() > e.size && info.Size() >= e.usageOffset && info.Size()-e.usageOffset <= manualTailBytes {
		if f, err := os.Open(path); err == nil {
			fi, statErr := f.Stat()
			if statErr == nil && os.SameFile(e.identity, fi) && fi.Size() > e.size && fi.Size() >= e.usageOffset && fi.Size()-e.usageOffset <= manualTailBytes {
				anchorLen := e.usageAnchorLen
				readStart := e.usageOffset - int64(anchorLen)
				want := fi.Size() - readStart
				if buf, readErr := manualReadAtMost(f, readStart, want); readErr == nil && int64(len(buf)) == want && len(buf) >= anchorLen && bytes.Equal(buf[:anchorLen], e.usageAnchor[:anchorLen]) {
					delta := buf[anchorLen:]
					if len(delta) > 0 {
						patch := manualUsagePatchFromRecords(engine, delta)
						manualApplyUsagePatch(&e.usage, &e.hasUsage, patch)
						if patch.hasEffort {
							e.effort = patch.effort
						}
						if lastNL := bytes.LastIndexByte(delta, '\n'); lastNL >= 0 {
							end := anchorLen + lastNL + 1
							e.usageOffset = readStart + int64(end)
							aStart := end - len(e.usageAnchor)
							if aStart < 0 {
								aStart = 0
							}
							e.usageAnchorLen = copy(e.usageAnchor[:], buf[aStart:end])
						}
					}
					e.identity = fi
					e.size, e.mod = fi.Size(), fi.ModTime()
					deltaOK = true
				}
			}
			f.Close()
		}
	}
	if !sameFile && !deltaOK {
		// Clear identity before reading so failed reads are never cached.
		e.identity = nil
		e.usageOffset = 0
		e.usageAnchor = [64]byte{}
		e.usageAnchorLen = 0
		e.usage = model.Usage{Compactions: -1}
		e.hasUsage = false
		e.effort = ""
		e.size, e.mod = info.Size(), info.ModTime()
		if snap, err := manualReadTailSnap(path, manualTailBytes); err == nil {
			e.usage, e.hasUsage, e.effort = usageAndEffortFromRecords(engine, snap.data)
			e.identity = snap.identity
			e.size, e.mod = snap.size, snap.mod
			e.usageOffset = snap.offset
			e.usageAnchor = snap.anchor
			e.usageAnchorLen = snap.anchorLen
			if !e.hasUsage && snap.size > manualTailBytes {
				if wide, err := manualReadTailSnap(path, manualWideTailBytes); err == nil {
					e.usage, e.hasUsage, e.effort = usageAndEffortFromRecords(engine, wide.data)
					e.identity = wide.identity
					e.size, e.mod = wide.size, wide.mod
					e.usageOffset = wide.offset
					e.usageAnchor = wide.anchor
					e.usageAnchorLen = wide.anchorLen
				} else {
					e.identity = nil
				}
			}
		}
	}
	if e.usageOffset < e.size {
		e.usageAnchorLen = 0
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
			e.usage.CompactionNote = compactionPendingNote(count.Offset, e.size, errors.Is(scanErr, errTruncated))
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

type manualUsagePatch struct {
	hasModel   bool
	model      string
	hasEffort  bool
	effort     string
	hasContext bool
	context    int
	at         time.Time
	source     string
	hasWindow  bool
	window     int
	hasTotal   bool
	telemetry  *model.TelemetryUsage
	cache      *model.PromptCache
}

type manualClaudeUsageRecord struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	Timestamp string `json:"timestamp"`
	Effort    string `json:"effort"`
	Content   any    `json:"content"`
	Message   *struct {
		Model   string `json:"model"`
		Content any    `json:"content"`
		Usage   *struct {
			InputTokens              float64 `json:"input_tokens"`
			CacheCreationInputTokens float64 `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     float64 `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

type manualCodexUsageRecord struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Payload   *struct {
		Type              string `json:"type"`
		Model             string `json:"model"`
		Effort            string `json:"effort"`
		ReasoningEffort   string `json:"reasoning_effort"`
		CollaborationMode *struct {
			Settings *struct {
				ReasoningEffort string `json:"reasoning_effort"`
			} `json:"settings"`
		} `json:"collaboration_mode"`
		ThreadSettings *struct {
			Model             string `json:"model"`
			Effort            string `json:"effort"`
			ReasoningEffort   string `json:"reasoning_effort"`
			CollaborationMode *struct {
				Settings *struct {
					ReasoningEffort string `json:"reasoning_effort"`
				} `json:"settings"`
			} `json:"collaboration_mode"`
		} `json:"thread_settings"`
		Info *struct {
			LastTokenUsage *struct {
				TotalTokens *float64 `json:"total_tokens"`
			} `json:"last_token_usage"`
			ModelContextWindow *float64 `json:"model_context_window"`
			TotalTokenUsage    *struct {
				InputTokens           *float64 `json:"input_tokens"`
				CachedInputTokens     *float64 `json:"cached_input_tokens"`
				CacheWriteInputTokens *float64 `json:"cache_write_input_tokens"`
				OutputTokens          *float64 `json:"output_tokens"`
			} `json:"total_token_usage"`
		} `json:"info"`
	} `json:"payload"`
}

func manualUsagePatchFromRecords(engine string, b []byte) manualUsagePatch {
	var patch manualUsagePatch
	manualScanLinesReverse(b, func(line []byte) bool {
		switch engine {
		case "claude":
			needUsage := !(patch.hasModel && patch.hasContext)
			hasAssistant := bytes.Contains(line, manualMarkerAssistant) && bytes.Contains(line, manualMarkerMessage) && (needUsage || (!patch.hasEffort && bytes.Contains(line, manualMarkerEffort)))
			hasLocalCmd := !patch.hasEffort && bytes.Contains(line, manualMarkerLocalCommandStdout)
			if !hasAssistant && !hasLocalCmd {
				return true
			}
			var rec manualClaudeUsageRecord
			if json.Unmarshal(line, &rec) != nil {
				return true
			}
			if !patch.hasEffort && hasLocalCmd {
				var text string
				switch {
				case rec.Type == "user" && rec.Message != nil:
					text, _ = rec.Message.Content.(string)
				case rec.Type == "system" && rec.Subtype == "local_command":
					text, _ = rec.Content.(string)
				}
				if effort := claudeEffortFromLocalCommand(text); effort != "" {
					patch.effort = effort
					patch.hasEffort = true
				}
			}
			if rec.Type != "assistant" || rec.Message == nil {
				return !(patch.hasModel && patch.hasContext && patch.hasEffort)
			}
			if !patch.hasEffort {
				if effort := model.Clip(model.OneLine(rec.Effort), 40); effort != "" {
					patch.effort = effort
					patch.hasEffort = true
				}
			}
			if !patch.hasModel && rec.Message.Model != "" && rec.Message.Model != "<synthetic>" {
				if name := model.Clip(model.OneLine(rec.Message.Model), 120); name != "" {
					patch.model = name
					patch.hasModel = true
				}
			}
			if !patch.hasContext && rec.Message.Usage != nil {
				total := int(rec.Message.Usage.InputTokens) +
					int(rec.Message.Usage.CacheCreationInputTokens) +
					int(rec.Message.Usage.CacheReadInputTokens)
				if total > 0 {
					patch.context = total
					patch.at, _ = time.Parse(time.RFC3339Nano, rec.Timestamp)
					patch.hasContext = true
				}
			}
			return !(patch.hasModel && patch.hasContext && patch.hasEffort)
		case "codex":
			needUsage := !(patch.hasModel && patch.hasContext && patch.hasWindow && patch.hasTotal)
			if !needUsage {
				if patch.hasEffort {
					return false
				}
				if (!bytes.Contains(line, manualMarkerTurnContext) && !bytes.Contains(line, manualMarkerThreadSetting)) ||
					(!bytes.Contains(line, manualMarkerEffort) && !bytes.Contains(line, manualMarkerReasoningEffort)) {
					return true
				}
			} else if !bytes.Contains(line, manualMarkerTokenCount) && !bytes.Contains(line, manualMarkerTurnContext) &&
				!bytes.Contains(line, manualMarkerThreadSetting) {
				return true
			}
			var rec manualCodexUsageRecord
			if json.Unmarshal(line, &rec) != nil || rec.Payload == nil {
				return true
			}
			switch rec.Type {
			case "turn_context":
				if !patch.hasModel {
					if name := model.Clip(model.OneLine(rec.Payload.Model), 120); name != "" {
						patch.model = name
						patch.hasModel = true
					}
				}
				if !patch.hasEffort {
					collabEffort := ""
					if rec.Payload.CollaborationMode != nil && rec.Payload.CollaborationMode.Settings != nil {
						collabEffort = rec.Payload.CollaborationMode.Settings.ReasoningEffort
					}
					if effort := model.Clip(model.OneLine(firstNonEmpty(rec.Payload.Effort, rec.Payload.ReasoningEffort, collabEffort)), 40); effort != "" {
						patch.effort = effort
						patch.hasEffort = true
					}
				}
			case "event_msg":
				switch rec.Payload.Type {
				case "thread_settings_applied":
					if rec.Payload.ThreadSettings != nil {
						if !patch.hasModel {
							if name := model.Clip(model.OneLine(rec.Payload.ThreadSettings.Model), 120); name != "" {
								patch.model = name
								patch.hasModel = true
							}
						}
						if !patch.hasEffort {
							collabEffort := ""
							if rec.Payload.ThreadSettings.CollaborationMode != nil && rec.Payload.ThreadSettings.CollaborationMode.Settings != nil {
								collabEffort = rec.Payload.ThreadSettings.CollaborationMode.Settings.ReasoningEffort
							}
							if effort := model.Clip(model.OneLine(firstNonEmpty(rec.Payload.ThreadSettings.Effort, rec.Payload.ThreadSettings.ReasoningEffort, collabEffort)), 40); effort != "" {
								patch.effort = effort
								patch.hasEffort = true
							}
						}
					}
				case "token_count":
					info := rec.Payload.Info
					if info == nil {
						return true
					}
					if !patch.hasContext && info.LastTokenUsage != nil && info.LastTokenUsage.TotalTokens != nil {
						patch.context = int(*info.LastTokenUsage.TotalTokens)
						patch.at, _ = time.Parse(time.RFC3339Nano, rec.Timestamp)
						patch.source = "codex"
						patch.hasContext = true
					}
					if !patch.hasWindow && info.ModelContextWindow != nil {
						patch.window = int(*info.ModelContextWindow)
						patch.hasWindow = true
					}
					if !patch.hasTotal && info.TotalTokenUsage != nil && info.TotalTokenUsage.InputTokens != nil {
						ct := codexTokens{Input: int64(*info.TotalTokenUsage.InputTokens)}
						if info.TotalTokenUsage.CachedInputTokens != nil {
							ct.Read = int64(*info.TotalTokenUsage.CachedInputTokens)
							ct.Cached = true
						}
						if info.TotalTokenUsage.CacheWriteInputTokens != nil {
							ct.Write = int64(*info.TotalTokenUsage.CacheWriteInputTokens)
						}
						if info.TotalTokenUsage.OutputTokens != nil {
							ct.Output = int64(*info.TotalTokenUsage.OutputTokens)
						}
						// Single hasTotal flag keeps Telemetry and Cache atomic so a newer
						// total_token_usage without cached_input_tokens clears Cache to nil.
						patch.telemetry = ct.telemetry(-1)
						patch.cache = ct.cache(-1, -1)
						patch.hasTotal = true
					}
				}
			}
			return !(patch.hasModel && patch.hasContext && patch.hasWindow && patch.hasTotal && patch.hasEffort)
		}
		return false
	})
	return patch
}

func manualApplyUsagePatch(u *model.Usage, hasUsage *bool, p manualUsagePatch) {
	if p.hasModel {
		u.Model = p.model
	}
	if p.hasContext {
		u.Context = p.context
		u.At = p.at
		if p.source != "" {
			u.Source = p.source
		}
		*hasUsage = true
	}
	if p.hasWindow {
		u.Window = p.window
	}
	if p.hasTotal {
		u.Telemetry = p.telemetry
		u.Cache = p.cache
	}
}

// usageFromRecords keeps the latest native accounting in the tail. A tail
// without an accounting record is "unknown" (false), never zero usage.
// Compactions starts unknown: manualAnalysis fills it from the incremental
// CompactionScanner, which can prove the whole session's count unlike a tail.
func usageFromRecords(engine string, b []byte) (model.Usage, bool) {
	u, hasUsage, _ := usageAndEffortFromRecords(engine, b)
	return u, hasUsage
}

func usageAndEffortFromRecords(engine string, b []byte) (model.Usage, bool, string) {
	u := model.Usage{Compactions: -1}
	hasUsage := false
	patch := manualUsagePatchFromRecords(engine, b)
	manualApplyUsagePatch(&u, &hasUsage, patch)
	return u, hasUsage, patch.effort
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
			if bytes.Contains(line, []byte(`"custom-title"`)) ||
				bytes.Contains(line, []byte(`"ai-title"`)) || bytes.Contains(line, []byte(`"summary"`)) || compactionRelevant(line) {
				return true
			}
			if len(line) == 0 || line[len(line)-1] != '\n' {
				t0, _, _ := codexLeadingTypes(line)
				if len(t0) > 0 {
					switch string(t0) {
					case "custom-title", "ai-title", "summary":
						return true
					default:
						return false
					}
				}
				return true
			}
			return false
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

type manualTailSnap struct {
	data      []byte
	identity  os.FileInfo
	size      int64
	mod       time.Time
	offset    int64
	anchor    [64]byte
	anchorLen int
}

func manualReadTailSnap(path string, max int64) (manualTailSnap, error) {
	f, err := os.Open(path)
	if err != nil {
		return manualTailSnap{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return manualTailSnap{}, err
	}
	size := fi.Size()
	start := size - max
	if start < 0 {
		start = 0
	}
	raw, err := manualReadAtMost(f, start, size-start)
	if err != nil {
		return manualTailSnap{}, err
	}
	snap := manualTailSnap{
		identity: fi,
		size:     size,
		mod:      fi.ModTime(),
	}
	if lastNL := bytes.LastIndexByte(raw, '\n'); lastNL >= 0 {
		end := lastNL + 1
		snap.offset = start + int64(end)
		aStart := end - len(snap.anchor)
		if aStart < 0 {
			aStart = 0
		}
		snap.anchorLen = copy(snap.anchor[:], raw[aStart:end])
	}
	data := raw
	if start > 0 {
		i := bytes.IndexByte(raw, '\n')
		if i < 0 {
			data = nil
		} else {
			data = raw[i+1:]
		}
	}
	snap.data = data
	return snap, nil
}

func manualReadAtMost(f *os.File, offset, max int64) ([]byte, error) {
	if max <= 0 {
		return nil, nil
	}
	if offset < 0 {
		offset = 0
	}
	buf := make([]byte, max)
	n, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

func readFileRange(path string, offset, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
		rem := info.Size() - offset
		if rem <= 0 {
			return nil, nil
		}
		if rem < max {
			max = rem
		}
	}
	return manualReadAtMost(f, offset, max)
}
