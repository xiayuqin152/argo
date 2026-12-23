package providers

// CompactionScanner counts how often a native transcript was compacted.
// Like UsageScanner it reuses jsonlFile, so a growing transcript is read by
// file offset: the first call may scan from the start, later calls only read
// appended records. The first scan of a huge transcript is bounded by both a
// byte and a wall-time budget per call; when either is reached the count is
// reported unknown (with progress) and the next poll continues, instead of
// blocking a terminal listing on a multi-hundred-MB file.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	// compactScanMaxBytes bounds how far the first scan reaches in one go.
	// Ordinary sessions are tens of MB; a larger file is counted only while
	// it stays within budget, then reported unknown rather than blocking.
	compactScanMaxBytes int64 = 64 << 20
	// compactScanDeadline bounds the wall time of one bounded scan.
	compactScanDeadline = 2 * time.Second
)

// CompactionCount is one transcript's compaction verdict.
type CompactionCount struct {
	// Count is the number of compaction records seen; valid only when Known.
	Count int
	// Known is false when a budget stopped the scan before EOF, so the count
	// cannot be proven and the client shows a dash with the reason attached.
	Known bool
	// Offset is the byte position after the last complete record read.
	Offset int64
}

// CompactionScanner reads one transcript incrementally for compaction records.
type CompactionScanner struct {
	mu           sync.Mutex // serialises the offset-bearing file read across polls
	engine       string
	file         jsonlFile
	count        int
	usage        manualUsagePatch
	contextStart int64
	balanceStart int64
	maxBytes     int64
	deadline     time.Duration
}

// NewCompactionScanner starts at offset (0 for a transcript not scanned yet)
// with the default first-scan budgets.
func NewCompactionScanner(engine, path string, offset int64) *CompactionScanner {
	return newCompactionScannerWith(engine, path, offset, compactScanMaxBytes, compactScanDeadline)
}

// newCompactionScannerWith injects the budgets; tests use it to force the
// bounded path without mutating process-wide defaults.
func newCompactionScannerWith(engine, path string, offset, maxBytes int64, deadline time.Duration) *CompactionScanner {
	s := &CompactionScanner{engine: engine, maxBytes: maxBytes, deadline: deadline}
	s.reset(path, offset)
	return s
}

func (s *CompactionScanner) reset(path string, offset int64) {
	s.file = newMeterFile(s.engine, path, offset)
	if offset == 0 {
		s.file.maxOffset, s.file.deadline = s.maxBytes, s.deadline
	}
	s.count, s.contextStart, s.balanceStart, s.usage = 0, 0, 0, manualUsagePatch{}
}

// Read applies the records appended since the previous call. Until the scanner
// has once reached EOF, every read is bounded by the byte and wall-time
// budgets: an over-large transcript is counted piece by piece across polls and
// stays unknown in the meantime. After EOF, only appended records are read.
func (s *CompactionScanner) Read() (CompactionCount, error) {
	meta, err := s.readMetadata()
	return meta.CompactionCount, err
}

// The same pass sees every Codex setting and token_count, even when many
// images separate them. Keep their original offsets for the tail budget.
func (s *CompactionScanner) readMetadata() (manualMetadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.file.readRecords(func(line []byte) bool {
		if s.engine == "codex" {
			return codexMetadataRelevant(line)
		}
		return claudeCompactionRelevant(line)
	}, func(line []byte) error {
		switch s.engine {
		case "codex":
			if bytes.Contains(line, []byte("ContextCompaction")) && isCodexCompaction(line, s.usage.startOrdinal) {
				s.count++
				return nil
			}
			before := s.usage.balances.total.Gross
			if s.usage.readCodex(&s.file, line, s.file.recordStart == 0) {
				s.contextStart = s.file.recordStart
			}
			if before != s.usage.balances.total.Gross {
				s.balanceStart = s.file.recordStart
			}
			return s.usage.balances.err
		case "claude":
			if isClaudeCompaction(line) {
				s.count++
			}
		}
		return nil
	})
	switch {
	case errors.Is(err, errScanLimit) || errors.Is(err, errScanDeadline):
		err = nil
	case errors.Is(err, errTruncated):
		s.reset(s.file.path, 0)
		return manualMetadata{}, err
	}
	if l := s.usage.balances.ledger; l != nil {
		l.compact()
	}
	meta := manualMetadata{patch: s.usage}
	meta.Count = s.count
	meta.finishRead(&s.file)
	p := &meta.patch
	p.balances.ledger = nil // The mutable history belongs to this scanner.
	// Responses advance accounting without reviving old context.
	p.contextBytes = meta.Offset - max(s.contextStart, s.balanceStart)
	if p.contextBytes > manualWideTailBytes {
		p.balances = codexSpend{}
	}
	if p.hasContext && meta.Offset-s.contextStart > manualWideTailBytes {
		p.hasContext, p.hasWindow = false, false
		if !p.hasModel {
			p.model = ""
		}
	}
	return meta, err
}

// In native field order, skip commands and images without searching their
// bodies. If type follows the payload, keep the prefix for a full recheck.
func codexMetadataRelevant(line []byte) bool {
	kind, payload, item := codexLeadingTypes(line)
	switch string(kind) {
	case "turn_context", "session_meta", "token_usage_record":
		return true
	case "event_msg":
		if len(payload) > 0 {
			return string(payload) == "thread_settings_applied" || string(payload) == "token_count" ||
				string(payload) == "item_completed" && (len(item) == 0 || string(item) == "ContextCompaction")
		}
	case "":
	default:
		return false
	}
	return len(line) == 0 || line[len(line)-1] != '\n' || manualCodexUsageRelevant(line) || bytes.Contains(line, []byte("ContextCompaction"))
}

func claudeCompactionRelevant(line []byte) bool {
	if len(line) == 0 || line[len(line)-1] != '\n' {
		kind, _, _ := claudeLeadingMeta(line)
		return len(kind) == 0 || string(kind) == "system"
	}
	return bytes.Contains(line, []byte("compact_boundary"))
}

// codexRecordKinds decodes the same levels as codexLeadingTypes when
// record fields appear in a different order.
type codexRecordKinds struct {
	Type    string  `json:"type"`
	Ordinal float64 `json:"ordinal"`
	Payload struct {
		Type string `json:"type"`
		Item struct {
			Type string `json:"type"`
		} `json:"item"`
	} `json:"payload"`
}

// isCodexCompaction recognises event_msg/item_completed whose item is a
// ContextCompaction, the same record codexCollector.apply counts.
func isCodexCompaction(line []byte, start codexHistoryStart) bool {
	var r codexRecordKinds
	if json.Unmarshal(line, &r) != nil || start.inherited(r.Ordinal) {
		return false
	}
	return r.Type == "event_msg" && r.Payload.Type == "item_completed" && r.Payload.Item.Type == "ContextCompaction"
}

// claudeCompactionLine is the system record Claude Code writes on /compact.
type claudeCompactionLine struct {
	Type            string `json:"type"`
	Subtype         string `json:"subtype"`
	IsSidechain     bool   `json:"isSidechain"`
	ParentToolUseID string `json:"parent_tool_use_id"`
}

// isClaudeCompaction recognises the system/compact_boundary record that
// claude.go's parser increments Usage.Compactions for.
func isClaudeCompaction(line []byte) bool {
	var r claudeCompactionLine
	if json.Unmarshal(line, &r) != nil {
		return false
	}
	return r.Type == "system" && r.Subtype == "compact_boundary" && !r.IsSidechain && r.ParentToolUseID == ""
}

// compactionPendingNote is what the usage popover says while the count is not
// known yet, in the user's words: the transcript is read in pieces, or was
// replaced and is read again. offset and size are in bytes.
func compactionPendingNote(offset, size int64, restarted bool) string {
	if restarted {
		return "会话记录刚被替换，正在重新统计压缩次数"
	}
	if size <= 0 {
		return "正在统计压缩次数"
	}
	return fmt.Sprintf("会话记录较大，正在分段统计压缩次数（已读 %d%%）", min(99, offset*100/size))
}
