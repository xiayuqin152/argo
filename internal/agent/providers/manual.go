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
	// A single image or command output can push the latest accounting
	// record outside the first tail.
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
// foreground processes prove. Multiple different sources are ambiguous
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
			s.Title = codexThreadTitle(s.NativeHome(), s.ID)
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
	source string // Claude session ID or canonical Codex rollout path
	pid    int
}

func codexManualSession(procs []ForegroundProcess, enrich bool) (map[manualSessionKey]ManualSession, bool) {
	found := map[manualSessionKey]ManualSession{}
	degraded := false
	add := func(p ForegroundProcess, cwd, path, resumeID string) bool {
		if cwd == "" || !strings.HasSuffix(path, ".jsonl") {
			return false
		}
		meta, ok := readCodexRoot(path)
		if !ok || !paths.SameDir(meta.CWD, cwd) {
			return false
		}
		binding := "process-fd"
		if resumeID != "" {
			if meta.ID != resumeID {
				return false
			}
			binding = "argv-session"
		}
		path = paths.Canonical(path)
		s := ManualSession{Engine: "codex", ID: meta.ID, PID: p.PID, ProcessStart: p.Start, CWD: cwd, Transcript: path, Binding: binding}
		if p.Start != "" {
			s.Started, _ = procid.StartedAtToken(p.Start)
		} else {
			s.Started, _ = procid.StartedAt(p.PID)
		}
		if enrich {
			s = EnrichManualSession(s, true)
		}
		found[manualSessionKey{path, p.PID}] = s
		return true
	}
	for _, p := range procs {
		cwd, fds, fdsOK := sessionFacts(p)
		bound := false
		for _, path := range fds {
			if add(p, cwd, path, "") {
				bound = true
			}
		}
		if !bound && cwd != "" {
			for _, id := range codexResumeArgs(p.Argv) {
				if home := CodexProcessHome(p, cwd); home != "" && add(p, cwd, codexFindTranscriptFallback(home, id), id) {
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

// A helper can inherit the CLI's argv and transcript fd. Only their proven
// ancestor owns the binding, and only if all candidates agree on the source.
func singleManualSession(found map[manualSessionKey]ManualSession, procs []ForegroundProcess) (ManualSession, bool) {
	var source string
	for key := range found {
		if source != "" && key.source != source {
			return ManualSession{}, false
		}
		source = key.source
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
	manualMarkerSessionMeta        = []byte(`"session_meta"`)
	manualMarkerLocalCommandStdout = []byte(`local-command-stdout`)
	manualMarkerEffort             = []byte(`"effort"`)
	manualMarkerReasoningEffort    = []byte(`"reasoning_effort"`)
)

// manualScanLinesReverse visits non-empty trimmed lines from last to first.
// Start is the original record boundary, before any whitespace.
func manualScanLinesReverse(b []byte, visit func(line []byte, start int) bool) {
	for len(b) > 0 {
		i := bytes.LastIndexByte(b, '\n')
		line := bytes.TrimSpace(b[i+1:])
		if len(line) > 0 && !visit(line, i+1) {
			return
		}
		b = b[:max(0, i)]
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
		manualScanLinesReverse(b, func(line []byte, _ int) bool {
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

// --- transcript tail reading (metadata only) ---

type manualFileEntry struct {
	size           int64
	mod            time.Time
	identity       os.FileInfo
	usageOffset    int64
	usageAnchor    [64]byte
	usageAnchorLen int
	manualUsageState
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

func (e *manualFileEntry) initScanner(engine, path string) {
	if engine == "claude" {
		e.titles = &manualTitleReader{file: jsonlFile{path: path, maxOffset: compactScanMaxBytes, deadline: compactScanDeadline}}
	} else {
		e.scanner = NewCompactionScanner(engine, path, 0)
	}
}

// A same-inode truncate and rewrite can grow past the old offset. Check
// the last complete line before reusing either accounting or metadata.
func (e *manualFileEntry) isAppend(f *os.File, info os.FileInfo) bool {
	if !os.SameFile(e.identity, info) || info.Size() <= e.size {
		return false
	}
	var buf [64]byte
	n := e.usageAnchorLen
	_, err := f.ReadAt(buf[:n], e.usageOffset-int64(n))
	return err == nil && bytes.Equal(buf[:n], e.usageAnchor[:n])
}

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
	if cached.scanner == nil && cached.titles == nil {
		cached.initScanner(engine, path)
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

	// A bounded first pass may have stopped before the final LF, with a
	// pending image filling the entire tail. Revisit that tail once at EOF.
	pending := sameFile && !e.hasUsage && e.usageOffset < e.size
	var f *os.File
	if !sameFile || pending {
		f, err = os.Open(path)
		if err != nil {
			return manualFileEntry{}
		}
		defer f.Close()
		info, err = f.Stat()
		if err != nil {
			return manualFileEntry{}
		}
		if !sameFile && e.identity != nil && !e.isAppend(f, info) {
			e = manualFileEntry{}
			e.initScanner(engine, path)
		}
		e.identity, e.size, e.mod = info, info.Size(), info.ModTime()
	}

	// Claude titles and compactions share this metadata pass: keeping an early
	// custom title adds no second scan of a long transcript. Both engines only
	// read appended metadata after the first bounded scan reached EOF.
	var meta manualMetadata
	var scanErr error
	if e.titles != nil {
		e.title, e.titleManual, meta, scanErr = e.titles.read()
	} else {
		meta, scanErr = e.scanner.readMetadata()
	}
	if pending && meta.Known {
		e.usageAnchorLen = 0
	}
	if !sameFile || pending && meta.Known {
		if err := e.readUsageTail(engine, f, meta); err != nil {
			return manualFileEntry{} // don't cache failed or short reads
		}
	}
	meta.fillUsage(engine, &e)
	e.scanComplete = meta.Known
	if meta.Known && scanErr == nil {
		e.usage.Compactions = meta.Count
		e.usage.CompactionNote = ""
	} else {
		e.usage.Compactions = -1
		if e.scanComplete && scanErr != nil {
			e.usage.CompactionNote = "原生记录读取警告：" + model.OneLine(scanErr.Error())
		} else {
			e.usage.CompactionNote = compactionPendingNote(meta.Offset, e.size, errors.Is(scanErr, errTruncated))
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

type manualUsageState struct {
	usage         model.Usage
	hasUsage      bool
	total         codexTokens
	contextBytes  int64 // distance back to the latest accounting record
	effort        string
	modelDeclared bool // an explicit selection takes precedence over token_count.info
}

type manualUsagePatch struct {
	hasModel                bool
	model                   string
	hasEffort               bool
	effort                  string
	hasContext              bool
	context                 int
	contextBytes            int64
	timestamp               string
	source                  string
	hasWindow               bool
	window                  int
	hasTotal, totalComplete bool
	total                   codexTokens
	pending                 codexTokens
}

// The forward scan keeps the last measured balance while a new one is
// incomplete. Only consecutive observations of the same total can merge.
func (p *manualUsagePatch) advanceTotal(next codexTokens) {
	prev := p.total
	if p.pending.Gross > 0 {
		prev = p.pending
	}
	if next.replayOf(prev) {
		next = next.withReplay(prev)
	}
	if !next.hasInput {
		p.pending = next
		return
	}
	p.total, p.hasTotal, p.pending = next, true, codexTokens{}
}

// The tail is scanned newest first. Stop borrowing missing fields at
// the first different balance, including across incremental reads.
func (p *manualUsagePatch) includeTotal(older codexTokens) {
	switch {
	case !p.hasTotal:
		if p.pending.replayOf(older) {
			older = p.pending.withReplay(older)
			p.pending = codexTokens{}
		}
		if !older.hasInput {
			if p.pending.Gross == 0 {
				p.pending = older
			}
			return
		}
		p.total, p.hasTotal = older, true
	case p.total.replayOf(older):
		p.total = p.total.withReplay(older)
	default:
		p.totalComplete = true
		return
	}
	p.totalComplete = p.total.Cached && p.total.Written && p.total.hasOutput
}

type manualClaudeUsageRecord struct {
	Type      string        `json:"type"`
	Subtype   string        `json:"subtype"`
	Timestamp string        `json:"timestamp"`
	Effort    string        `json:"effort"`
	Content   claudeRawJSON `json:"content"`
	Message   *struct {
		Model   string           `json:"model"`
		Content claudeRawJSON    `json:"content"`
		Usage   *claudeUsageWire `json:"usage"`
	} `json:"message"`
}

type manualCodexSettings struct {
	codexModelFields
	Effort            string `json:"effort"`
	ReasoningEffort   string `json:"reasoning_effort"`
	CollaborationMode struct {
		Settings struct {
			ReasoningEffort string `json:"reasoning_effort"`
		} `json:"settings"`
	} `json:"collaboration_mode"`
}

type manualCodexUsageRecord struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Payload   *struct {
		Type string `json:"type"`
		manualCodexSettings
		ThreadSettings *manualCodexSettings `json:"thread_settings"`
		Info           *struct {
			codexModelFields
			LastTokenUsage     *codexUsageNumbers `json:"last_token_usage"`
			ModelContextWindow *float64           `json:"model_context_window"`
			TotalTokenUsage    *codexUsageNumbers `json:"total_token_usage"`
		} `json:"info"`
	} `json:"payload"`
}

func (r *manualCodexUsageRecord) selection() (string, string) {
	var settings *manualCodexSettings
	switch r.Type {
	case "session_meta":
		return r.Payload.name(), ""
	case "turn_context":
		settings = &r.Payload.manualCodexSettings
	case "event_msg":
		if r.Payload.Type == "thread_settings_applied" {
			settings = r.Payload.ThreadSettings
		}
	}
	if settings == nil {
		return "", ""
	}
	effort := firstNonEmpty(settings.Effort, settings.ReasoningEffort, settings.CollaborationMode.Settings.ReasoningEffort)
	return settings.name(), model.Clip(model.OneLine(effort), 40)
}

func manualCodexUsageRelevant(line []byte) bool {
	return bytes.Contains(line, manualMarkerTokenCount) || bytes.Contains(line, manualMarkerTurnContext) ||
		bytes.Contains(line, manualMarkerThreadSetting) || bytes.Contains(line, manualMarkerSessionMeta)
}

// The incremental scan overwrites fields in time order. A reverse scan
// fills gaps only. Return whether this record supplied the current context.
func (p *manualUsagePatch) readCodex(line []byte, forward bool) (contextUpdated bool) {
	var rec manualCodexUsageRecord
	if json.Unmarshal(line, &rec) != nil || rec.Payload == nil {
		return false
	}
	if rec.Type != "event_msg" || rec.Payload.Type != "token_count" {
		name, effort := rec.selection()
		if name != "" && (forward || !p.hasModel) {
			p.hasModel, p.model = true, name
		}
		if effort != "" && (forward || !p.hasEffort) {
			p.hasEffort, p.effort = true, effort
		}
		return false
	}
	info := rec.Payload.Info
	if info == nil {
		return false
	}
	if (forward || !p.hasContext) && info.LastTokenUsage != nil && info.LastTokenUsage.Total != "" {
		p.hasContext, p.context = true, int(numberCount(info.LastTokenUsage.Total))
		p.timestamp, p.source = rec.Timestamp, "codex"
		contextUpdated = true
	}
	if (forward || !p.hasWindow) && info.ModelContextWindow != nil {
		p.hasWindow, p.window = true, int(*info.ModelContextWindow)
	}
	// info.model is only a fallback; a declaration wins in either direction.
	if !p.hasModel && (forward || p.model == "") {
		if name := info.name(); name != "" {
			p.model = name
		}
	}
	if !forward && p.totalComplete {
		return contextUpdated
	}
	// A tail has no preceding balance, so the last call can fill in
	// missing fields only when it accounts for the entire total.
	ct := info.TotalTokenUsage.tokens().withLast(codexTokens{}, info.LastTokenUsage.tokens())
	if !ct.hasInput && ct.Gross == 0 {
		return contextUpdated
	}
	if forward {
		p.advanceTotal(ct)
	} else {
		p.includeTotal(ct)
	}
	return contextUpdated
}

func manualUsagePatchFromRecords(engine string, b []byte) manualUsagePatch {
	var patch manualUsagePatch
	manualScanLinesReverse(b, func(line []byte, start int) bool {
		if !patch.hasContext {
			patch.contextBytes = int64(len(b) - start)
		}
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
				var text claudeLazyString
				switch {
				case rec.Type == "user" && rec.Message != nil:
					text.raw = rec.Message.Content
				case rec.Type == "system" && rec.Subtype == "local_command":
					text.raw = rec.Content
				}
				if effort := claudeEffortFromLocalCommand(text.value()); effort != "" {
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
				if name := model.OneLine(rec.Message.Model); name != "" {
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
					patch.timestamp = rec.Timestamp
					patch.hasContext = true
				}
			}
			return !(patch.hasModel && patch.hasContext && patch.hasEffort)
		case "codex":
			needUsage := !(patch.hasModel && patch.hasContext && patch.hasWindow && patch.totalComplete)
			if !needUsage {
				if patch.hasEffort {
					return false
				}
				if (!bytes.Contains(line, manualMarkerTurnContext) && !bytes.Contains(line, manualMarkerThreadSetting)) ||
					(!bytes.Contains(line, manualMarkerEffort) && !bytes.Contains(line, manualMarkerReasoningEffort)) {
					return true
				}
			} else if !manualCodexUsageRelevant(line) {
				return true
			}
			patch.readCodex(line, false)
			return !(patch.hasModel && patch.hasContext && patch.hasWindow && patch.totalComplete && patch.hasEffort)
		}
		return false
	})
	return patch
}

func (s *manualUsageState) applyUsagePatch(p manualUsagePatch) {
	u := &s.usage
	if p.hasEffort {
		s.effort = p.effort
	}
	if p.hasModel || !s.modelDeclared && p.model != "" {
		u.Model = model.Clip(model.OneLine(p.model), 120)
		s.modelDeclared = p.hasModel
	}
	if p.hasContext {
		u.Context = p.context
		s.contextBytes = p.contextBytes
		u.At, _ = time.Parse(time.RFC3339Nano, p.timestamp)
		if p.source != "" {
			u.Source = p.source
		}
		s.hasUsage = true
	}
	if p.hasWindow {
		u.Window = p.window
	}
	if !p.totalComplete && (p.hasTotal || p.pending.Gross > 0) && s.total.Gross > 0 {
		p.includeTotal(s.total)
	}
	if p.hasTotal {
		s.total = p.total
		u.Telemetry = s.total.telemetry(-1)
		u.Cache = s.total.cache(-1, -1)
	}
	if p.pending.Gross > 0 {
		s.total = p.pending
	}
}

// usageFromRecords keeps the latest native accounting in the tail. A tail
// without an accounting record is "unknown" (false), never zero usage.
// Compactions starts unknown: manualAnalysis fills it from the incremental
// CompactionScanner, which can prove the whole session's count unlike a tail.
func usageFromRecords(engine string, b []byte) (model.Usage, bool) {
	s := usageAndEffortFromRecords(engine, b)
	return s.usage, s.hasUsage
}

func usageAndEffortFromRecords(engine string, b []byte) manualUsageState {
	s := manualUsageState{usage: model.Usage{Compactions: -1}}
	s.applyUsagePatch(manualUsagePatchFromRecords(engine, b))
	return s
}

// The Codex pass keeps the session's usage. The Claude title pass saves
// usage only for validated image records too large for a reverse read.
type manualMetadata struct {
	CompactionCount
	patch    manualUsagePatch
	imageEnd int64
}

// Only the initial scan is budgeted. Once it reaches EOF, read all appended
// metadata in the same poll, including any call following a large image.
// EOF is independent of warnings about individual skipped records.
func (m *manualMetadata) finishRead(f *jsonlFile) {
	m.Known, m.Offset = f.eof, f.offset
	if m.Known {
		f.maxOffset, f.deadline = 0, 0
	}
}

func (m manualMetadata) fillUsage(engine string, e *manualFileEntry) {
	if !m.Known || m.Offset != e.usageOffset {
		return
	}
	if engine == "codex" {
		e.manualUsageState = manualUsageState{}
	} else {
		// Prefer newer calls and settings. An image is reachable while its
		// final LF is in the wide tail, even if its payload is larger.
		if m.imageEnd == 0 || e.hasUsage || m.imageEnd <= m.Offset-manualWideTailBytes {
			return
		}
		m.patch.contextBytes = m.Offset - m.imageEnd + 1
		if e.modelDeclared {
			m.patch.hasModel, m.patch.model = false, ""
		}
		if e.effort != "" {
			m.patch.hasEffort = false
		}
	}
	e.applyUsagePatch(m.patch)
}

// manualTitleReader shares the managed title rules and the existing bounded
// JSONL reader. Titles and compaction counts use one bounded metadata scan;
// later reads continue from the held offset, never rescanning on append.
type manualTitleReader struct {
	sync.Mutex
	file   jsonlFile
	titles claudeTitles
	meta   manualMetadata
}

func (r *manualTitleReader) read() (string, bool, manualMetadata, error) {
	r.Lock()
	defer r.Unlock()
	read := func() error {
		r.file.meterImage = func(line []byte, end int64) bool {
			if !acceptMeterImage(line, end) {
				return false
			}
			if p := manualUsagePatchFromRecords("claude", line); p.hasContext {
				r.meta.patch, r.meta.imageEnd = p, end
			}
			return true
		}
		return r.file.read(func(line []byte) bool {
			if len(line) == 0 || line[len(line)-1] != '\n' {
				kind, _, _ := claudeLeadingMeta(line)
				switch string(kind) {
				case "", "system", "custom-title", "ai-title", "summary", "assistant":
					return true
				}
				return false
			}
			return bytes.Contains(line, []byte(`"custom-title"`)) ||
				bytes.Contains(line, []byte(`"ai-title"`)) || bytes.Contains(line, []byte(`"summary"`)) || claudeCompactionRelevant(line)
		}, func(o object) {
			r.titles.apply(o)
			if str(o["type"]) == "system" && str(o["subtype"]) == "compact_boundary" {
				r.meta.Count++
			}
		})
	}
	err := read()
	if errors.Is(err, errTruncated) {
		r.file = jsonlFile{path: r.file.path, maxOffset: compactScanMaxBytes, deadline: compactScanDeadline}
		r.titles = claudeTitles{}
		r.meta = manualMetadata{}
		err = read()
	}
	r.meta.finishRead(&r.file)
	return r.titles.title(), r.titles.customTitle != "", r.meta, err
}

// The parsed bytes and the append anchor must end at the same LF. On an
// incremental read raw starts with the previous anchor, including that LF.
func (e *manualFileEntry) completeUsageLines(raw []byte, start int64) []byte {
	end := bytes.LastIndexByte(raw, '\n') + 1
	if end == 0 {
		e.usageOffset, e.usageAnchorLen = 0, 0
		return nil
	}
	e.usageOffset = start + int64(end)
	e.usageAnchorLen = copy(e.usageAnchor[:], raw[max(0, end-len(e.usageAnchor)):end])
	return raw[:end]
}

func (e *manualFileEntry) readUsageTail(engine string, f *os.File, meta manualMetadata) error {
	// Once the metadata scanner has reached EOF it already knows where
	// the complete tail ends, even with a multi-MiB pending image.
	end := e.size
	if meta.Known {
		end = min(end, meta.Offset)
		if engine == "codex" && end == meta.Offset {
			// The forward pass already has the accounting. Read only the
			// append anchor, without pulling image bytes back into memory.
			n := min(int64(len(e.usageAnchor)), end)
			_, err := f.ReadAt(e.usageAnchor[:n], end-n)
			e.usageOffset, e.usageAnchorLen = end, int(n)
			return err
		}
	}
	// Several small appends can move an old call outside the same 8 MiB
	// window a cold read would use. Refresh the tail when it expires.
	added := end - e.usageOffset
	if n := e.usageAnchorLen; n > 0 && added >= 0 && added <= manualTailBytes && e.contextBytes+added <= manualWideTailBytes {
		buf := make([]byte, int64(n)+added)
		copy(buf, e.usageAnchor[:n])
		if _, err := f.ReadAt(buf[n:], e.usageOffset); err != nil {
			return err
		}
		delta := e.completeUsageLines(buf, e.usageOffset-int64(n))[n:]
		if e.hasUsage {
			e.contextBytes += int64(len(delta))
		}
		e.applyUsagePatch(manualUsagePatchFromRecords(engine, delta))
		return nil
	}

	// The title pass already extracted a large assistant image's usage.
	// Only its trailing anchor and the records after it are still needed.
	var floor int64
	if meta.Known && meta.Offset == end && meta.imageEnd > 0 {
		floor = meta.imageEnd - int64(len(e.usageAnchor))
	}
	// When widening, reuse the bytes already read from this same snapshot.
	var tail []byte
	for _, limit := range []int64{manualTailBytes, manualWideTailBytes} {
		start := max(floor, end-limit-1) // include the preceding LF at an exact boundary
		buf := make([]byte, end-start)
		n := len(buf) - len(tail)
		if _, err := f.ReadAt(buf[:n], start); err != nil {
			return err
		}
		copy(buf[n:], tail)
		tail = buf
		data := e.completeUsageLines(buf, start)
		if start > 0 {
			// Discard the leading fragment of a record.
			data = data[bytes.IndexByte(data, '\n')+1:]
		}
		e.manualUsageState = usageAndEffortFromRecords(engine, data)
		if start == floor || e.hasUsage && (meta.Known || engine != "codex" || e.modelDeclared) {
			break
		}
	}
	return nil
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
