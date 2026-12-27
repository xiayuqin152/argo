package providers

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Match the command being executed after unwrapping shell wrappers.
// Mentions inside echo, grep and commit messages do not count as checks.
var checkTool = regexp.MustCompile(`^(?:go (?:build|test|vet|run)|gcc|g\+\+|clang(?:\+\+)?|cc|c\+\+|golangci-lint|pytest|python[\d.]* -m pytest|eslint|make|ninja|cmake --build|ctest|(?:npm|pnpm|yarn|bun) (?:run )?(?:build|test|lint|check))(?: |$)`)

// CheckLabel is a short name for the first check a command line runs ("go
// test", "make lint", "npm run lint", "pytest"), or "" when it runs none.
func CheckLabel(line string) string {
	if words := shellWords(strings.TrimSpace(line)); len(words) == 3 && (words[1] == "-c" || words[1] == "-lc") {
		switch filepath.Base(words[0]) {
		case "sh", "bash", "zsh":
			return CheckLabel(words[2])
		}
	}
	units, _ := shellList(line)
	for _, unit := range units {
		for _, element := range pipeElements(strings.TrimSuffix(strings.TrimSpace(unit), "&")) {
			core := commandCore(element)
			words := strings.Fields(core)
			if len(words) == 0 {
				continue
			}
			words[0] = filepath.Base(words[0])
			m := checkTool.FindString(strings.Join(words, " "))
			if m == "" {
				continue
			}
			label := strings.TrimSpace(m)
			switch {
			case strings.HasSuffix(label, "pytest"):
				return "pytest"
			case label == "make":
				for _, w := range words[1:] {
					if !strings.HasPrefix(w, "-") && !assignment.MatchString(w) {
						return "make " + w
					}
				}
			}
			return label
		}
	}
	return ""
}
