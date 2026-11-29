package providers

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"loom/internal/binname"
)

// commandWait is how long a shell command says it takes (EX1-02). Sleep is
// the sleep it starts with, so a card can count it down; Declared is all the
// time its top-level parts declare: sleeps and the limits set by
// `timeout N`, `loomd task wait --timeout N` or `fake-task wait -t N`.
// Both are 0 when the command declares nothing.
type commandWait struct {
	Sleep, Declared time.Duration
}

// waitOf reads the first line of a command, like describeCommand. A loop
// ends the reading: it runs as long as it polls.
func waitOf(command string) commandWait {
	line, _, _ := strings.Cut(strings.TrimSpace(joinContinued(command)), "\n")
	var w commandWait
	first := true
	for _, segment := range splitCommands(line) {
		words, limit := unwrapCommand(shellWords(segment))
		if len(words) == 0 || setupCommands[words[0]] {
			continue
		}
		if loopWords[words[0]] {
			break
		}
		d := limit
		var sleep time.Duration
		switch name := filepath.Base(words[0]); {
		case name == "sleep":
			sleep = sleepFor(words[1:])
			if limit > 0 {
				sleep = min(sleep, limit)
			}
			d = sleep
		case name == "bash" || name == "sh" || name == "zsh":
			if script := shellScript(words[1:]); script != "" {
				inner := waitOf(script)
				sleep, d = inner.Sleep, minDeclared(limit, inner.Declared)
			}
		default:
			if wait, ok := taskWaitOf(words); ok {
				d = minDeclared(limit, wait.timeout)
			} else if extWait := cliRuleDeclaredWait(name, words[1:]); extWait > 0 {
				d = minDeclared(limit, extWait)
			}
		}
		if first {
			w.Sleep = sleep
		}
		w.Declared += d
		first = false
	}
	return w
}

// joinContinued joins lines a trailing backslash continues.
func joinContinued(command string) string {
	return strings.ReplaceAll(command, "\\\n", " ")
}

// minDeclared is the earlier of two limits, 0 meaning none.
func minDeclared(a, b time.Duration) time.Duration {
	if a == 0 || b > 0 && b < a {
		return b
	}
	return a
}

// setupCommands do no real work: describeCommand and waitOf skip them.
var setupCommands = map[string]bool{"cd": true, "pushd": true, "popd": true, "export": true, "source": true, ".": true, "set": true, "unset": true, "true": true, ":": true, "echo": true, "printf": true, "mkdir": true, "alias": true, "ulimit": true, "umask": true, "trap": true, "shopt": true}

// loopWords start a shell loop.
var loopWords = map[string]bool{"while": true, "until": true, "for": true}

// unwrapCommand drops env assignments and wrappers (sudo, nohup, env,
// timeout …) from a segment's words; limit is what `timeout` allows.
func unwrapCommand(words []string) (rest []string, limit time.Duration) {
	for len(words) > 0 && strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "=") {
		words = words[1:] // FOO=bar cmd
	}
	for len(words) > 0 {
		switch words[0] {
		case "sudo", "time", "nohup", "exec", "command", "env":
			words = words[1:]
			continue
		case "flock":
			// flock [-n|-x|-w S …] FILE cmd…; `flock 9` alone locks a fd.
			i := 1
			for i < len(words) && strings.HasPrefix(words[i], "-") {
				if words[i] == "-w" || words[i] == "--wait" || words[i] == "--timeout" || words[i] == "-E" || words[i] == "--conflict-exit-code" {
					i++
				}
				i++
			}
			if i+1 < len(words) {
				words = words[i+1:]
				continue
			}
		case "timeout":
			// timeout [-k D] [-s SIG] [--foreground …] DURATION cmd
			i := 1
			for i < len(words) && strings.HasPrefix(words[i], "-") {
				if words[i] == "-k" || words[i] == "-s" || words[i] == "--kill-after" || words[i] == "--signal" {
					i++
				}
				i++
			}
			if i < len(words) {
				if d, ok := shellDuration(words[i]); ok {
					limit = minDeclared(limit, d)
				}
				words = words[i+1:]
				continue
			}
		}
		break
	}
	return words, limit
}

// shellScript is the script of `bash -c 'script'` (or -lc, -ec …), or "".
func shellScript(rest []string) string {
	for i, w := range rest {
		if strings.HasPrefix(w, "-") && strings.HasSuffix(w, "c") && i+1 < len(rest) {
			return rest[i+1]
		}
	}
	return ""
}

// sleepFor is how long `sleep ARGS` sleeps: GNU sleep adds its arguments.
func sleepFor(args []string) time.Duration {
	var total time.Duration
	for _, a := range args {
		d, ok := shellDuration(a)
		if !ok {
			return 0 // `sleep infinity`, a variable: unknown
		}
		total += d
	}
	return total
}

var shellDurationRE = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?|\.[0-9]+)([smhd]?)$`)

// shellDuration reads a GNU sleep/timeout duration: "30", "1.5m", "2h".
func shellDuration(s string) (time.Duration, bool) {
	m := shellDurationRE.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, false
	}
	unit := map[string]time.Duration{"": time.Second, "s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
	return time.Duration(n * float64(unit)), true
}

// flagDuration reads a --timeout value: seconds or a Go duration ("10m30s").
func flagDuration(s string) time.Duration {
	if d, ok := shellDuration(s); ok {
		return d
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return 0
}

// taskWait is a command that waits for background workers:
// `fake-task wait ID [-t S]` (any *-task CLI), `loomd task wait ID…
// [--timeout D] [--any]` and `agentdesk task wait ID [--timeout D]`.
type taskWait struct {
	ids     []string
	any     bool
	timeout time.Duration // 0: waits until they end
}

func taskWaitOf(words []string) (taskWait, bool) {
	name := filepath.Base(words[0])
	var rest []string
	switch {
	case strings.HasSuffix(name, "-task") && len(words) > 1 && words[1] == "wait":
		rest = words[2:]
	case (binname.Is(name) || name == "agentdesk") && len(words) > 2 && words[1] == "task" && words[2] == "wait":
		rest = words[3:]
	default:
		return taskWait{}, false
	}
	var w taskWait
	for i := 0; i < len(rest); i++ {
		word := rest[i]
		flag, value, inline := strings.Cut(strings.TrimLeft(word, "-"), "=")
		switch {
		case !strings.HasPrefix(word, "-"):
			if strings.HasPrefix(word, ">") || strings.HasPrefix(word, "<") || strings.HasPrefix(word, "2>") || strings.HasPrefix(word, "&>") {
				if word == ">" || word == ">>" || word == "<" || word == "2>" || word == "&>" {
					i++ // the redirect's target
				}
				continue
			}
			if !strings.HasPrefix(word, "$") { // a loop variable names nobody
				w.ids = append(w.ids, word)
			}
		case flag == "t" || flag == "timeout":
			if !inline && i+1 < len(rest) {
				i++
				value = rest[i]
			}
			w.timeout = flagDuration(value)
		case flag == "any":
			w.any = true
		}
	}
	return w, true
}

// text is what the card says the command waits for.
func (w taskWait) text() string {
	switch {
	case len(w.ids) == 0:
		return "等 worker"
	case w.any && len(w.ids) > 1:
		return fmt.Sprintf("等任一 worker（%d 个）", len(w.ids))
	}
	return "等 worker " + countMore(w.ids[0], len(w.ids))
}

// waitActivity tells an activity that waits or polls: 「等待 5 分」,
// 「等 worker …」, 「轮询等待」, 「等测试环境」.
func waitActivity(text string) bool {
	return strings.HasPrefix(text, "等") || strings.HasPrefix(text, "轮询等待")
}

// spanText renders a duration in Chinese, as the page's elapsed() does:
// 45 秒, 3 分 20 秒, 1 小时 5 分.
func spanText(d time.Duration) string {
	s := int((d + time.Second/2) / time.Second)
	switch {
	case s < 60:
		return fmt.Sprintf("%d 秒", s)
	case s < 3600:
		if s%60 != 0 {
			return fmt.Sprintf("%d 分 %d 秒", s/60, s%60)
		}
		return fmt.Sprintf("%d 分", s/60)
	}
	if m := s % 3600 / 60; m != 0 {
		return fmt.Sprintf("%d 小时 %d 分", s/3600, m)
	}
	return fmt.Sprintf("%d 小时", s/3600)
}
