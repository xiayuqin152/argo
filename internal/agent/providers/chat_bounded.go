package providers

import "strings"

// ChatUserTextWanted exposes the native user-text admission rule for bounded
// block indexing, without cleaning/clipping a body that isn't on the page.
// The ordinary ChatRecord projection remains unchanged.
func ChatUserTextWanted(text string) bool {
	return text != "" && !isHarnessInjectedUserText(text) && !strings.HasPrefix(strings.TrimSpace(text), "# AGENTS.md")
}

// ChatClaudeImageWanted reports whether a Claude user/queued image block holds
// a validated base64 raster payload that ChatRecord projects as a ChatItem.
func ChatClaudeImageWanted(block map[string]any) bool {
	_, ok := claudeBase64ChatImage(obj(block), 0)
	return ok
}
