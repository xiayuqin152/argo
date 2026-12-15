package loginenv

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"loom/internal/hostenv"
	"loom/internal/redact"
)

// FT64-04: where an Agent's environment (or ptyd's, for loomd doctor) differs
// from what a fresh login shell of the user exports now. Values never leave
// as they are: a Digest hashes the values used in comparisons, and only the
// variables a user compares by eye (PATH, the proxies) are shown, redacted.

// Digest is what is recorded of an environment.
type Digest struct {
	Hash  map[string]string `json:"hash"`
	Shown map[string]string `json:"shown,omitempty"`
	// Inherited are the keys holding launcher state (hostenv), decided on
	// the values when the digest is taken.
	Inherited []string `json:"inherited,omitempty"`
}

// shownKeys are compared and shown by value (case-insensitive for proxies).
var shownKeys = []string{"PATH", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"}

func shown(key string) bool { return slices.Contains(shownKeys, strings.ToUpper(key)) }

// argoKeys are set by Argo itself for its terminals and Agents; a login shell
// cannot have them, so they are no difference.
var argoKeys = []string{"TERM", "COLORTERM", "TERM_PROGRAM", "BROWSER", "CLAUDE_CODE_SSE_PORT", "CLAUDE_CODE_AUTO_CONNECT_IDE",
	"ENABLE_IDE_INTEGRATION", "CLAUDE_CODE_IDE_SKIP_AUTO_INSTALL", "CLAUDE_CODE_TASK_LIST_ID", "CLAUDE_CODE_ENABLE_TELEMETRY",
	"ADB_SERVER_SOCKET", "ANDROID_ADB_SERVER_PORT", "ANDROID_ADB_SERVER_HOST", "USBMUXD_SOCKET_ADDRESS"}

func argoKey(key string) bool {
	return slices.Contains(argoKeys, key) || volatile[key] ||
		strings.HasPrefix(key, "LOOM_") || strings.HasPrefix(key, "ARGO_") || strings.HasPrefix(key, "__argo_") || strings.HasPrefix(key, "OTEL_")
}

// DigestOf records only the keys used for comparison. An ignored variable
// can still identify an inherited launcher, so keep that diagnostic by name.
func DigestOf(env []string) Digest {
	d := Digest{Hash: map[string]string{}, Shown: map[string]string{}}
	for _, e := range env {
		key, value, ok := strings.Cut(e, "=")
		if !ok || key == "" {
			continue
		}
		if hostenv.Inherited(key, value) {
			d.Inherited = append(d.Inherited, key)
		}
		if argoKey(key) {
			continue
		}
		sum := sha256.Sum256([]byte(value))
		d.Hash[key] = hex.EncodeToString(sum[:8])
		if shown(key) {
			d.Shown[key] = display(key, value)
		}
	}
	slices.Sort(d.Inherited)
	return d
}

// display is a value fit to show: proxy credentials masked, then the shared
// redaction rules (D79). The credentials are everything between the scheme
// (if any) and the last @ before the first space. Tools take a password with
// unencoded / # ? % (BG259-01) and a proxy without a scheme (BG246-01), and
// url.Parse refuses or misreads both, so no parsing is relied on.
func display(key, value string) string {
	if strings.ToUpper(key) != "PATH" && strings.ToUpper(key) != "NO_PROXY" {
		value = maskUserinfo(value)
	}
	return redact.Text(value)
}

func maskUserinfo(value string) string {
	start := 0
	if i := strings.Index(value, "://"); i >= 0 {
		start = i + len("://")
	}
	end := len(value)
	if i := strings.IndexFunc(value[start:], unicode.IsSpace); i >= 0 {
		end = start + i
	}
	at := strings.LastIndexByte(value[start:end], '@')
	if at < 0 {
		return value
	}
	return value[:start] + redact.Mask + value[start+at:]
}

// Change is one variable that differs; Detail says how when it is shown.
type Change struct {
	Key    string `json:"key"`
	Detail string `json:"detail,omitempty"`
}

// Diff is how have differs from login.
type Diff struct {
	Missing   []string `json:"missing,omitempty"`   // the login shell has it, have does not
	Changed   []Change `json:"changed,omitempty"`   // both, different values
	Inherited []string `json:"inherited,omitempty"` // launcher state (hostenv) in have
}

// Empty reports no difference.
func (d Diff) Empty() bool { return len(d.Missing)+len(d.Changed)+len(d.Inherited) == 0 }

// Compare lists how have differs from login. Keys only have holds (ptyd's
// session values like LANG, the terminal's own) are no difference, except
// what the launching terminal or agent session left (hostenv), and Argo's own
// variables are ignored. PATH counts only entries have is missing: Argo puts
// its own in front.
func Compare(have, login Digest) Diff {
	var d Diff
	for key, h := range login.Hash {
		mine, ok := have.Hash[key]
		switch {
		case !ok:
			d.Missing = append(d.Missing, key)
		case key == "PATH":
			if lost := missingEntries(have.Shown[key], login.Shown[key]); len(lost) > 0 {
				d.Changed = append(d.Changed, Change{Key: key, Detail: "少了 " + strings.Join(lost, ":")})
			}
		case mine != h:
			c := Change{Key: key}
			if shown(key) {
				c.Detail = "Agent：" + orNone(have.Shown[key]) + " · 登录 shell：" + orNone(login.Shown[key])
			}
			d.Changed = append(d.Changed, c)
		}
	}
	d.Inherited = slices.Clone(have.Inherited)
	slices.Sort(d.Missing)
	slices.SortFunc(d.Changed, func(a, b Change) int { return strings.Compare(a.Key, b.Key) })
	return d
}

func orNone(s string) string {
	if s == "" {
		return "（空）"
	}
	return s
}

// missingEntries are the PATH entries of login that have lacks.
func missingEntries(have, login string) []string {
	mine := strings.Split(have, ":")
	var lost []string
	for _, e := range strings.Split(login, ":") {
		if e != "" && !slices.Contains(mine, e) && !slices.Contains(lost, e) {
			lost = append(lost, e)
		}
	}
	return lost
}

// Summary is the one line both the session info and loomd doctor show.
func (d Diff) Summary() string {
	var parts []string
	if len(d.Missing) > 0 {
		parts = append(parts, "少了："+names(d.Missing))
	}
	if len(d.Changed) > 0 {
		var cs []string
		for _, c := range d.Changed {
			if c.Detail != "" {
				cs = append(cs, c.Key+"（"+c.Detail+"）")
			} else {
				cs = append(cs, c.Key)
			}
		}
		parts = append(parts, "不同："+names(cs))
	}
	if len(d.Inherited) > 0 {
		parts = append(parts, "继承自启动它的终端或会话："+names(d.Inherited))
	}
	return strings.Join(parts, "；")
}

// names lists at most five, then a count.
func names(xs []string) string {
	if len(xs) <= 5 {
		return strings.Join(xs, "、")
	}
	return strings.Join(xs[:5], "、") + " 等 " + strconv.Itoa(len(xs)) + " 个"
}

// AgentFile is the run-directory record of what `_agent` gave its CLI.
const AgentFile = "agent-env.json"

// AgentRecord is AgentFile: the digest of one launch's environment.
type AgentRecord struct {
	Launch string `json:"launch"`
	Digest
}
