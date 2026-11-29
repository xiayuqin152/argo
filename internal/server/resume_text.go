package server

import (
	"fmt"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/redact"
)

// stopCause is why an Agent's turn stopped, for the sentence 「续跑」 types.
type stopCause struct {
	Clock    string // when, in the user's zone (Server.userClock)
	Error    string // the native error that cut the turn off
	PlanLeft int    // plan continuation: the steps not done yet
}

// resumeCauseLen is how much of the error's first line the sentence quotes.
const resumeCauseLen = 60

// resumeText is what every 「续跑」 types instead of a bare 「继续」
// (FT100-04): the manual button, the automatic resume, the self-heal card
// (teamView.ResumeText) and plan continuation. Told only 「继续」, a model cut
// off mid-tool-call took it as 「go on talking」: it summarised again or
// re-ran a command that had already finished.
func resumeText(c stopCause) string {
	when := "上一轮"
	if c.Clock != "" {
		when += "在 " + c.Clock + " "
	}
	if c.PlanLeft > 0 {
		return fmt.Sprintf("%s停下时计划还有 %d 步没做完%s，请接着做计划里剩下的步骤", when, c.PlanLeft, notMyStop)
	}
	if cause := errorCause(c.Error); cause != "" {
		when += "因「" + cause + "」"
	}
	return when + "中断" + notMyStop + "，请从中断处接着做；中断前最后一步若是命令或改文件，先确认它是否已完成"
}

// notMyStop is in every sentence resumeText writes.
const notMyStop = "（不是我让你停的）"

// errorResumeText is the sentence for an error that happened at with text.
func (s *Server) errorResumeText(at time.Time, text string, now time.Time) string {
	return resumeText(stopCause{Clock: s.userClock(at, now), Error: text})
}

// errorCause is the error's first non-empty line without terminal controls
// (it is typed into the PTY: a CR would submit early), credentials masked
// before it is cut: the text goes into the model's context (D79).
func errorCause(text string) string {
	for _, line := range strings.Split(redact.Text(model.Clean(text)), "\n") {
		if line = model.OneLine(line); line != "" {
			return model.Clip(line, resumeCauseLen)
		}
	}
	return ""
}
