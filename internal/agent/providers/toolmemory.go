package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"loom/internal/paths"
)

// FT150-03: Claude Code (2.1.289) puts each Bash tool command in a memory
// cgroup capped at CLAUDE_CODE_TOOL_MEMORY_LIMIT on Linux, so a runaway build
// or test is killed instead of filling the machine; it reports the kill to the
// model itself. Argo sets it for the Claude-engine Agents and tasks it starts
// when 设置 → Agent 自动化 has a limit, and leaves the environment alone when
// it has none (the CLI's own default then applies).
const ToolMemoryVar = "CLAUDE_CODE_TOOL_MEMORY_LIMIT"

// MinToolMemory keeps a typo ("8" is 8 bytes to the CLI) from killing every
// command.
const MinToolMemory = 256 << 20

// toolMemoryPattern is the CLI's own grammar: a number, an optional k/m/g/t
// (powers of 1024) and an optional b/ib.
var toolMemoryPattern = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*([kmgt]?)(?:i?b)?$`)

// ParseToolMemoryLimit is the limit in bytes as the CLI reads s.
func ParseToolMemoryLimit(s string) (int64, error) {
	m := toolMemoryPattern.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("内存上限 %q 不是「数字 + 单位」，例如 8G、512M", s)
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	if m[2] != "" {
		n *= math.Pow(1024, float64(strings.Index("kmgt", strings.ToLower(m[2]))+1))
	}
	if n < MinToolMemory {
		return 0, fmt.Errorf("内存上限 %q 太小，至少 256M", s)
	}
	return int64(n), nil
}

// ToolMemoryLimit is the saved limit, "" when none. The automation service
// owns and validates <config>/automation.json; this only reads its field, so
// a task runner process sees the value without the service.
func ToolMemoryLimit() (string, error) {
	dir, err := paths.ConfigDir()
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(dir, "automation.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var doc struct {
		ToolMemoryLimit string `json:"toolMemoryLimit"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return "", fmt.Errorf("automation.json：%w", err)
	}
	if doc.ToolMemoryLimit == "" {
		return "", nil
	}
	if _, err := ParseToolMemoryLimit(doc.ToolMemoryLimit); err != nil {
		return "", err
	}
	return strings.TrimSpace(doc.ToolMemoryLimit), nil
}

// ToolMemoryEnv is what a launch of engine adds for the saved limit.
func ToolMemoryEnv(engine string) ([]string, error) {
	if engine != "claude" {
		return nil, nil
	}
	limit, err := ToolMemoryLimit()
	if err != nil || limit == "" {
		return nil, err
	}
	return []string{ToolMemoryVar + "=" + limit}, nil
}
