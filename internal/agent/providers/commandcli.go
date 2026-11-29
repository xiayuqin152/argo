package providers

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Readable activity for common external CLIs (ssh and extension-registered
// CLIs via cli_rules.json). Only command names and known-safe fields are
// shown; flag values that may carry credentials never are.

var (
	cliWordRE = regexp.MustCompile(`^\+?[a-z][a-z0-9_-]*$`)
	psmRE     = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	hostRE    = regexp.MustCompile(`^[A-Za-z0-9_.:\[\]-]+$`)
	envIDRE   = regexp.MustCompile(`^[0-9]{1,20}$`)
)

// cliPath is the subcommand path of a CLI call: the leading words that are not
// flags, skipping the global flags it knows (valueFlags take the next word).
// The first other flag after the path started ends it, because subcommand
// flags may take values.
func cliPath(rest []string, valueFlags map[string]bool) []string {
	var path []string
	for i := 0; i < len(rest); i++ {
		w := rest[i]
		if !strings.HasPrefix(w, "-") {
			if strings.HasPrefix(w, ">") || strings.HasPrefix(w, "<") || strings.HasPrefix(w, "2>") {
				break
			}
			path = append(path, w)
			continue
		}
		name, _, inline := strings.Cut(w, "=")
		if valueFlags[name] {
			if !inline {
				i++
			}
			continue
		}
		if len(path) > 0 && !globalBools[name] {
			break
		}
	}
	return path
}

// globalBools are boolean global flags that may follow the subcommand.
var globalBools = map[string]bool{"-j": true, "--json": true, "-d": true, "--debug": true, "--nomask": true, "--no-auto-upgrade": true}

// flagValue is the value of --name in words ("--name v" or "--name=v").
func flagValue(words []string, names ...string) string {
	for i, w := range words {
		for _, n := range names {
			if w == n && i+1 < len(words) {
				return words[i+1]
			}
			if v, ok := strings.CutPrefix(w, n+"="); ok {
				return v
			}
		}
	}
	return ""
}

func asksHelp(words []string) bool {
	for _, w := range words {
		if w == "--help" || w == "-h" || w == "help" {
			return true
		}
	}
	return false
}

// safeWord is path[i] when it reads as a subcommand name, else "".
func safeWord(path []string, i int) string {
	if i < len(path) && cliWordRE.MatchString(path[i]) {
		return path[i]
	}
	return ""
}

func dotTarget(verb, target string) string {
	if target == "" {
		return verb
	}
	return verb + " · " + target
}

func containsAny(s string, parts ...string) bool {
	for _, p := range parts {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// sshValueOptions are the ssh options that take an argument.
const sshValueOptions = "BbcDEeFIiJLlmOoPpQRSWw"

// sshText names the host of `ssh [options] [user@]host [command]`; the user
// and every option value (keys, jump hosts, -o settings) stay out.
func sshText(rest []string) string {
	for i := 0; i < len(rest); i++ {
		w := rest[i]
		if strings.HasPrefix(w, "-") {
			if len(w) == 2 && strings.ContainsRune(sshValueOptions, rune(w[1])) {
				i++
			}
			continue
		}
		host := w[strings.LastIndex(w, "@")+1:]
		if !hostRE.MatchString(host) {
			return "远程执行"
		}
		if i+1 < len(rest) {
			return "在 " + host + " 上执行"
		}
		return "登录 " + host
	}
	return ""
}

// cliExternal reports whether a call acts on something outside this machine
// according to extension-registered CLI rules. A dry run is not one.
func cliExternal(words []string) bool {
	if len(words) == 0 {
		return false
	}
	_, external, _ := classifyCLIRule(filepath.Base(words[0]), words[1:])
	return external
}
