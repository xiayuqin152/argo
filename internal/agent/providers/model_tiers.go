package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/statefile"
)

// ModelTier selects an existing CLI profile and optionally one of its models.
// Rank 1 is strongest; 0, quota unknown and speed unknown mean unassessed.
// Quota describes the user's account, never a property inferred from a vendor.
type ModelTier struct {
	ID         string `json:"id"`
	CLI        string `json:"cli"`
	Model      string `json:"model"`
	Rank       int    `json:"rank"`
	Quota      string `json:"quota"` // limited, unlimited, unknown
	Speed      string `json:"speed"` // fast, medium, slow, unknown
	Strengths  string `json:"strengths"`
	Weaknesses string `json:"weaknesses"`
	Suitable   string `json:"suitable"`
}

// ModelTierProblem is why a profile cannot run a background task, or "" when
// it can. The settings response and the lead prompt share this judgment so a
// tier is never listed as usable on one surface and rejected on the other.
func ModelTierProblem(p model.Profile) string {
	if !Available(p) {
		return "CLI 未安装"
	}
	if p.Engine != "claude" && p.Engine != "codex" {
		return "后台任务只支持 Claude 系与 Codex 系 profile"
	}
	return ""
}

type modelTiersFile struct {
	Version int         `json:"version"`
	Tiers   []ModelTier `json:"tiers"`
}

// A separate kind leaves roles.json unchanged. Older releases do not own this
// file and retain it; future versions are refused by the shared statefile layer.
var modelTiersKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "model-tiers", Class: "roles", Label: "模型档位表",
	Root: statefile.ConfigRoot, Glob: "model-tiers.json", Current: 1, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}}, InPlace: true,
})

func ModelTiersPath() (string, error) {
	path, err := ConfigPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "model-tiers.json"), nil
}

// LoadModelTiers reads the saved table, or derives the defaults from the
// current CLI catalog when no table exists. The catalog is read once and its
// error is returned: a saved table must not be presented as if its profiles
// were missing when config.json is broken.
func LoadModelTiers() ([]ModelTier, bool, error) {
	catalog, err := Catalog()
	if err != nil {
		return nil, false, err
	}
	return LoadModelTiersWithCatalog(catalog)
}

// LoadModelTiersWithCatalog is LoadModelTiers for a caller that already read
// the catalog (the settings response and the lead prompt need the same
// profiles). It keeps the single catalog read and its error.
func LoadModelTiersWithCatalog(catalog []ProfileInfo) ([]ModelTier, bool, error) {
	path, err := ModelTiersPath()
	if err != nil {
		return nil, false, err
	}
	doc, err := modelTiersKind.Load(path)
	if err != nil {
		return nil, false, err
	}
	if doc.Data == nil {
		return DefaultModelTiers(catalog), false, nil
	}
	var f modelTiersFile
	err = json.Unmarshal(doc.Data, &f)
	if err == nil {
		err = ValidateModelTiers(f.Tiers)
	}
	if err != nil {
		return nil, false, &statefile.UnreadableError{Kind: modelTiersKind, Path: path, Err: err}
	}
	if f.Tiers == nil {
		f.Tiers = []ModelTier{}
	}
	return f.Tiers, true, nil
}

func SaveModelTiers(tiers []ModelTier) error {
	if err := ValidateModelTiers(tiers); err != nil {
		return err
	}
	if tiers == nil {
		tiers = []ModelTier{}
	}
	path, err := ModelTiersPath()
	if err != nil {
		return err
	}
	return modelTiersKind.Write(path, modelTiersFile{Version: modelTiersKind.Current, Tiers: tiers})
}

func ResetModelTiers() (string, error) {
	path, err := ModelTiersPath()
	if err != nil {
		return "", err
	}
	return backupRoleTable(path)
}

func ValidateModelTiers(tiers []ModelTier) error {
	if len(tiers) > 128 {
		return errors.New("模型档位最多 128 个")
	}
	seen := map[string]bool{}
	for _, t := range tiers {
		if strings.TrimSpace(t.ID) != t.ID || t.ID == "" || strings.HasPrefix(t.ID, "-") || model.OneLine(t.ID) != t.ID || utf8.RuneCountInString(t.ID) > 160 {
			return fmt.Errorf("档位 ID %q 不合法（1~160 字的一行，不以 - 开头）", t.ID)
		}
		if seen[t.ID] {
			return fmt.Errorf("档位 ID %q 重复", t.ID)
		}
		seen[t.ID] = true
		if strings.TrimSpace(t.CLI) == "" || model.OneLine(t.CLI) != t.CLI || len(t.CLI) > 100 {
			return fmt.Errorf("档位 %s 需要选一个 CLI", t.ID)
		}
		if err := validTaskModel(t.Model); err != nil {
			return fmt.Errorf("档位 %s：%w", t.ID, err)
		}
		if t.Rank < 0 || t.Rank > 3 || !slices.Contains([]string{"limited", "unlimited", "unknown"}, t.Quota) || !slices.Contains([]string{"fast", "medium", "slow", "unknown"}, t.Speed) {
			return fmt.Errorf("档位 %s 的能力、额度或速度不合法", t.ID)
		}
		for _, text := range []string{t.Strengths, t.Weaknesses, t.Suitable} {
			if model.OneLine(text) != text || utf8.RuneCountInString(text) > 200 {
				return fmt.Errorf("档位 %s 的说明需为一行、最多 200 字", t.ID)
			}
		}
	}
	return nil
}

// ValidTaskModel validates an optional explicit model name: empty means the
// CLI default; non-empty must be <= 200 bytes, not start with '-', and contain
// no whitespace, control characters, or glob wildcards.
func ValidTaskModel(name string) error {
	return validTaskModel(name)
}

func validTaskModel(name string) error {
	if name != "" && (len(name) > 200 || strings.HasPrefix(name, "-") || strings.IndexFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 || strings.ContainsAny(name, "*?[]")) {
		return errors.New("模型名需为完整名称，不含空白、控制字符或通配符，不以 - 开头")
	}
	return nil
}

// DefaultModelTiers uses declared model names, not wrapper names or scripts.
// Models on a profile are attribution patterns; only exact names are usable as
// initial candidates. Selection still relies on the user's CLI/account access.
func DefaultModelTiers(catalog []ProfileInfo) []ModelTier {
	out := []ModelTier{}
	for _, p := range catalog {
		if !p.Available || p.Hidden || (p.Engine != "claude" && p.Engine != "codex") {
			continue
		}
		var names []string
		_, pinned := splitModelArgs(p.Args, p.Engine)
		if pinned != "" && validTaskModel(pinned) == nil {
			names = append(names, pinned)
		}
		for _, name := range p.Models {
			if name != "" && validTaskModel(name) == nil && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		if len(names) == 0 && IsNativeCommand(p.Profile) {
			switch p.Engine {
			case "claude":
				names = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}
			case "codex":
				names = []string{"gpt-6-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-luna"}
			}
		}
		if len(names) == 0 {
			names = []string{""}
		}
		for _, name := range names {
			t := initialModelTier(name)
			t.ID, t.CLI, t.Model = p.Name, p.Name, name
			if name != "" {
				t.ID += "/" + name
			}
			out = append(out, t)
		}
	}
	return out
}

// Initial family assessments (2026-11-12), with sources and effort/latency
// qualifications in docs/model-tiers.md. Account quotas always start unknown.
func initialModelTier(name string) ModelTier {
	t := ModelTier{Quota: "unknown", Speed: "unknown", Strengths: "未知", Weaknesses: "模型或能力未确认", Suitable: "先确认模型，或用小任务评估"}
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "claude-opus") || n == "opus", strings.Contains(n, "gpt-6-astra"), strings.Contains(n, "gemini-4-carbon"):
		t.Rank, t.Speed = 1, "slow"
		t.Strengths, t.Weaknesses, t.Suitable = "复杂推理、跨模块判断与长程任务", "深度推理耗时较长", "模糊子目标澄清、架构决策、困难修复与评审"
	case strings.Contains(n, "gpt-6.1-sol"), strings.Contains(n, "claude-sonnet") || n == "sonnet":
		t.Rank, t.Speed = 2, "medium"
		t.Strengths, t.Weaknesses, t.Suitable = "编码、分析与工程执行", "复杂任务需提高推理投入或升档", "有边界的实现、集成、冷读评审"
	case strings.Contains(n, "gpt-6.1-terra"):
		t.Rank, t.Speed = 2, "fast"
		t.Strengths, t.Weaknesses, t.Suitable = "快速执行、视觉理解与工具操作", "高难推理优先更强档", "明确规格实现、界面与资料处理"
	case strings.Contains(n, "kimi"):
		t.Rank, t.Speed = 2, "slow"
		t.Strengths, t.Weaknesses, t.Suitable = "长上下文、明确规格的工程执行", "需完整规格和验收标准；复杂决策交上级", "大文件调研、有规格的实现与长耗时任务"
	case strings.Contains(n, "gemini") && (strings.Contains(n, "pro") || strings.Contains(n, "argon")):
		t.Rank, t.Speed = 2, "medium"
		t.Strengths, t.Weaknesses, t.Suitable = "长上下文、多模态与工程分析", "版本与推理投入影响能力；需明确验收", "代码调研、资料综合、有规格的实现"
	case strings.Contains(n, "deepseek"), strings.Contains(n, "claude-haiku") || n == "haiku", strings.Contains(n, "gemini") && strings.Contains(n, "flash"), strings.Contains(n, "gpt-6-luna"):
		t.Rank, t.Speed = 3, "fast"
		t.Strengths, t.Weaknesses, t.Suitable = "快速批量处理与明确任务", "模糊需求、跨模块判断需上级给规格或升档", "scout 检索、日志整理、机械改动与批量探测"
	}
	return t
}

// splitModelArgs removes native model options before applying a task override.
// Other profile arguments, including permission and session-home settings, stay
// subject to the existing task validation. Codex -c model= is also a selector.
func splitModelArgs(args []string, engine string) (rest []string, name string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		flag, value, inline := strings.Cut(a, "=")
		if engine == "codex" && strings.HasPrefix(a, "-m") && len(a) > 2 {
			flag, value, inline = "-m", strings.TrimPrefix(a[2:], "="), true
		}
		if engine == "codex" && strings.HasPrefix(a, "-c") && len(a) > 2 {
			flag, value, inline = "-c", strings.TrimPrefix(a[2:], "="), true
		}
		if flag == "--model" || engine == "codex" && flag == "-m" {
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
			}
			name = value
			continue
		}
		if engine == "codex" && (flag == "-c" || flag == "--config") {
			v := value
			if !inline && i+1 < len(args) {
				v = args[i+1]
			}
			key, modelValue, ok := strings.Cut(v, "=")
			if ok && strings.TrimSpace(key) == "model" {
				name = strings.Trim(strings.TrimSpace(modelValue), "\"'")
				if !inline {
					i++
				}
				continue
			}
		}
		rest = append(rest, a)
	}
	return rest, name
}

func taskModelProfile(p model.Profile, name string) (model.Profile, error) {
	return WithModel(p, name)
}

// ProfileModel is the explicit launch choice, distinct from the CLI's last
// reported model (which can differ after a native picker or fallback).
func ProfileModel(p model.Profile) string {
	_, name := splitModelArgs(p.Args, p.Engine)
	return name
}

// WithModel applies an explicit model to a copy of a saved launch profile.
// Foreground session restarts and background tasks use the same native flags;
// other arguments and the configured profile itself are left alone.
func WithModel(p model.Profile, name string) (model.Profile, error) {
	if err := validTaskModel(name); err != nil {
		return p, err
	}
	if name == "" {
		return p, nil
	}
	if p.Engine != "claude" && p.Engine != "codex" {
		return p, fmt.Errorf("CLI %s 不支持指定模型", p.Name)
	}
	p.Args, _ = splitModelArgs(p.Args, p.Engine)
	flag := "--model"
	if p.Engine == "codex" {
		flag = "-m"
	}
	p.Args = append(p.Args, flag, name)
	return p, nil
}

// resolveTaskTier only chooses the existing profile/model; it neither raises
// autonomy nor starts a separate scheduler. Role autonomy remains authoritative.
func resolveTaskTier(spec TaskSpec) (TaskSpec, error) {
	if spec.Tier == "" {
		return spec, nil
	}
	if spec.Model != "" {
		return spec, errors.New("--tier 和 --model 只能选一个")
	}
	tiers, _, err := LoadModelTiers()
	if err != nil {
		return spec, err
	}
	for _, t := range tiers {
		if t.ID != spec.Tier {
			continue
		}
		if spec.CLI != "" {
			a, err := TaskProfile(spec.CLI)
			if err != nil {
				return spec, err
			}
			b, err := TaskProfile(t.CLI)
			if err != nil {
				return spec, err
			}
			if a.Name != b.Name {
				return spec, errors.New("--cli 与所选档位的 CLI 不一致")
			}
		}
		spec.CLI, spec.Model, spec.TierMeta, spec.TierRank = t.CLI, t.Model, t.ID, t.Rank
		return spec, nil
	}
	return spec, fmt.Errorf("没有模型档位 %q；在设置 → Agent → 模型档位查看 ID", spec.Tier)
}

func modelTiersSection() string {
	catalog, err := Catalog()
	if err != nil {
		return "模型档位表读取失败：" + model.OneLine(err.Error()) + "；先核实 CLI 配置，用 --cli 与 --model 明确指定。"
	}
	tiers, _, err := LoadModelTiersWithCatalog(catalog)
	if err != nil {
		return "模型档位表读取失败：" + model.OneLine(err.Error()) + "；先核实 CLI/模型，用 --cli 与 --model 明确指定。"
	}
	profiles := ProfilesFromCatalog(catalog)
	var b strings.Builder
	b.WriteString("模型档位（设置 → Agent → 模型档位；1 最强、2 工程、3 快速、0 未知；unknown 表示未评估，不臆设额度门槛；按子任务难度选，不绑定角色）：")
	for _, t := range tiers {
		status := ""
		if p, ok := MatchProfile(t.CLI, profiles); !ok {
			status = "，CLI 配置不存在或已移除"
		} else if problem := ModelTierProblem(p); problem != "" {
			status = "，" + problem
		}
		fmt.Fprintf(&b, "\n- --tier %s → %s / %s，能力 %d，额度 %s，速度 %s%s；擅长：%s；短板：%s；适合：%s", shellQuote(t.ID), t.CLI, firstNonEmpty(t.Model, "CLI 默认（模型未知）"), t.Rank, t.Quota, t.Speed, status, t.Strengths, t.Weaknesses, t.Suitable)
	}
	if len(tiers) == 0 {
		b.WriteString("\n（表为空；核实已安装 profile 后用 --cli 派发。）")
	}
	return b.String()
}
