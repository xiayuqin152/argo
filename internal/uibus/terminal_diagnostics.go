package uibus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"

	"loom/internal/control"
	"loom/internal/workspace"
)

const terminalDiagnosticsOp = "terminal.diagnostics"
const diagnosticsSource = "page-localStorage+xterm-public-api"

var (
	errDiagnosticsNoPage       = errors.New("no-current-page")
	errDiagnosticsTimeout      = errors.New("page-timeout")
	errDiagnosticsDisconnected = errors.New("page-disconnected")
	errDiagnosticsRejected     = errors.New("page-rejected")
	diagnosticsHost            = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	diagnosticsVersion         = regexp.MustCompile(`^[a-f0-9]{24}$`)
)

// TerminalDiagnostics contains only bounded counters from a single page/pane.
// Null means unknown; no daemon default stands in for a page's saved value.
type TerminalDiagnostics struct {
	SchemaVersion      int     `json:"schemaVersion"`
	Source             string  `json:"source"`
	ID                 string  `json:"id"`
	WS                 string  `json:"ws"`
	HostID             string  `json:"hostID"`
	ModuleVersion      *string `json:"moduleVersion"`
	SavedScrollback    *int64  `json:"savedScrollback"`
	SavedReason        string  `json:"savedReason"`
	SettingsScrollback *int64  `json:"settingsScrollback"`
	Scrollback         *int64  `json:"scrollback"`
	Rows               *int64  `json:"rows"`
	Normal             struct {
		BaseY  *int64 `json:"baseY"`
		Length *int64 `json:"length"`
	} `json:"normal"`
	ActiveBuffer      *string               `json:"activeBuffer"`
	Opened            bool                  `json:"opened"`
	Released          bool                  `json:"released"`
	UnavailableReason string                `json:"unavailableReason"`
	Status            string                `json:"status"`
	Reason            string                `json:"reason"`
	ObservedAt        *time.Time            `json:"observedAt"`
	SwitchTiming      *TerminalSwitchTiming `json:"switchTiming"`
}

// Page-local event marks, independent of the control socket's round-trip time.
// nextFrameMs is an animation-frame callback, not a pixel presentation receipt.
type TerminalSwitchTiming struct {
	Source         string   `json:"source"`
	HostID         string   `json:"hostID"`
	WS             string   `json:"ws"`
	ID             string   `json:"id"`
	Sequence       int64    `json:"sequence"`
	RequestedAt    *float64 `json:"requestedAt"`
	Status         string   `json:"status"`
	Reason         string   `json:"reason"`
	RevealMs       *float64 `json:"revealMs"`
	OutputFlushMs  *float64 `json:"outputFlushMs"`
	OutputParsedMs *float64 `json:"outputParsedMs"`
	GridMs         *float64 `json:"gridMs"`
	NextFrameMs    *float64 `json:"nextFrameMs"`
}

func unknownDiagnostics(id, ws, reason string) TerminalDiagnostics {
	return TerminalDiagnostics{SchemaVersion: 1, Source: diagnosticsSource, ID: id, WS: ws, Status: "unknown", Reason: reason}
}

func (b *Bus) terminalDiagnostics(ctx context.Context, req control.Request) (any, error) {
	var p struct {
		ID string `json:"id"`
	}
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	if p.ID == "" || len(p.ID) > maxKey {
		return nil, usage("需要有效终端 ID")
	}
	// ControlGate proves caller process claims. Here both claims must agree,
	// and the target must belong to that same local host/workspace.
	ws, err := b.callerWorkspace(req)
	if err != nil {
		return nil, err
	}
	if ws == "" || !b.hasTerminalWS() {
		return nil, failed("拒绝访问：诊断需要调用方工作区")
	}
	if req.Terminal != "" {
		own, err := b.terminalWS(req.Terminal, ws)
		if err != nil || own != ws {
			return nil, failed("拒绝访问：调用方工作区不一致")
		}
	}
	target, err := b.terminalWS(p.ID, ws)
	if err != nil || target != ws {
		return nil, failed("拒绝访问：终端不存在或不在调用方工作区")
	}
	exists, err := b.store.ExistsReadOnly(ws)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, workspace.ErrNotFound
	}
	res, err := b.send(ctx, Event{Op: terminalDiagnosticsOp, WS: ws, TargetTerminal: p.ID}, req)
	if err != nil {
		reason := "page-unavailable"
		switch {
		case errors.Is(err, errDiagnosticsNoPage), errors.Is(err, errDiagnosticsTimeout), errors.Is(err, errDiagnosticsDisconnected), errors.Is(err, errDiagnosticsRejected):
			reason = err.Error()
		case errors.Is(err, context.DeadlineExceeded):
			reason = "page-timeout"
		case errors.Is(err, context.Canceled):
			reason = "request-cancelled"
		}
		return unknownDiagnostics(p.ID, ws, reason), nil
	}
	var out TerminalDiagnostics
	// Never forward arbitrary ack JSON or page error text to the caller.
	decoder := json.NewDecoder(bytes.NewReader(res.Page))
	decoder.DisallowUnknownFields()
	if len(res.Page) > 4096 || decoder.Decode(&out) != nil || decoder.Decode(new(any)) != io.EOF || !validTerminalDiagnostics(out, p.ID, ws) {
		return unknownDiagnostics(p.ID, ws, "invalid-page-report"), nil
	}
	now := b.now().UTC()
	out.ObservedAt = &now
	out.Status, out.Reason = "known", ""
	if out.SavedReason != "" || out.UnavailableReason != "" || out.SettingsScrollback == nil {
		out.Status, out.Reason = "unknown", "page-values-unavailable"
	}
	return out, nil
}

func validTerminalDiagnostics(d TerminalDiagnostics, id, ws string) bool {
	if d.SchemaVersion != 1 || d.Source != diagnosticsSource || d.ID != id || d.WS != ws || !diagnosticsHost.MatchString(d.HostID) || d.ModuleVersion != nil && !diagnosticsVersion.MatchString(*d.ModuleVersion) {
		return false
	}
	if !validSwitchTiming(d.SwitchTiming, d.HostID, ws, id) {
		return false
	}
	for _, n := range []*int64{d.SavedScrollback, d.SettingsScrollback, d.Scrollback, d.Rows, d.Normal.BaseY, d.Normal.Length} {
		if n != nil && (*n < 0 || *n > 9007199254740991) {
			return false
		}
	}
	switch d.SavedReason {
	case "":
		if d.SavedScrollback == nil {
			return false
		}
	case "not-saved", "storage-unavailable", "settings-too-large", "invalid-settings":
		if d.SavedScrollback != nil {
			return false
		}
	default:
		return false
	}
	if d.ActiveBuffer != nil && *d.ActiveBuffer != "normal" && *d.ActiveBuffer != "alternate" {
		return false
	}
	switch d.UnavailableReason {
	case "":
		return !d.Released && d.Scrollback != nil && d.Rows != nil && d.Normal.BaseY != nil && d.Normal.Length != nil && d.ActiveBuffer != nil
	case "pane-not-present", "released", "not-initialized", "not-opened", "public-values-unavailable":
		return true
	default:
		return false
	}
}

func validSwitchTiming(s *TerminalSwitchTiming, host, ws, id string) bool {
	if s == nil { // An older page, or no recorded switch: explicitly unknown.
		return true
	}
	if s.Source != "page-terminal-switch" || s.HostID != host || s.WS != ws || s.ID != id || s.Sequence < 1 || s.Sequence > 9007199254740991 || s.RequestedAt == nil || !(*s.RequestedAt >= 0 && *s.RequestedAt <= 9007199254740991) {
		return false
	}
	last, missing := 0.0, false
	for _, n := range []*float64{s.RevealMs, s.OutputFlushMs, s.OutputParsedMs, s.GridMs, s.NextFrameMs} {
		if n == nil {
			missing = true
			continue
		}
		if missing || !(*n >= last && *n <= 9007199254740991) {
			return false
		}
		last = *n
	}
	switch s.Status {
	case "complete":
		return !missing && s.Reason == ""
	case "pending":
		return s.NextFrameMs == nil && s.Reason == ""
	case "partial":
		if s.Reason == "same-grid-no-fence" {
			return s.OutputParsedMs == nil && s.GridMs == nil && s.NextFrameMs == nil
		}
		return s.NextFrameMs == nil && (s.Reason == "not-visible" || s.Reason == "non-xterm-surface")
	default:
		return false
	}
}
