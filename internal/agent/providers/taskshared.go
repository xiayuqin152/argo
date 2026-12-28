package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"golang.org/x/sys/unix"

	"loom/internal/control"
	"loom/internal/paths"
)

// prependSharedRules reads --with files in order and puts their content
// before the task prompt. The metadata records the absolute path and SHA-256
// so the input can be audited later even if the file changes.
func prependSharedRules(prompt string, files []string) (string, []TaskWithFile, error) {
	var b strings.Builder
	with := make([]TaskWithFile, 0, len(files))
	for i, name := range files {
		path, err := filepath.Abs(name)
		if err != nil {
			return "", nil, err
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", nil, fmt.Errorf("读取共享规则 %s 失败：%v", name, err)
		}
		if info.IsDir() {
			return "", nil, fmt.Errorf("共享规则 %s 是目录，不是文件", name)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return "", nil, fmt.Errorf("读取共享规则 %s 失败：%v", name, err)
		}
		sum := sha256.Sum256(content)
		hash := hex.EncodeToString(sum[:])
		with = append(with, TaskWithFile{Path: path, SHA256: hash})
		fmt.Fprintf(&b, "共享规则 %d：%s（sha256 %s）\n%s", i+1, path, hash, content)
		if len(content) > 0 && content[len(content)-1] != '\n' {
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	b.WriteString("任务：\n")
	b.WriteString(prompt)
	return b.String(), with, nil
}

const (
	maxContextFiles      = 16
	maxContextFileBytes  = 1 << 20 // 1 MiB per file
	maxContextTotalBytes = 4 << 20 // 4 MiB total across --context-file inputs
)

type stagedContextFile struct {
	source   string
	safeName string
	sha256   string
	data     []byte
}

var (
	contextPEMPrivateKey = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	contextKVSecretLine  = regexp.MustCompile(`(?im)(?:^\s*(?:export\s+)?|[{,\s])['"]?[A-Za-z0-9_.-]*(?:api[-_]?key|access[-_]?key|client[-_]?secret|private[-_]?key|secret|token|password|passwd|credential)[A-Za-z0-9_.-]*['"]?\s*[:=]\s*(['"]?)([^\s'",}#\r\n]{8,})`)
	contextDockerAuth    = regexp.MustCompile(`(?i)"auth"\s*:\s*"([A-Za-z0-9+/=]{12,})"`)
)

func contextUsage(format string, a ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, a...), Code: control.CodeUsage}
}

func checkContextFilePathSecret(p string) error {
	clean := filepath.Clean(p)
	slash := filepath.ToSlash(clean)
	for _, seg := range strings.Split(slash, "/") {
		lower := strings.ToLower(seg)
		switch lower {
		case ".ssh", ".aws", ".gnupg", ".kube", ".docker", ".codex":
			return contextUsage("--context-file 拒绝敏感凭证目录路径：%s", filepath.Base(p))
		}
	}
	if filepath.IsAbs(clean) {
		matchesInternalRoot := func(root string) bool {
			if root == "" {
				return false
			}
			for _, candidate := range []string{filepath.Clean(root), paths.Canonical(root)} {
				if candidate != "" && (clean == candidate || within(candidate, clean)) {
					return true
				}
			}
			return false
		}
		if tasksDir, err := TasksDir(); err == nil && matchesInternalRoot(tasksDir) {
			return contextUsage("--context-file 拒绝读取内部任务存储目录：%s", filepath.Base(p))
		}
		if cfgPath, err := ConfigPath(); err == nil && cfgPath != "" && matchesInternalRoot(filepath.Dir(cfgPath)) {
			return contextUsage("--context-file 拒绝读取内部配置目录：%s", filepath.Base(p))
		}
	}
	base := strings.ToLower(filepath.Base(slash))
	if base == ".env" || strings.HasPrefix(base, ".env.") ||
		strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") ||
		strings.HasSuffix(base, ".p12") || strings.HasSuffix(base, ".pfx") ||
		strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_dsa") ||
		strings.HasPrefix(base, "id_ecdsa") || strings.HasPrefix(base, "id_ed25519") ||
		(strings.Contains(base, "credentials") && strings.HasSuffix(base, ".json")) ||
		base == "auth.json" || base == ".git-credentials" ||
		base == ".netrc" || base == ".npmrc" || base == ".pypirc" || base == ".pgpass" ||
		base == "secrets.json" || base == "secrets.yaml" || base == "secrets.yml" {
		return contextUsage("--context-file 拒绝敏感密钥或凭证文件：%s", filepath.Base(p))
	}
	return nil
}

func isPlaceholderSecretValue(v string) bool {
	s := strings.TrimSpace(strings.Trim(v, `'"`))
	if s == "" || len(s) < 8 {
		return true
	}
	if (strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">")) ||
		(strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}")) ||
		strings.HasPrefix(s, "$(") {
		return true
	}
	lower := strings.ToLower(s)
	switch lower {
	case "changeme", "redacted", "placeholder", "example", "xxxxxxxx", "********", "<redacted>":
		return true
	}
	if strings.HasPrefix(lower, "your_") || strings.HasPrefix(lower, "your-") || strings.HasPrefix(lower, "example_") || strings.HasPrefix(lower, "example-") {
		return true
	}
	return false
}

func containsContextSecret(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	if contextPEMPrivateKey.Match(data) || secretToken.Match(data) || contextDockerAuth.Match(data) {
		return true
	}
	for _, m := range secretHeader.FindAll(data, -1) {
		trimmed := strings.TrimSpace(string(m))
		if idx := strings.IndexByte(trimmed, ':'); idx >= 0 {
			val := strings.TrimSpace(trimmed[idx+1:])
			for _, prefix := range []string{"bearer ", "basic ", "token ", "Bearer ", "Basic ", "Token "} {
				if strings.HasPrefix(val, prefix) {
					val = strings.TrimSpace(val[len(prefix):])
					break
				}
			}
			if !isPlaceholderSecretValue(val) {
				return true
			}
		}
	}
	for _, m := range secretURL.FindAll(data, -1) {
		s := string(m)
		if !(strings.Contains(s, "<") && strings.Contains(s, ">")) && !(strings.Contains(s, "${") && strings.Contains(s, "}")) {
			return true
		}
	}
	for _, m := range contextKVSecretLine.FindAllSubmatch(data, -1) {
		if len(m) >= 3 && !isPlaceholderSecretValue(string(m[2])) {
			return true
		}
	}
	return false
}

func openContextFileNoFollow(raw string) (*os.File, string, error) {
	if strings.TrimSpace(raw) == "" || strings.IndexByte(raw, 0) >= 0 {
		return nil, "", contextUsage("--context-file 路径无效")
	}
	if err := checkContextFilePathSecret(raw); err != nil {
		return nil, "", err
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return nil, "", contextUsage("--context-file 路径无效：%v", err)
	}
	if err := checkContextFilePathSecret(abs); err != nil {
		return nil, "", err
	}
	// Resolve ONLY fixed OS root aliases (e.g. macOS /tmp -> /private/tmp,
	// /var -> /private/var), never caller-controlled env vars such as TMPDIR.
	norm := filepath.Clean(abs)
	for _, sysPrefix := range []string{"/tmp", "/var"} {
		norm = diskAlias(sysPrefix)(norm)
	}
	if err := checkContextFilePathSecret(norm); err != nil {
		return nil, "", err
	}
	if norm == "/" {
		return nil, "", contextUsage("--context-file %s 不是普通文件", raw)
	}
	rootFD, err := openDirNoFollow("/")
	if err != nil {
		return nil, "", err
	}
	relDir := strings.TrimPrefix(filepath.ToSlash(filepath.Dir(norm)), "/")
	dirFD, err := walkSubdirsNoFollow(rootFD, splitRelComponents(relDir))
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, syscall.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil, "", contextUsage("--context-file 拒绝符号链接路径：%s", raw)
		}
		return nil, "", contextUsage("读取 --context-file %s 失败：%v", raw, err)
	}
	defer unix.Close(dirFD)
	f, err := openRegularAt(dirFD, filepath.Base(norm), unix.O_RDONLY, 0, raw)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, syscall.ELOOP) {
			return nil, "", contextUsage("--context-file 拒绝符号链接：%s", raw)
		}
		if errors.Is(err, paths.ErrNotRegular) || errors.Is(err, unix.EISDIR) {
			return nil, "", contextUsage("--context-file %s 不是普通文件", raw)
		}
		return nil, "", contextUsage("读取 --context-file %s 失败：%v", raw, err)
	}
	return f, norm, nil
}

func safeContextFileName(base string) string {
	var b strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 64 {
			break
		}
	}
	out := strings.TrimLeft(b.String(), ".")
	if out == "" {
		return "context"
	}
	return out
}

func loadContextFiles(files []string) ([]stagedContextFile, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if len(files) > maxContextFiles {
		return nil, contextUsage("--context-file 最多附加 %d 个文件", maxContextFiles)
	}
	out := make([]stagedContextFile, 0, len(files))
	var total int64
	for _, raw := range files {
		f, abs, err := openContextFileNoFollow(raw)
		if err != nil {
			return nil, err
		}
		data, rerr := io.ReadAll(io.LimitReader(f, maxContextFileBytes+1))
		_ = f.Close()
		if rerr != nil {
			return nil, contextUsage("读取 --context-file %s 失败：%v", raw, rerr)
		}
		if len(data) > maxContextFileBytes {
			return nil, contextUsage("--context-file %s 超过单文件 1 MiB 上限", filepath.Base(abs))
		}
		total += int64(len(data))
		if total > maxContextTotalBytes {
			return nil, contextUsage("--context-file 总大小超过 4 MiB 上限")
		}
		if containsContextSecret(data) {
			return nil, contextUsage("--context-file %s 疑似包含私钥或凭证敏感内容，已拒绝快照", filepath.Base(abs))
		}
		sum := sha256.Sum256(data)
		out = append(out, stagedContextFile{
			source:   abs,
			safeName: safeContextFileName(filepath.Base(abs)),
			sha256:   hex.EncodeToString(sum[:]),
			data:     data,
		})
	}
	return out, nil
}

func writeContextSnapshots(taskDir string, staged []stagedContextFile) ([]TaskContextFile, error) {
	if len(staged) == 0 {
		return nil, nil
	}
	ctxDir := filepath.Join(taskDir, "context")
	if err := os.Mkdir(ctxDir, 0o700); err != nil {
		return nil, err
	}
	out := make([]TaskContextFile, 0, len(staged))
	for i, s := range staged {
		snapPath := filepath.Join(ctxDir, fmt.Sprintf("%02d-%s", i+1, s.safeName))
		f, err := os.OpenFile(snapPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o400)
		if err != nil {
			return nil, err
		}
		if _, err := f.Write(s.data); err != nil {
			_ = f.Close()
			return nil, err
		}
		if err := f.Chmod(0o400); err != nil {
			_ = f.Close()
			return nil, err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return nil, err
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
		out = append(out, TaskContextFile{
			Source:   s.source,
			Snapshot: snapPath,
			SHA256:   s.sha256,
			Bytes:    int64(len(s.data)),
		})
	}
	return out, nil
}

func quotePromptPath(p string) string {
	if strings.ContainsFunc(p, unicode.IsControl) || strings.ContainsAny(p, "  ") {
		return strconv.Quote(p)
	}
	return p
}

func prependContextFilePointers(prompt string, files []TaskContextFile) string {
	if len(files) == 0 {
		return prompt
	}
	var b strings.Builder
	b.WriteString("只读上下文快照（--context-file，仅附路径与校验指针，按需自行读取，禁止修改）：\n")
	for i, f := range files {
		short := f.SHA256
		if len(short) > 12 {
			short = short[:12]
		}
		fmt.Fprintf(&b, "- [%d] %s → 快照：%s（原路径：%s，%d 字节，sha256:%s，权限 0400）\n",
			i+1, quotePromptPath(filepath.Base(f.Source)), quotePromptPath(f.Snapshot), quotePromptPath(f.Source), f.Bytes, short)
	}
	b.WriteByte('\n')
	b.WriteString(prompt)
	return b.String()
}
