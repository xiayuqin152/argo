package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
