// Package clienv checks the env values of the settings files of the CLIs Argo
// starts: Claude Code's settings.json and Codex's config.toml.
//
// Neither CLI expands what it reads. Claude Code copies every string of a
// settings file's "env" into its process environment as it is: "$PATH",
// "${HOME}" and a leading "~" are never expanded (measured on 2.1.289 with a
// private CLAUDE_CONFIG_DIR: a hook of the session saw PATH=/probe/bin:$PATH
// literally, from the user's settings and from a project's
// .claude/settings.json alike). Codex does the same with the strings of
// shell_environment_policy.set in config.toml: they are inserted into the
// environment of every command it runs as they are, and no config loader
// interpolates $VAR (codex-rs/protocol/src/shell_environment.rs populate_env;
// measured on 0.163.0-alpha.5: a command run by `codex exec` saw
// PATH=<codex dir>:/probe/bin:$PATH). A PATH written as "/a:$PATH" therefore
// replaces the whole PATH with a list whose last entry is a directory named
// "$PATH", and every tool outside /a is gone for the CLI's shell commands —
// whatever PATH the login shell, Argo or the terminal had.
//
// Scan reports the keys (never the values) that are written that way, and for
// PATH which common tools the login shell finds that the literal PATH does not.
// Plan and Apply fix the one key that matters, PATH in the user's own file: its
// references are replaced by the login shell's values, only that string
// literal of the file changes, and the old file is kept as .bak.
package clienv

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"

	"loom/internal/hostenv"
)

// CommonTools are looked up in the login shell's PATH and in the literal PATH
// to tell which of them a replaced PATH loses.
var CommonTools = []string{"git", "go", "gofmt", "node", "npm", "python3", "pip3", "cargo", "rustc", "java", "make", "docker", "gh", "jq"}

// MaxProjectFiles bounds the project files a report lists (a machine with many
// worktrees of one repository has the same file in each).
const MaxProjectFiles = 50

// maxFile is the largest settings file read.
const maxFile = 4 << 20

// The CLIs whose settings are checked, as File.Tool and Plan.Tool name them.
const (
	ToolClaude = "claude"
	ToolCodex  = "codex"
)

// Input is what one host's check needs.
type Input struct {
	ClaudeHomes []string // Claude config directories: settings.json in each is a user file
	CodexHomes  []string // Codex homes (CODEX_HOME): config.toml in each is a user file
	ProjectDirs []string // project roots: .claude/settings.json, .claude/settings.local.json and .codex/config.toml in each
	Login       []string // the login shell's environment (KEY=VALUE); nil when it could not be read
	Tools       []string // looked up besides CommonTools
}

// format is one CLI's settings file: where it lives, which table holds the
// strings it will not expand, and how to read and rewrite that file.
type format struct {
	tool         string
	userFile     string   // in a home directory
	projectFiles []string // under a project root
	envPath      []string // the object or table of env strings
	line         string   // the PATH line of a diff, around its literal
	invalid      string   // what is wrong with a file that does not parse
	decode       func([]byte) (map[string]any, error)
	// locate returns the byte range of the string literal at path and its value.
	locate func(data []byte, path ...string) (start, end int, value string, err error)
	encode func(string) ([]byte, error) // a string literal of this syntax
}

var formats = []format{
	{tool: ToolClaude, userFile: "settings.json", projectFiles: []string{".claude/settings.json", ".claude/settings.local.json"},
		envPath: []string{"env"}, line: `  "PATH": %s`, invalid: "不是有效的 JSON 对象，Claude Code 会整个忽略它",
		decode: decodeJSON, locate: locate, encode: encode},
	{tool: ToolCodex, userFile: "config.toml", projectFiles: []string{".codex/config.toml"},
		envPath: []string{"shell_environment_policy", "set"}, line: `  PATH = %s`, invalid: "不是有效的 TOML，Codex 读取时会报错退出",
		decode: decodeTOML, locate: locateTOML, encode: encodeTOML},
}

func (in Input) homes(f format) []string {
	if f.tool == ToolCodex {
		return in.CodexHomes
	}
	return in.ClaudeHomes
}

// userFormat is the format of file when it is the user file of one of in's homes.
func (in Input) userFormat(file string) (format, bool) {
	for _, f := range formats {
		for _, home := range in.homes(f) {
			if file == filepath.Join(home, f.userFile) {
				return f, true
			}
		}
	}
	return format{}, false
}

// where names the table holding key, as the user would write it.
func (f format) where(key string) string {
	return strings.Join(append(slices.Clone(f.envPath), key), ".")
}

// Report is the result of Scan. It holds key names, paths and tool names only.
type Report struct {
	Files   []File   `json:"files"`             // files with a finding, user files first
	Checked int      `json:"checked"`           // existing settings files that were read
	Omitted int      `json:"omitted,omitempty"` // project files with a finding or a read error beyond MaxProjectFiles
	Unread  []Unread `json:"unread,omitempty"`  // existing files that do not parse: Claude Code ignores them, Codex refuses to start
}

// File is a settings file with env values its CLI will not expand.
type File struct {
	Path    string    `json:"path"`
	Tool    string    `json:"tool"`  // ToolClaude or ToolCodex
	Scope   string    `json:"scope"` // "user" or "project"
	Keys    []string  `json:"keys"`  // sorted
	PATH    *PathLoss `json:"pathLoss,omitempty"`
	Fixable bool      `json:"fixable"`          // Plan can fix its PATH
	Why     string    `json:"whyNot,omitempty"` // why a user file's PATH cannot be fixed
}

// PathLoss says what a replaced PATH loses against the login shell's.
type PathLoss struct {
	Tools   []string `json:"tools"`   // common tools only the login shell's PATH finds
	Missing []string `json:"missing"` // the directories of the login shell's PATH that hold them
}

// Unread is an existing settings file that could not be used.
type Unread struct {
	Path   string `json:"path"`
	Tool   string `json:"tool"`
	Reason string `json:"reason"`
}

// Plan is a fix that has not been written: the diff of the one string literal
// and the revision Apply must be given back.
type Plan struct {
	File     string `json:"file"`
	Tool     string `json:"tool"`
	Key      string `json:"key"`
	Diff     string `json:"diff"`
	Revision string `json:"revision"`
}

// Result is what Apply wrote.
type Result struct {
	File   string `json:"file"`
	Backup string `json:"backup"`
}

// Refusal is a fix that cannot be made as asked: the file is not a user
// settings file, has nothing to expand, or refers to what the login shell
// lacks. The request, not the system, is at fault.
type Refusal struct{ Msg string }

func (e *Refusal) Error() string { return e.Msg }

func refuse(format string, args ...any) error { return &Refusal{Msg: fmt.Sprintf(format, args...)} }

// ErrStale means the file or the login shell's PATH changed since the preview.
var ErrStale = errors.New("设置文件或登录 shell 的 PATH 在预览后变了，请重新预览")

// refSyntax is what the CLIs leave unexpanded: $NAME, ${NAME}, $(…), ${…:-…}
// and a "~" that starts the value or a PATH entry.
var refSyntax = regexp.MustCompile(`\$[A-Za-z_{(]|(?:^|:)~(?:/|:|$)`)

// simpleRef is the part of refSyntax Plan can expand: $NAME and ${NAME}.
var simpleRef = regexp.MustCompile(`\$(?:[A-Za-z_][A-Za-z0-9_]*|\{[A-Za-z_][A-Za-z0-9_]*\})`)

// writeMu serialises Apply: two confirmations of one preview write one backup.
var writeMu sync.Mutex

// Scan reads the settings files and reports env values written with $ or ~.
func Scan(in Input) Report {
	login := environ(in.Login)
	r := Report{Files: []File{}}
	seen := map[string]bool{}
	projects := 0
	var lossCache pathLossCache
	if login != nil {
		lossCache = pathLossCache{loginPath: login["PATH"], extraTools: in.Tools}
	}
	// admit counts a project file that goes into the report: a machine with many
	// worktrees of one repository has the same file in each.
	admit := func(scope string) bool {
		if scope == "project" {
			if projects >= MaxProjectFiles {
				r.Omitted++
				return false
			}
			projects++
		}
		return true
	}
	read := func(f format, path, scope string) {
		if seen[path] {
			return
		}
		fp, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) {
			seen[path] = true
			return
		}
		if fp != nil {
			defer fp.Close()
		}
		key := path
		if real, symErr := filepath.EvalSymlinks(path); symErr == nil {
			key = real
		}
		if seen[key] {
			seen[path] = true
			return
		}
		seen[path] = true
		seen[key] = true
		var env map[string]string
		if err == nil {
			env, err = readEnvFile(f, fp)
		}
		if err != nil {
			if admit(scope) {
				r.Unread = append(r.Unread, Unread{Path: path, Tool: f.tool, Reason: err.Error()})
			}
			return
		}
		r.Checked++
		var keys []string
		for k, v := range env {
			if refSyntax.MatchString(v) {
				if scope == "project" && projects >= MaxProjectFiles {
					admit(scope)
					return
				}
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 {
			return
		}
		if !admit(scope) {
			return
		}
		slices.Sort(keys)
		file := File{Path: path, Tool: f.tool, Scope: scope, Keys: keys}
		if value, ok := env["PATH"]; ok && refSyntax.MatchString(value) && login != nil {
			file.PATH = lossCache.compute(value)
			if scope == "user" {
				if _, err := expand(value, login); err != nil {
					file.Why = err.Error()
				} else {
					file.Fixable = true
				}
			}
		} else if ok && scope == "user" && refSyntax.MatchString(value) {
			file.Why = "读不到登录 shell 的环境，无法展开"
		}
		r.Files = append(r.Files, file)
	}
	for _, f := range formats {
		for _, home := range in.homes(f) {
			read(f, filepath.Join(home, f.userFile), "user")
		}
	}
	for _, dir := range in.ProjectDirs {
		for _, f := range formats {
			for _, name := range f.projectFiles {
				read(f, filepath.Join(dir, name), "project")
			}
		}
	}
	return r
}

// environ turns KEY=VALUE entries into a map; nil stays nil.
func environ(env []string) map[string]string {
	if env == nil {
		return nil
	}
	m := make(map[string]string, len(env))
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok {
			m[k] = v
		}
	}
	return m
}

// readEnvFile returns the string values of the file's env table. A file that
// does not parse is an error (Claude Code ignores it as a whole, Codex refuses
// to start).
func readEnvFile(f format, fp *os.File) (map[string]string, error) {
	b, err := readOpenFile(fp)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	doc, err := f.decode(b)
	if err != nil {
		return nil, errors.New(f.invalid)
	}
	return envStrings(doc, f.envPath), nil
}

// envStrings is the string values of the table at path; no such table is no env.
func envStrings(doc map[string]any, path []string) map[string]string {
	table := doc
	for _, name := range path {
		next, ok := table[name].(map[string]any)
		if !ok {
			return nil
		}
		table = next
	}
	out := make(map[string]string, len(table))
	for k, v := range table {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

func decodeJSON(b []byte) (map[string]any, error) {
	var doc map[string]any
	err := json.Unmarshal(b, &doc)
	return doc, err
}

func decodeTOML(b []byte) (map[string]any, error) {
	var doc map[string]any
	err := toml.Unmarshal(b, &doc)
	return doc, err
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readOpenFile(f)
}

func readOpenFile(f *os.File) ([]byte, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("不是普通文件")
	}
	if info.Size() > maxFile {
		return nil, fmt.Errorf("超过 %d MiB", maxFile>>20)
	}
	return io.ReadAll(io.LimitReader(f, maxFile+1))
}

type loginTool struct {
	name string
	dir  string
}

// pathLossCache deduplicates CommonTools + Input.Tools once per Scan, resolves
// each tool against loginPath lazily on the first PATH finding, and memoizes
// PathLoss by effective absolute PATH string.
type pathLossCache struct {
	loginPath   string
	extraTools  []string
	init        bool
	loginTools  []loginTool
	byEffective map[string]*PathLoss
}

func (c *pathLossCache) ensureInit() {
	if c.init {
		return
	}
	c.init = true
	seen := make(map[string]struct{}, len(CommonTools)+len(c.extraTools))
	add := func(tools []string) {
		for _, t := range tools {
			if _, dup := seen[t]; dup {
				continue
			}
			seen[t] = struct{}{}
			if at := hostenv.LookPath(t, c.loginPath); at != "" {
				c.loginTools = append(c.loginTools, loginTool{name: t, dir: filepath.Dir(at)})
			}
		}
	}
	add(CommonTools)
	add(c.extraTools)
}

func clonePathLoss(loss *PathLoss) *PathLoss {
	return &PathLoss{
		Tools:   slices.Clone(loss.Tools),
		Missing: slices.Clone(loss.Missing),
	}
}

// compute lists the tools the login PATH finds and the literal value does not.
// Only absolute entries count: a "$PATH" or "~/bin" entry is a relative path
// for Claude Code's process, whichever directory it runs in.
func (c *pathLossCache) compute(value string) *PathLoss {
	var abs []string
	for _, d := range filepath.SplitList(value) {
		if filepath.IsAbs(d) {
			abs = append(abs, d)
		}
	}
	effective := strings.Join(abs, string(filepath.ListSeparator))
	if cached, ok := c.byEffective[effective]; ok {
		return clonePathLoss(cached)
	}
	c.ensureInit()
	loss := &PathLoss{Tools: []string{}, Missing: []string{}}
	for _, lt := range c.loginTools {
		if hostenv.LookPath(lt.name, effective) != "" {
			continue
		}
		loss.Tools = append(loss.Tools, lt.name)
		if !slices.Contains(loss.Missing, lt.dir) {
			loss.Missing = append(loss.Missing, lt.dir)
		}
	}
	if c.byEffective == nil {
		c.byEffective = map[string]*PathLoss{}
	}
	c.byEffective[effective] = loss
	return clonePathLoss(loss)
}

// expand replaces the $NAME and ${NAME} references and the leading "~" of a
// PATH value with the login shell's values. It refuses other shell syntax and
// variables the login shell does not set, naming them: guessing would write a
// PATH the user never saw.
func expand(value string, login map[string]string) (string, error) {
	if login == nil {
		return "", refuse("读不到登录 shell 的环境")
	}
	if refSyntax.MatchString(simpleRef.ReplaceAllString(strings.ReplaceAll(value, "~", ""), "")) {
		return "", refuse("含有无法自动展开的写法（$(…)、${…:-…} 等），请手动改")
	}
	home := login["HOME"]
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	entries := strings.Split(value, ":")
	for i, e := range entries {
		if e == "~" || strings.HasPrefix(e, "~/") {
			entries[i] = home + e[1:]
		}
	}
	var unset []string
	out := simpleRef.ReplaceAllStringFunc(strings.Join(entries, ":"), func(ref string) string {
		name := strings.Trim(ref, "${}")
		v := login[name]
		if v == "" { // an empty PATH would leave a trailing ":" that means the current directory
			if !slices.Contains(unset, name) {
				unset = append(unset, name)
			}
			return ref
		}
		return v
	})
	if len(unset) > 0 {
		return "", refuse("引用了登录 shell 里没有的变量 %s，请手动改", strings.Join(unset, "、"))
	}
	return out, nil
}

// prepared is a fix computed from the file's current bytes.
type prepared struct {
	plan    Plan
	data    []byte // the file as it is now
	updated []byte // the file with the one literal replaced
	real    string // file with symlinks resolved: where the bytes live
	mode    fs.FileMode
}

func prepare(in Input, file string) (prepared, error) {
	var p prepared
	file = filepath.Clean(file)
	f, ok := in.userFormat(file)
	if !ok {
		return p, refuse("只能修复 Claude Code 用户设置目录里的 settings.json 或 Codex 主目录里的 config.toml")
	}
	real, err := filepath.EvalSymlinks(file)
	if err != nil {
		return p, err
	}
	info, err := os.Stat(real)
	if err != nil {
		return p, err
	}
	data, err := readFile(real)
	if err != nil {
		return p, err
	}
	if _, err := f.decode(data); err != nil {
		return p, refuse("%s", f.invalid)
	}
	path := append(slices.Clone(f.envPath), "PATH")
	start, end, old, err := f.locate(data, path...)
	if err != nil {
		return p, err
	}
	if !refSyntax.MatchString(old) {
		return p, refuse("%s 里没有 $ 或 ~ 写法，不需要修复", f.where("PATH"))
	}
	next, err := expand(old, environ(in.Login))
	if err != nil {
		return p, err
	}
	literal, err := f.encode(next)
	if err != nil {
		return p, err
	}
	updated := slices.Concat(data[:start], literal, data[end:])
	if err := onlyChanged(f, data, updated, path, next); err != nil {
		return p, err
	}
	sum := sha256.New()
	sum.Write(data)
	sum.Write([]byte{0})
	sum.Write([]byte(next))
	p = prepared{
		plan: Plan{File: file, Tool: f.tool, Key: "PATH", Revision: hex.EncodeToString(sum.Sum(nil)),
			Diff: fmt.Sprintf("--- %s\n+++ %s（修复后）\n-"+f.line+"\n+"+f.line+"\n", file, file, data[start:end], literal)},
		data:    data,
		updated: updated,
		real:    real,
		mode:    info.Mode().Perm(),
	}
	return p, nil
}

// onlyChanged checks that updated is data with the one value at path replaced:
// both parse, and the parsed documents differ in nothing else. A literal that
// was located wrongly (a syntax the locator does not know) fails here, before
// anything is written.
func onlyChanged(f format, data, updated []byte, path []string, value string) error {
	want, err := f.decode(data)
	if err != nil {
		return err
	}
	table := want
	for _, name := range path[:len(path)-1] {
		next, ok := table[name].(map[string]any)
		if !ok {
			return fmt.Errorf("内部校验失败：%s 不在文件的预期位置，没有写入", f.where("PATH"))
		}
		table = next
	}
	table[path[len(path)-1]] = value
	got, err := f.decode(updated)
	if err != nil || !reflect.DeepEqual(want, got) {
		return fmt.Errorf("内部校验失败：改后的文件除 %s 外与原文件有差别，没有写入", f.where("PATH"))
	}
	return nil
}

// PlanFix computes the fix of file's env.PATH without writing anything.
func PlanFix(in Input, file string) (Plan, error) {
	p, err := prepare(in, file)
	return p.plan, err
}

// Apply writes the fix of file once the revision of its preview still holds:
// the old bytes are kept next to file as settings.json.bak (a timestamped
// name when a .bak exists), then the one literal is replaced through a
// temporary file and a rename, keeping the permission bits. A symlinked
// settings.json stays a symlink; the file it points to changes.
func Apply(in Input, file, revision string) (Result, error) {
	writeMu.Lock()
	defer writeMu.Unlock()
	p, err := prepare(in, file)
	if err != nil {
		return Result{}, err
	}
	if p.plan.Revision != revision {
		return Result{}, ErrStale
	}
	return p.apply(replaceFile)
}

// apply commits a prepared change. Its snapshot can become stale while the
// backup and temporary file are written by this process.
func (p prepared) apply(replace func(string, []byte, []byte, fs.FileMode) error) (Result, error) {
	backup, err := writeBackup(p.plan.File, p.data, p.mode)
	if err != nil {
		return Result{}, fmt.Errorf("备份失败，设置文件没有改动：%w", err)
	}
	if err := replace(p.real, p.updated, p.data, p.mode); err != nil {
		if errors.Is(err, ErrStale) {
			// This backup was created only for this failed attempt, and no
			// settings were replaced. Earlier backups are never removed.
			if removeErr := os.Remove(backup); removeErr != nil {
				return Result{}, fmt.Errorf("%w（未改动设置；清理本次备份失败：%v）", ErrStale, removeErr)
			}
			return Result{}, ErrStale
		}
		return Result{}, fmt.Errorf("写入失败，设置文件没有改动（备份在 %s）：%w", backup, err)
	}
	return Result{File: p.plan.File, Backup: backup}, nil
}

// writeBackup keeps data beside path, never replacing an earlier backup.
func writeBackup(path string, data []byte, mode fs.FileMode) (string, error) {
	name := path + ".bak"
	for n := 0; ; n++ {
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err == nil {
			_, werr := f.Write(data)
			if werr == nil {
				werr = f.Sync()
			}
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				os.Remove(name)
			}
			return name, werr
		}
		if !errors.Is(err, fs.ErrExist) || n > 99 {
			return "", err
		}
		name = fmt.Sprintf("%s.bak-%s", path, time.Now().Format("20060102-150405"))
		if n > 0 {
			name = fmt.Sprintf("%s-%d", name, n)
		}
	}
}

// replaceFile swaps path's content for data through a temporary file in the
// same directory.
func replaceFile(path string, data, expected []byte, mode fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// Read immediately before rename, after backup and temp-file fsync. The
	// process mutex cannot lock out external editors: a write between this
	// final read and rename remains a small unavoidable window.
	current, err := readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrStale
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(current, expected) {
		return ErrStale
	}
	return os.Rename(f.Name(), path)
}

// encode is s as a JSON string literal, with <, > and & left as they are.
func encode(s string) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// locate returns the byte range of the string literal data[start:end] that is
// the value at path (object keys from the top-level object down) and the string
// it holds. With duplicate keys the last one is the one Claude Code reads.
// Nothing else of data is touched by a replacement of that range.
func locate(data []byte, path ...string) (start, end int, value string, err error) {
	if !json.Valid(data) {
		return 0, 0, "", refuse("不是有效的 JSON 对象，Claude Code 会整个忽略它")
	}
	notFound := refuse("没有找到 %s 的字符串值", strings.Join(path, "."))
	raw, base := json.RawMessage(data), 0
	for i, key := range path {
		dec := json.NewDecoder(bytes.NewReader(raw))
		if t, err := dec.Token(); err != nil || t != json.Delim('{') {
			if i == 0 {
				return 0, 0, "", refuse("不是有效的 JSON 对象，Claude Code 会整个忽略它")
			}
			return 0, 0, "", notFound
		}
		var found json.RawMessage
		var foundEnd int
		for dec.More() {
			t, err := dec.Token()
			if err != nil {
				return 0, 0, "", err
			}
			var v json.RawMessage
			if err := dec.Decode(&v); err != nil {
				return 0, 0, "", err
			}
			// A table on the way is the last one of its name; the literal is
			// the last string of its name.
			if t == key && (i < len(path)-1 || (len(v) > 0 && v[0] == '"')) {
				found, foundEnd = v, int(dec.InputOffset())
			}
		}
		if found == nil {
			return 0, 0, "", notFound
		}
		raw, base = found, base+foundEnd-len(found)
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, 0, "", err
	}
	return base, base + len(raw), value, nil
}
