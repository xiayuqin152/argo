package providers

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"

	"loom/internal/agent/model"
)

// localCommandTail is how much of the transcript's end is read for a slash
// command's output: the command was just typed, so its record is last.
const localCommandTail = 256 << 10

// ClaudeLocalCommandAfter is the output Claude Code recorded for a slash
// command that finished after since ("" and false while none has): a user
// record whose content is <local-command-stdout>…</local-command-stdout>.
// Measured on 2.1.289 (FT100-05): `/model <id>` writes it, with a
// local-command-caveat record, only once it has checked the model with one
// API call — "Set model to `Sonnet 5.5` and saved as your default…" or why
// it could not. Text typed before that is lost or joins the model name.
func ClaudeLocalCommandAfter(m model.Manifest, since time.Time) (string, bool) {
	binding := BindExplicit(m)
	path := binding.Transcript
	if path == "" && binding.SessionID != "" {
		path = ClaudeTranscriptPath(claudeHome(m), m.CWD, binding.SessionID)
	}
	f, err := os.Open(path)
	if path == "" || err != nil {
		return "", false
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > localCommandTail {
		f.Seek(info.Size()-localCommandTail, io.SeekStart)
	}
	var out string
	found := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte("<local-command-stdout>")) {
			continue
		}
		var rec struct {
			Type      string    `json:"type"`
			Subtype   string    `json:"subtype"`
			Timestamp time.Time `json:"timestamp"`
			Content   any       `json:"content"`
			Message   struct {
				Content any `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) != nil || !rec.Timestamp.After(since) {
			continue
		}
		var text string
		switch {
		case rec.Type == "user":
			text, _ = rec.Message.Content.(string)
		case rec.Type == "system" && rec.Subtype == "local_command":
			text, _ = rec.Content.(string)
		default:
			continue
		}
		if rest, ok := strings.CutPrefix(strings.TrimSpace(text), "<local-command-stdout>"); ok {
			if body, _, ok := strings.Cut(rest, "</local-command-stdout>"); ok {
				out, found = strings.TrimSpace(model.Clean(body)), true
			}
		}
	}
	return out, found
}
