package model

import (
	"strings"
	"time"
)

// AutoInput is one prompt Argo typed into a run's CLI on its own (FT50-01):
// an automatic 「继续」 after an upstream error (error_resume) or while the
// run's plan still had pending steps (plan_continue). The run's state
// directory keeps the latest ones (store.AutoInputsFile), so the user turn the
// CLI records for it is not shown as something the user said.
type AutoInput struct {
	At     time.Time `json:"at"`
	Text   string    `json:"text"`
	Reason string    `json:"reason"`
	// Error is the native error that was continued past (error_resume only).
	Error string `json:"error,omitempty"`
}

const (
	AutoErrorResume  = "error_resume"
	AutoPlanContinue = "plan_continue"
)

// AutoInputWindow is how long after an automatic write the CLI's record of it
// may be stamped. autoInputSkew tolerates transcripts that stamp in whole
// milliseconds or seconds, which can fall just before the recorded write.
const (
	AutoInputWindow = 5 * time.Second
	autoInputSkew   = time.Second
)

// MarkAutoTurns sets Auto on the user turns Argo typed: the same text, stamped
// within AutoInputWindow after one automatic write. Each write marks at most
// one turn (the earliest that fits) and each turn at most one write, so a
// 「继续」 the user typed themselves outside the window stays theirs. turns is
// not modified; a marked result is a copy.
func MarkAutoTurns(turns []Entry, inputs []AutoInput) []Entry {
	if len(turns) == 0 || len(inputs) == 0 {
		return turns
	}
	// The record keeps the run's whole history; writes older than every turn
	// still held cannot match and cost one comparison each.
	var earliest time.Time
	for _, t := range turns {
		if !t.Time.IsZero() && (earliest.IsZero() || t.Time.Before(earliest)) {
			earliest = t.Time
		}
	}
	var out []Entry
	for i := range inputs {
		in := &inputs[i]
		if in.At.Add(AutoInputWindow).Before(earliest) {
			continue
		}
		text := strings.TrimSpace(in.Text)
		for j := range turns {
			t := turns[j]
			if out != nil {
				t = out[j]
			}
			if t.Auto != nil || t.Time.IsZero() || strings.TrimSpace(t.Text) != text {
				continue
			}
			if t.Time.Before(in.At.Add(-autoInputSkew)) || t.Time.After(in.At.Add(AutoInputWindow)) {
				continue
			}
			if out == nil {
				out = append([]Entry(nil), turns...)
			}
			out[j].Auto = in
			break
		}
	}
	if out == nil {
		return turns
	}
	return out
}
