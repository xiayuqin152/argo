// Package heal implements the v1.25 upstream-error self-heal card: rules
// configured in ~/.config/loom/config.json match an Agent's native error
// text and, only when the user clicks, run a local command with an argument
// array (no shell). Results are kept with the run so the card can show the
// output after a page reload and then offer 「续跑」.
package heal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/configfile"
)

var (
	extraDefaultsMu sync.RWMutex
	extraDefaults   []Rule
)

// RegisterExtraDefaults appends extension-contributed default heal rules.
func RegisterExtraDefaults(rules []Rule) {
	extraDefaultsMu.Lock()
	defer extraDefaultsMu.Unlock()
	for _, r := range rules {
		extraDefaults = append(extraDefaults, Rule{
			ID:             r.ID,
			Match:          r.Match,
			Description:    r.Description,
			Command:        append([]string(nil), r.Command...),
			TimeoutSeconds: r.TimeoutSeconds,
		})
	}
}

// DefaultRules are examples, not automations: nothing runs until the user
// clicks a rule on the error card. Users edit or delete them in Settings.
func DefaultRules() []Rule {
	extraDefaultsMu.RLock()
	extra := make([]Rule, len(extraDefaults))
	copy(extra, extraDefaults)
	extraDefaultsMu.RUnlock()
	out := make([]Rule, 0, len(extra)+2)
	out = append(out, extra...)
	out = append(out,
		Rule{
			ID:          "upstream-refresh",
			Match:       `(?i)(no (?:other )?eligible upstream account|refresh_required)`,
			Description: "重连本地模型网关上游（示例）",
			Command:     []string{"gateway-recover-upstream"},
		},
		Rule{
			ID:          "dns-flush",
			Match:       `(?i)(ENOTFOUND|EAI_AGAIN|getaddrinfo|name resolution)`,
			Description: "清空本地 DNS 缓存（Linux 示例）",
			Command:     []string{"resolvectl", "flush-caches"},
		},
	)
	return out
}

// Rule is one editable match-and-command pair.
type Rule struct {
	ID             string   `json:"id"`
	Match          string   `json:"match"` // regular expression over the error text
	Description    string   `json:"description,omitempty"`
	Command        []string `json:"command"` // args array; Command[0] is the executable
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty"`
}

// RuleView adds what the page needs to show availability.
type RuleView struct {
	Rule
	Available bool   `json:"available"`
	Path      string `json:"path,omitempty"`
}

// RulesResponse is GET /api/heal/rules.
type RulesResponse struct {
	Rules    []Rule     `json:"rules"`
	Defaults []Rule     `json:"defaults"`
	Builtin  bool       `json:"builtin"` // no saved rules yet: the examples are shown
	Config   string     `json:"config,omitempty"`
	Views    []RuleView `json:"views,omitempty"`
}

// Result is one execution, as the card shows it.
type Result struct {
	Rule      string    `json:"rule"`
	Run       string    `json:"run,omitempty"`
	Command   []string  `json:"command"`
	ExitCode  int       `json:"exitCode"`
	Output    string    `json:"output"`
	Truncated bool      `json:"truncated,omitempty"`
	Started   time.Time `json:"started"`
	Finished  time.Time `json:"finished"`
	Error     string    `json:"error,omitempty"`
}

// Service serves the heal routes and serialises config rewrites.
type Service struct {
	mu      sync.Mutex
	running map[string]bool
}

func New() *Service { return &Service{running: map[string]bool{}} }

const (
	configKey      = "heal"
	maxRules       = 50
	maxOutput      = 64 << 10
	defaultTimeout = 120 * time.Second
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Register adds the routes to the API mux (behind the auth guard).
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/heal/rules", s.getRules)
	mux.HandleFunc("PUT /api/heal/rules", s.putRules)
	mux.HandleFunc("POST /api/heal/run", s.run)
	mux.HandleFunc("GET /api/heal/latest", s.latest)
}

type section struct {
	Rules []Rule `json:"rules"`
}

func configPath() (string, error) { return providers.ConfigPath() }

// readSection returns the "heal" object and whether it is present.
func readSection() (section, string, bool, error) {
	path, err := configPath()
	if err != nil {
		return section{}, "", false, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return section{}, path, false, nil
	}
	if err != nil {
		return section{}, path, false, err
	}
	var top map[string]json.RawMessage
	if len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, &top); err != nil {
			return section{}, path, false, fmt.Errorf("读取 %s 失败：%v", path, err)
		}
	}
	raw, ok := top[configKey]
	if !ok || string(raw) == "null" {
		return section{}, path, false, nil
	}
	var sec section
	if err := json.Unmarshal(raw, &sec); err != nil {
		return section{}, path, false, fmt.Errorf("%s 里的 \"heal\" 格式不对：%v", path, err)
	}
	return sec, path, true, nil
}

// Rules returns the effective rules and whether they are the built-in
// examples (no saved section).
func Rules() ([]Rule, bool, string, error) {
	sec, path, present, err := readSection()
	if err != nil {
		return nil, false, path, err
	}
	if !present {
		return DefaultRules(), true, path, nil
	}
	if err := validateRules(sec.Rules); err != nil {
		return nil, false, path, err
	}
	if sec.Rules == nil {
		sec.Rules = []Rule{}
	}
	return sec.Rules, false, path, nil
}

// SaveRules validates and stores the user's rules, keeping every other
// config.json key. An empty list disables self-heal without restoring the
// examples.
func SaveRules(rules []Rule) error {
	if rules == nil {
		rules = []Rule{}
	}
	if err := validateRules(rules); err != nil {
		return err
	}
	return configfile.Update(func(top map[string]json.RawMessage) error {
		raw, err := json.Marshal(section{Rules: rules})
		if err != nil {
			return err
		}
		top[configKey] = raw
		return nil
	})
}

// ValidateRules is SaveRules' check without the write (FT28-01 import preview).
func ValidateRules(rules []Rule) error { return validateRules(rules) }

func validateRules(rules []Rule) error {
	if len(rules) > maxRules {
		return fmt.Errorf("自愈规则最多 %d 条", maxRules)
	}
	seen := map[string]bool{}
	for i, r := range rules {
		if !idPattern.MatchString(r.ID) {
			return fmt.Errorf("第 %d 条规则的 id 不合法", i+1)
		}
		if seen[r.ID] {
			return fmt.Errorf("规则 id %q 重复", r.ID)
		}
		seen[r.ID] = true
		if r.Match == "" || len(r.Match) > 500 {
			return fmt.Errorf("规则 %s 的匹配表达式为空或过长", r.ID)
		}
		if _, err := regexp.Compile(r.Match); err != nil {
			return fmt.Errorf("规则 %s 的匹配表达式不合法：%v", r.ID, err)
		}
		if model.OneLine(r.Description) != r.Description || len(r.Description) > 200 {
			return fmt.Errorf("规则 %s 的说明不合法", r.ID)
		}
		if len(r.Command) == 0 || len(r.Command) > 32 {
			return fmt.Errorf("规则 %s 需要 1~32 个参数", r.ID)
		}
		for _, arg := range r.Command {
			if arg == "" || len(arg) > 500 || strings.ContainsAny(arg, "\x00\n\r") {
				return fmt.Errorf("规则 %s 的参数不合法", r.ID)
			}
		}
		if r.TimeoutSeconds != 0 && (r.TimeoutSeconds < 1 || r.TimeoutSeconds > 600) {
			return fmt.Errorf("规则 %s 的超时要在 1~600 秒之间", r.ID)
		}
	}
	return nil
}

func (r Rule) timeout() time.Duration {
	if r.TimeoutSeconds > 0 {
		return time.Duration(r.TimeoutSeconds) * time.Second
	}
	return defaultTimeout
}

// resolve finds an executable on PATH or in ~/.local/bin, where the user's
// wrapper scripts live but a sparse agent PATH may omit.
func resolve(name string) (string, error) {
	if path, err := exec.LookPath(name); err == nil {
		return path, nil
	}
	if home, err := os.UserHomeDir(); err == nil && !strings.Contains(name, "/") {
		path := filepath.Join(home, ".local", "bin", name)
		if info, err := os.Stat(path); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return path, nil
		}
	}
	return "", fmt.Errorf("%s 不在 PATH 或 ~/.local/bin 里", name)
}

// Run executes one rule. Execution failures (nonzero exit) are returned in
// the Result, not as an error; only bad input and a missing command are
// errors.
func (s *Service) Run(ruleID, runID string) (Result, error) {
	rules, _, _, err := Rules()
	if err != nil {
		return Result{}, err
	}
	var rule *Rule
	for i := range rules {
		if rules[i].ID == ruleID {
			rule = &rules[i]
			break
		}
	}
	if rule == nil {
		return Result{}, fmt.Errorf("没有 id 为 %q 的自愈规则", ruleID)
	}
	key := runID
	if key == "" {
		key = "rule:" + ruleID
	}
	s.mu.Lock()
	if key != "" && s.running[key] {
		s.mu.Unlock()
		return Result{}, errors.New("这个 Agent 的自愈命令还在执行")
	}
	s.running[key] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, key)
		s.mu.Unlock()
	}()

	var cwd string
	if runID != "" {
		m, err := store.Manifest(runID)
		if err != nil {
			return Result{}, fmt.Errorf("没有这个 Agent：%v", err)
		}
		if info, err := os.Stat(m.CWD); err == nil && info.IsDir() {
			cwd = m.CWD
		}
	}
	path, err := resolve(rule.Command[0])
	if err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), rule.timeout())
	defer cancel()
	cmd := exec.CommandContext(ctx, path, rule.Command[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = os.Environ()
	// Its own process group: a timeout ends what a wrapper script started,
	// and WaitDelay stops a leftover child holding the output pipe from
	// blocking the request past the timeout.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	out := &limitedBuffer{max: maxOutput}
	cmd.Stdout, cmd.Stderr = out, out
	started := time.Now().UTC()
	err = cmd.Run()
	finished := time.Now().UTC()
	res := Result{Rule: rule.ID, Run: runID, Command: append([]string(nil), rule.Command...), Output: out.String(), Truncated: out.truncated, Started: started, Finished: finished}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			res.ExitCode = exit.ExitCode()
			res.Error = err.Error()
		} else {
			res.ExitCode = -1
			res.Error = err.Error()
		}
		if ctx.Err() == context.DeadlineExceeded {
			res.Error = fmt.Sprintf("命令超时（%s）", rule.timeout())
		}
	}
	if runID != "" {
		if werr := store.Write(runID, "heal.json", res); werr != nil {
			return res, fmt.Errorf("命令已执行，但结果未保存：%w", werr)
		}
	}
	return res, nil
}

type limitedBuffer struct {
	b         bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if left := l.max - l.b.Len(); left > 0 {
		if len(p) > left {
			l.b.Write(p[:left])
			l.truncated = true
		} else {
			l.b.Write(p)
		}
	} else if n > 0 {
		l.truncated = true
	}
	return n, nil
}

func (l *limitedBuffer) String() string { return l.b.String() }

// Latest returns the run's last heal execution, if any.
func Latest(runID string) (*Result, error) {
	if runID == "" {
		return nil, nil
	}
	var res Result
	if err := store.Read(runID, "heal.json", &res); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return &res, nil
}

func (s *Service) getRules(w http.ResponseWriter, r *http.Request) {
	rules, builtin, path, err := Rules()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	views := make([]RuleView, len(rules))
	for i, rule := range rules {
		v := RuleView{Rule: rule}
		if path, err := resolve(rule.Command[0]); err == nil {
			v.Available, v.Path = true, path
		}
		views[i] = v
	}
	writeJSON(w, http.StatusOK, RulesResponse{
		Rules: rules, Defaults: DefaultRules(), Builtin: builtin, Config: path, Views: views,
	})
}

func (s *Service) putRules(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Rules []Rule `json:"rules"`
	}
	if err := decode(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if body.Rules == nil {
		body.Rules = []Rule{}
	}
	if err := SaveRules(body.Rules); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	s.getRules(w, r)
}

func (s *Service) run(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Rule string `json:"rule"`
		Run  string `json:"run"`
	}
	if err := decode(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(body.Rule) == "" {
		writeError(w, http.StatusBadRequest, errors.New("缺少 rule"))
		return
	}
	res, err := s.Run(body.Rule, body.Run)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Service) latest(w http.ResponseWriter, r *http.Request) {
	run := r.URL.Query().Get("run")
	if run == "" {
		writeJSON(w, http.StatusOK, map[string]any{"result": nil})
		return
	}
	if _, err := store.Dir(run); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	res, err := Latest(run)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": res})
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	return dec.Decode(v)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	apierr.Write(w, status, err)
}
