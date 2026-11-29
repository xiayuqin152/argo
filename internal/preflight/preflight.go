// Package preflight decides whether another loomd build may take over this
// machine (D68): every upgrade entry — `loomd install`/`setup`, the gateway's
// remote upgrade and the supervisor's handover — asks it first. The build
// about to run declares (`loomd version --json`) which state versions it
// reads and which ptyd protocols it can attach; a build that cannot read the
// state on disk is refused, and one that would strand live terminals in an
// older ptyd needs the user's confirmation of exactly those terminals.
package preflight

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"loom/internal/paths"
	"loom/internal/statefile"
)

// Target is a build's declaration, the output of `loomd version --json`.
// State and PTYDAttachable are absent from builds before D68.
type Target struct {
	Version        string                     `json:"version"`
	Commit         string                     `json:"commit"`
	PTYD           int                        `json:"ptyd"`
	Build          int                        `json:"build"`
	PTYDAttachable []int                      `json:"ptydAttachable,omitempty"`
	State          map[string]statefile.Range `json:"state,omitempty"`
}

// Attachable reports whether the target can talk to a ptyd of protocol v.
func (t Target) Attachable(v int) bool {
	if len(t.PTYDAttachable) == 0 {
		return v == t.PTYD
	}
	for _, a := range t.PTYDAttachable {
		if a == v {
			return true
		}
	}
	return false
}

// Probe runs exe version --json.
func Probe(exe string) (Target, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "version", "--json").Output()
	if err != nil {
		return Target{}, err
	}
	var t Target
	if err := json.Unmarshal(out, &t); err != nil || t.Version == "" {
		return Target{}, errors.New("version --json 输出无法解析")
	}
	return t, nil
}

// Terminal is a live terminal of a ptyd the target cannot attach.
type Terminal struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	CWD   string `json:"cwd,omitempty"`
	PTYD  int    `json:"ptyd"`
}

// Report is what Check found.
type Report struct {
	State    []statefile.Problem `json:"state,omitempty"`
	Stranded []Terminal          `json:"terminals,omitempty"`
	// Confirm is the token that confirms exactly Stranded; it changes as
	// soon as the list does.
	Confirm string `json:"confirm,omitempty"`
}

// Env is where Check looks.
type Env struct {
	Dirs statefile.Dirs
	// PTYDDir holds the ptyd sockets and their terminal lists (StateDir).
	PTYDDir string
}

// DefaultEnv is the user's directories.
func DefaultEnv() (Env, error) {
	d, err := statefile.DefaultDirs()
	if err != nil {
		return Env{}, err
	}
	return Env{Dirs: d, PTYDDir: d.State}, nil
}

// Check compares the machine with target. It never changes anything.
func Check(e Env, t Target) (Report, error) {
	var r Report
	var err error
	if r.State, err = statefile.CheckReadable(e.Dirs, t.State); err != nil {
		return r, err
	}
	running, err := runningPTYDs(e.PTYDDir)
	if err != nil {
		return r, err
	}
	for _, v := range running {
		if t.Attachable(v) {
			continue
		}
		list, err := terminals(e.PTYDDir, v)
		if err != nil {
			return r, err
		}
		r.Stranded = append(r.Stranded, list...)
	}
	if len(r.Stranded) > 0 {
		r.Confirm = token(t, r.Stranded)
	}
	return r, nil
}

// Error is a refused upgrade.
type Error struct {
	Report Report
	// Code is "state" (the target cannot read the state; no override) or
	// "ptyd" (live terminals would be stranded; confirm with Report.Confirm).
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

// Err is nil when the upgrade may go on: the state is readable and either
// nothing would be stranded or confirm is the token for exactly what would.
// A plain --force is no confirmation.
func (r Report) Err(t Target, confirm string) error {
	if len(r.State) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "argo %s 读不了这台机器上现有的状态，拒绝切换（数据保持原样）：", t.Version)
		classes := map[string]bool{}
		for i, p := range r.State {
			if i > 0 {
				b.WriteString("；")
			}
			b.WriteString(p.Message)
			classes[p.Class] = true
		}
		names := make([]string, 0, len(classes))
		for c := range classes {
			names = append(names, c)
		}
		sort.Strings(names)
		fmt.Fprintf(&b, "。要回到这个版本，先用 argo state restore <类别> --at <升级前快照的时间> 换回它能读的数据（类别：%s；argo state list 列出快照）", strings.Join(names, "、"))
		return &Error{Report: r, Code: "state", Msg: b.String()}
	}
	if len(r.Stranded) == 0 || confirm == r.Confirm {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "argo %s 用 ptyd 协议 v%d，接不回正在运行的 %d 个终端（它们会继续运行，但 Argo 看不到）：", t.Version, t.PTYD, len(r.Stranded))
	for i, term := range r.Stranded {
		if i > 0 {
			b.WriteString("、")
		}
		b.WriteString(term.Label())
	}
	if confirm != "" {
		b.WriteString("。终端列表在确认后变了，请重新确认")
	}
	fmt.Fprintf(&b, "。确认要升级时带上确认码 %s", r.Confirm)
	return &Error{Report: r, Code: "ptyd", Msg: b.String()}
}

// Label is how a terminal is named to the user.
func (t Terminal) Label() string {
	name := t.Title
	if name == "" {
		name = t.ID
	}
	if t.CWD != "" {
		return fmt.Sprintf("「%s」（%s）", name, t.CWD)
	}
	return "「" + name + "」"
}

func token(t Target, list []Terminal) string {
	ids := make([]string, len(list))
	for i, term := range list {
		ids[i] = strconv.Itoa(term.PTYD) + "/" + term.ID
	}
	sort.Strings(ids)
	return confirmationDigest(fmt.Sprintf("ptyd-v%d\n%s", t.PTYD, strings.Join(ids, "\n")))
}

// DaemonRestartConfirmation confirms an entire daemon incarnation, including
// terminals created after preview. It is distinct from a stranded-list token.
// The CLI validates validUntil before accepting the token.
func DaemonRestartConfirmation(daemon, binary string, validUntil int64) string {
	return confirmationDigest(fmt.Sprintf("restart-all-terminals-including-new\n%s\n%s\n%d", daemon, binary, validUntil))
}

func confirmationDigest(scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(sum[:6])
}

var socketName = regexp.MustCompile(`^ptyd-v([0-9]+)\.sock$`)

// runningPTYDs lists the protocols of the ptyd daemons that answer on their
// socket in dir. A socket nobody listens on is a leftover.
func runningPTYDs(dir string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range entries {
		m := socketName.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		v, _ := strconv.Atoi(m[1])
		sock, err := paths.ResolveSocketPath(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		c, err := net.DialTimeout("unix", sock, time.Second)
		if err != nil {
			continue
		}
		c.Close()
		out = append(out, v)
	}
	sort.Ints(out)
	return out, nil
}

// terminals reads the live list a ptyd of protocol v keeps next to its
// socket (ptyd-v<v>-terminals.json). Only the fields every version has are
// read; an unreadable list counts as one unnamed terminal, so the user is
// still asked.
func terminals(dir string, v int) ([]Terminal, error) {
	path := filepath.Join(dir, fmt.Sprintf("ptyd-v%d-terminals.json", v))
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f struct {
		Terminals []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			CWD    string `json:"cwd"`
			CwdNow string `json:"cwdNow"`
		} `json:"terminals"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return []Terminal{{ID: "ptyd-v" + strconv.Itoa(v), Title: "终端列表无法读取（" + path + "）", PTYD: v}}, nil
	}
	out := make([]Terminal, 0, len(f.Terminals))
	for _, t := range f.Terminals {
		cwd := t.CwdNow
		if cwd == "" {
			cwd = t.CWD
		}
		out = append(out, Terminal{ID: t.ID, Title: t.Title, CWD: cwd, PTYD: v})
	}
	return out, nil
}

// LiveCommands is the command line of every terminal that a running ptyd
// lists (its ptyd-v<v>-terminals.json), so a caller can tell which files and
// programs the live terminals were started with. An unreadable list is an
// error: the caller must treat it as "possibly in use".
func LiveCommands(dir string) ([][]string, error) {
	running, err := runningPTYDs(dir)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, v := range running {
		path := filepath.Join(dir, fmt.Sprintf("ptyd-v%d-terminals.json", v))
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var f struct {
			Terminals []struct {
				Command []string `json:"command"`
			} `json:"terminals"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, fmt.Errorf("%s：%w", path, err)
		}
		for _, t := range f.Terminals {
			out = append(out, t.Command)
		}
	}
	return out, nil
}
