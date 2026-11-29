package providers

import "strings"

// ChatUserTextWanted exposes the native user-text admission rule for bounded
// block indexing, without cleaning/clipping a body that isn't on the page.
// The ordinary ChatRecord projection remains unchanged.
func ChatUserTextWanted(text string) bool {
	return text != "" && !isHarnessInjectedUserText(text) && !strings.HasPrefix(strings.TrimSpace(text), "# AGENTS.md")
}
