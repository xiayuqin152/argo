// Package skills inspects and installs skill directories. Package code is data:
// no script, hook, submodule, checkout filter or binary is ever executed.
package skills

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const MaxBytes = 32 << 20
const MaxFiles = 2000

type File struct {
	Path     string      `json:"path"`
	Size     int         `json:"size"`
	Mode     fs.FileMode `json:"mode"`
	Runnable bool        `json:"runnable"`
	Reason   string      `json:"reason,omitempty"`
	Binary   bool        `json:"binary"`
	data     []byte
}

type Package struct {
	Name     string   `json:"name"`
	Source   string   `json:"source"`
	Version  string   `json:"version"`
	Commit   string   `json:"commit,omitempty"`
	Files    []File   `json:"files"`
	Profiles []string `json:"profiles"`
	Problem  string   `json:"problem,omitempty"`
}

func FromFiles(name, source string, files map[string][]byte) (Package, error) {
	p := Package{Name: name, Source: source, Files: []File{}, Profiles: []string{}}
	for name, b := range files {
		if err := p.add(name, 0644, b); err != nil {
			return Package{}, err
		}
	}
	return p.finish()
}

// Inspect follows no directory links. A chosen linked directory may be passed
// explicitly after resolving it; links inside a package are refused.
func Inspect(dir string) (Package, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return Package{}, err
	}
	defer r.Close()
	p := Package{Name: filepath.Base(dir), Source: dir, Files: []File{}, Profiles: []string{}}
	err = fs.WalkDir(r.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("拒绝链接或特殊文件：%s", name)
		}
		if info.Size() > MaxBytes {
			return fmt.Errorf("文件过大：%s", name)
		}
		f, err := r.Open(name)
		if err != nil {
			return err
		}
		b, readErr := io.ReadAll(io.LimitReader(f, MaxBytes+1))
		closeErr := f.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return err
		}
		return p.add(name, info.Mode(), b)
	})
	if err != nil {
		return Package{}, err
	}
	return p.finish()
}

func (p *Package) add(name string, mode fs.FileMode, b []byte) error {
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") {
		return fmt.Errorf("非法包路径：%q", name)
	}
	total := len(b)
	for _, f := range p.Files {
		total += f.Size
		if f.Path == name {
			return fmt.Errorf("重复文件：%s", name)
		}
	}
	if len(p.Files) >= MaxFiles || total > MaxBytes {
		return fmt.Errorf("技能上限为 %d 文件、32 MiB", MaxFiles)
	}
	f := File{Path: name, Size: len(b), Mode: mode.Perm(), data: b, Binary: !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0}
	lower := strings.ToLower(name)
	switch {
	case f.Binary:
		f.Reason = "二进制"
	case name == "SKILL.md" && strings.Contains(strings.ToLower(string(b)), "hooks:"):
		f.Reason = "技能 hooks"
	case path.Base(lower) == "package.json" || path.Base(lower) == "makefile" || path.Base(lower) == ".envrc":
		f.Reason = "执行配置"
	case strings.Contains("/"+lower, "/hooks/") || strings.HasSuffix(lower, "hooks.json") || strings.HasSuffix(lower, "settings.json") || strings.HasSuffix(lower, "settings.local.json"):
		f.Reason = "hooks / 执行配置"
	case mode&0111 != 0:
		f.Reason = "可执行权限"
	case bytes.HasPrefix(b, []byte("#!")):
		f.Reason = "脚本解释器"
	case strings.Contains("/"+lower, "/scripts/"):
		f.Reason = "scripts 目录"
	default:
		switch strings.ToLower(path.Ext(name)) {
		case ".sh", ".bash", ".zsh", ".fish", ".py", ".pyw", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx", ".rb", ".pl", ".php", ".ps1", ".bat", ".cmd", ".exe", ".dll", ".so", ".dylib", ".wasm", ".lua", ".jar", ".scpt", ".applescript", ".go", ".rs", ".c", ".cpp", ".java", ".kt", ".swift":
			f.Reason = "脚本 / 可执行文件"
		}
	}
	f.Runnable = f.Reason != ""
	p.Files = append(p.Files, f)
	return nil
}

func (p Package) finish() (Package, error) {
	sort.Slice(p.Files, func(i, j int) bool { return p.Files[i].Path < p.Files[j].Path })
	h := sha256.New()
	skill := false
	for _, f := range p.Files {
		if f.Path == "SKILL.md" {
			skill = true
			if f.Binary {
				return Package{}, errors.New("SKILL.md 必须是文本")
			}
		}
		fmt.Fprintf(h, "%s\x00%o\x00%d\x00", f.Path, f.Mode, f.Size)
		h.Write(f.data)
	}
	if !skill {
		return Package{}, errors.New("所选目录必须直接包含 SKILL.md；多技能仓库请指定子目录")
	}
	p.Version = "sha256:" + hex.EncodeToString(h.Sum(nil))
	return p, nil
}

func (p Package) Content(name string) ([]byte, error) {
	for _, f := range p.Files {
		if f.Path == name {
			return f.data, nil
		}
	}
	return nil, fs.ErrNotExist
}

// Write writes only regular files from an already inspected in-memory package.
func (p Package) Write(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for _, f := range p.Files {
		name := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(name, f.data, f.Mode); err != nil {
			return err
		}
		// WriteFile applies the process umask. Preserve the inspected permission
		// bits so the preview and installed revision describe the same bytes/mode.
		if err := os.Chmod(name, f.Mode); err != nil {
			return err
		}
	}
	return nil
}

const maxGitOutputBytes = MaxBytes + (4 << 20)

var errGitOutputLimit = errors.New("git 输出超过技能大小上限")

type boundedBuffer struct {
	// Embedding bytes.Buffer would let os/exec's io.Copy bypass Write via ReadFrom.
	buf      bytes.Buffer
	overflow bool
}

func (b *boundedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *boundedBuffer) Len() int       { return b.buf.Len() }
func (b *boundedBuffer) String() string { return b.buf.String() }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.overflow || len(p) > maxGitOutputBytes-b.buf.Len() {
		b.overflow = true
		return 0, errGitOutputLimit
	}
	return b.buf.Write(p)
}

func git(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)...)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr boundedBuffer
	cmd.Stderr = &stderr
	cmd.Stdout = &stdout
	err := cmd.Run()
	if stdout.overflow || stderr.overflow {
		return nil, fmt.Errorf("git %s: %w", args[0], errGitOutputLimit)
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// FromGit clones without checkout, then reads a tar archive: repository hooks,
// filters and submodules never run. Only explicit local/HTTPS/SSH URLs enter git.
func FromGit(ctx context.Context, url, subdir string) (Package, error) {
	if !(filepath.IsAbs(url) || strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "ssh://") || strings.HasPrefix(url, "git@")) || strings.ContainsAny(url, "\x00\r\n") {
		return Package{}, errors.New("git 地址须为绝对路径、HTTPS 或 SSH")
	}
	if subdir == "." {
		subdir = ""
	}
	if subdir != "" && (!fs.ValidPath(subdir) || strings.ContainsAny(subdir, "\\:")) {
		return Package{}, errors.New("非法 git 子目录")
	}
	dir, err := os.MkdirTemp("", "argo-skill-git-")
	if err != nil {
		return Package{}, err
	}
	defer os.RemoveAll(dir)
	if _, err = git(ctx, "clone", "--no-checkout", "--no-local", "--depth=1", "--", url, dir); err != nil {
		return Package{}, err
	}
	commit, err := git(ctx, "-C", dir, "rev-parse", "HEAD")
	if err != nil {
		return Package{}, err
	}
	// Use a tree-ish for repository-root archives so git archive omits the
	// commit-level pax_global_header entry.
	ref := "HEAD^{tree}"
	if subdir != "" {
		ref = "HEAD:" + subdir
	}
	entries, err := git(ctx, "-C", dir, "ls-tree", "-r", "-z", ref)
	if err != nil {
		return Package{}, err
	}
	for _, entry := range bytes.Split(entries, []byte{0}) {
		if bytes.HasPrefix(entry, []byte("160000 ")) {
			return Package{}, errors.New("Git 子模块不支持直接安装，请选择已展开的本地技能目录")
		}
	}
	b, err := git(ctx, "-C", dir, "archive", "--format=tar", ref)
	if err != nil {
		return Package{}, err
	}
	return unpackGitArchive(url, strings.TrimSpace(string(commit)), b)
}

func unpackGitArchive(url, commit string, archive []byte) (Package, error) {
	p := Package{Source: url, Commit: commit, Files: []File{}, Profiles: []string{}}
	tr := tar.NewReader(bytes.NewReader(archive))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Package{}, err
		}
		if h.Typeflag == tar.TypeDir || h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size > MaxBytes {
			return Package{}, fmt.Errorf("拒绝 git 链接、特殊文件或超大文件：%s", h.Name)
		}
		data, err := io.ReadAll(io.LimitReader(tr, MaxBytes+1))
		if err != nil {
			return Package{}, err
		}
		if err = p.add(h.Name, fs.FileMode(h.Mode), data); err != nil {
			return Package{}, err
		}
	}
	return p.finish()
}
