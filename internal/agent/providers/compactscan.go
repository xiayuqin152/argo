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
	"os"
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
	mu       sync.Mutex // serialises the offset-bearing file read across polls
	engine   string
	file     jsonlFile
	count    int
	maxBytes int64
	deadline time.Duration
	// reachedEOF is set once a read consumed the whole file. Until then every
	// read is budget-bounded; afterwards a read covers only the small tail
	// appended since the last poll.
	reachedEOF bool
	// limited is true while a budget has stopped a read before EOF, so the
	// current count cannot be presented as the whole session's.
	limited bool
}

// NewCompactionScanner starts at offset (0 for a transcript not scanned yet)
// with the default first-scan budgets.
func NewCompactionScanner(engine, path string, offset int64) *CompactionScanner {
	return newCompactionScannerWith(engine, path, offset, compactScanMaxBytes, compactScanDeadline)
}

// newCompactionScannerWith injects the budgets; tests use it to force the
// bounded path without mutating process-wide defaults.
func newCompactionScannerWith(engine, path string, offset, maxBytes int64, deadline time.Duration) *CompactionScanner {
	return &CompactionScanner{
		engine:     engine,
		maxBytes:   maxBytes,
		deadline:   deadline,
		reachedEOF: offset > 0,
		file:       jsonlFile{path: path, offset: offset},
	}
}

// Read applies the records appended since the previous call. Until the scanner
// has once reached EOF, every read is bounded by the byte and wall-time
// budgets: an over-large transcript is counted piece by piece across polls and
// stays unknown in the meantime. After EOF, only appended records are read.
func (s *CompactionScanner) Read() (CompactionCount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.reachedEOF {
		s.file.maxOffset = s.maxBytes
		s.file.deadline = s.deadline
	}
	err := s.file.readRecords(compactionRelevant, func(line []byte) error {
		switch s.engine {
		case "codex":
			if isCodexCompaction(line) {
				s.count++
			}
		case "claude":
			if isClaudeCompaction(line) {
				s.count++
			}
		}
		return nil
	})
	switch {
	case errors.Is(err, errScanLimit) || errors.Is(err, errScanDeadline):
		s.limited = true
		err = nil
	case errors.Is(err, errTruncated):
		// The file was replaced or shrank: discard everything and restart the
		// bounded first scan from its new start. The held mutex is kept.
		path := s.file.path
		s.file = jsonlFile{path: path}
		s.count, s.limited, s.reachedEOF = 0, false, false
		return CompactionCount{Known: false, Offset: 0}, err
	default:
		// nil or a skipped-bad-line warning: check the offset against EOF so a
		// warning does not keep the budget active for the appended-only reads.
		if s.file.eof {
			s.limited = false
			s.reachedEOF = true
		} else if info, statErr := os.Stat(s.file.path); statErr == nil && s.file.offset >= info.Size() {
			s.limited = false
			s.reachedEOF = true
		}
	}
	return CompactionCount{Count: s.count, Known: !s.limited, Offset: s.file.offset}, err
}

// compactionRelevant is the cheap prefilter: only the record families that
// can mark a compaction are decoded. When jsonlFile.readRecords passes an
// incomplete leading chunk (no trailing '\n'), return true unless the leading
// type provably cannot be a compaction record so full-line recheck runs.
func compactionRelevant(line []byte) bool {
	if bytes.Contains(line, []byte("ContextCompaction")) ||
		bytes.Contains(line, []byte("compact_boundary")) {
		return true
	}
	if len(line) == 0 || line[len(line)-1] != '\n' {
		t0, t1, t2 := codexLeadingTypes(line)
		if len(t0) > 0 {
			switch string(t0) {
			case "system":
				return true
			case "event_msg":
				if len(t1) > 0 && string(t1) != "item_completed" {
					return false
				}
				if len(t2) > 0 && string(t2) != "ContextCompaction" {
					return false
				}
				return true
			default:
				return false
			}
		}
		return true
	}
	return false
}

// codexCompactionLine is the minimal shape of a Codex item_completed record:
// the nested item's type is the only field the count needs.
type codexCompactionLine struct {
	Type    string `json:"type"`
	Payload struct {
		Type string `json:"type"`
		Item struct {
			Type string `json:"type"`
		} `json:"item"`
	} `json:"payload"`
}

// isCodexCompaction recognises event_msg/item_completed whose item is a
// ContextCompaction, the same record codexCollector.apply counts.
func isCodexCompaction(line []byte) bool {
	var r codexCompactionLine
	if json.Unmarshal(line, &r) != nil {
		return false
	}
	return r.Type == "event_msg" && r.Payload.Type == "item_completed" && r.Payload.Item.Type == "ContextCompaction"
}

// claudeCompactionLine is the system record Claude Code writes on /compact.
type claudeCompactionLine struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
}

// isClaudeCompaction recognises the system/compact_boundary record that
// claude.go's parser increments Usage.Compactions for.
func isClaudeCompaction(line []byte) bool {
	var r claudeCompactionLine
	if json.Unmarshal(line, &r) != nil {
		return false
	}
	return r.Type == "system" && r.Subtype == "compact_boundary"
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
