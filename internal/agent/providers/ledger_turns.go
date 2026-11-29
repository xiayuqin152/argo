package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// LoadUserTurns reads the run's whole main transcript for the ledger, without
// loading members, tasks, hooks or telemetry. It uses the native collectors'
// user classification, fork cuts and text handling, but retains every turn:
// an Agent's bounded display window cannot stand in for the user's history.
// It does not sync the ledger; a failed read leaves the caller's ledger alone.
func LoadUserTurns(m model.Manifest) ([]model.Entry, error) {
	if m.Demo {
		return nil, nil
	}
	var turns []model.Entry
	index := map[string]int{}
	take := func(a *model.Agent) {
		for _, turn := range a.UserTurns {
			if i, seen := index[turn.NativeID]; seen {
				// Reuse the native-id merge (notably Claude multi-image replay)
				// on one entry, so the display window never truncates history.
				model.AddUserTurn(turns[i:i+1], turn)
			} else {
				index[turn.NativeID] = len(turns)
				turns = append(turns, turn)
			}
		}
		a.UserTurns = nil
	}
	after := time.Time{}
	if m.ForkSourceID != "" {
		after = m.Created
	}
	b := BindExplicit(m)
	switch m.Profile.Engine {
	case "codex":
		if b.Transcript == "" {
			var err error
			b, err = discoverCodexProcess(m)
			if err != nil {
				return nil, err
			}
		} else {
			b, _ = rebindCodexProcess(m, b)
		}
		if b.Transcript == "" {
			break // the CLI has not opened its first transcript yet
		}
		if b.SessionID == "" {
			b.SessionID = codexMetaID(b.Transcript)
		}
		if b.SessionID == "" {
			return nil, fmt.Errorf("Codex 记录尚未写入会话头")
		}
		f, err := newCodexFile(b.Transcript, b.SessionID)
		if err != nil {
			return nil, err
		}
		c := newCodexRun(m, model.Agent{}, b)
		err = readUserRecords(&f.jsonl, "codex", func(o object) {
			c.apply(f, b.SessionID, o)
			take(c.agents[b.SessionID])
		})
		if err != nil {
			return nil, err
		}
	case "claude":
		path := claudeTranscript(m, b)
		if path == "" {
			break
		}
		f := newClaudeFile(path)
		a := model.Agent{ID: b.SessionID}
		var scopeErr error
		err := readUserRecords(&f.jsonl, "claude", func(o object) {
			stamp := claudeRecordTime(o)
			if !after.IsZero() && (stamp.IsZero() || stamp.Before(after)) {
				return
			}
			if o["isSidechain"] == true {
				return
			}
			if id := str(o["sessionId"]); id != "" && id != b.SessionID {
				scopeErr = fmt.Errorf("记录所属会话与该 run 不符")
				return
			}
			f.addUserTurnRecord(&a, o, stamp)
			take(&a)
		})
		if scopeErr != nil {
			return nil, scopeErr
		}
		if err != nil {
			// Claude publishes a session binding before its first transcript.
			// Only a missing bound file at open is waiting, as in loadClaude;
			// read/parse errors and the auto-input record still fail normally.
			var openErr *os.PathError
			if b.SessionID == "" || !errors.As(err, &openErr) || openErr.Op != "open" || openErr.Path != path || !os.IsNotExist(openErr) {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("无法读取 %q 的用户轮次", m.Profile.Engine)
	}
	// Like Loader.load, read this after the transcript: an automatic write
	// recorded while scanning may already have a native user record in it.
	inputs, err := store.ReadAutoInputs(m.ID)
	if err != nil {
		return nil, fmt.Errorf("需求台账暂停同步：Argo 自动续跑记录读取失败：%w", err)
	}
	return userOwnTurns(model.MarkAutoTurns(turns, inputs)), nil
}

// readUserRecords uses the existing complete-line reader and type prefilter.
// A small decoded envelope decides the role, including unusual field orders;
// only actual user records are fully decoded and handed to the native parser.
// No text search or prefix guess can discard a user message.
func readUserRecords(f *jsonlFile, engine string, take func(object)) error {
	keep := func(prefix []byte) bool {
		if engine == "claude" {
			t := append(leadingTypes(prefix, claudeAttachmentDescend), "")
			return t[0] == "" || t[0] == "user" || t[0] == "attachment" && (t[1] == "" || t[1] == "queued_command")
		}
		t := append(leadingTypes(prefix, codexDescend), "")
		return t[0] == "" || t[0] == "response_item" && (t[1] == "" || t[1] == "message" || t[1] == "agent_message")
	}
	return f.readRecords(keep, func(line []byte) error {
		var head struct {
			Type       string
			Attachment struct{ Type string }
			Payload    struct{ Type, Role string }
		}
		if err := json.Unmarshal(line, &head); err != nil {
			return err
		}
		if engine == "claude" && (head.Type != "user" && (head.Type != "attachment" || head.Attachment.Type != "queued_command")) || engine == "codex" &&
			(head.Type != "response_item" || head.Payload.Role != "user" || head.Payload.Type != "message" && head.Payload.Type != "agent_message") {
			return nil
		}
		var o object
		if err := json.Unmarshal(line, &o); err != nil {
			return err
		}
		if len(line) > maxRecord && f.acceptLarge != nil && !f.acceptLarge(o) {
			f.oversized++
			return nil
		}
		take(o)
		return nil
	})
}
