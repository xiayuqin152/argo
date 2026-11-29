package server

import (
	"strings"
	"testing"
)

// FT100-04: 「续跑」 says when and why the turn stopped instead of a bare
// 「继续」. The cause is the error's first line, credentials masked before it
// is cut to 60 characters, so a cut cannot leave half a token readable,
// and without the terminal controls that would act in the PTY.
func TestResumeTextSaysWhenAndWhy(t *testing.T) {
	const tail = "（不是我让你停的），请从中断处接着做；中断前最后一步若是命令或改文件，先确认它是否已完成"
	long := strings.Repeat("长", 45) + " sk-ABCDEFGHIJKLMNOPQRSTUV 之后"
	for _, c := range []struct {
		name string
		in   stopCause
		want string
	}{
		{"error", stopCause{Clock: "17:05", Error: "API Error: 503 no eligible upstream account\n\nRequest ID: req_1"},
			"上一轮在 17:05 因「API Error: 503 no eligible upstream account」中断" + tail},
		{"masked before the cut", stopCause{Clock: "01-02 09:00", Error: "\n  " + long},
			"上一轮在 01-02 09:00 因「" + strings.Repeat("长", 45) + " *** 之后」中断" + tail},
		{"cut at 60 characters", stopCause{Error: strings.Repeat("错", 70)},
			"上一轮因「" + strings.Repeat("错", 59) + "…」中断" + tail},
		{"terminal controls", stopCause{Error: "API Error:\x1b[31m 529\r overloaded\tnow"}, "上一轮因「API Error: 529 overloaded now」中断" + tail},
		{"a token split by a control", stopCause{Error: "key sk-ABCDEFGH\x1b[0mIJKLMNOPQRSTUV"}, "上一轮因「key ***」中断" + tail},
		{"no text", stopCause{Clock: "17:05"}, "上一轮在 17:05 中断" + tail},
		{"plan", stopCause{Clock: "12:00", PlanLeft: 2}, "上一轮在 12:00 停下时计划还有 2 步没做完（不是我让你停的），请接着做计划里剩下的步骤"},
	} {
		if got := resumeText(c.in); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}
