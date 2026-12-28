package sessions

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
)

// ReadChatUserTurns caps a single read at ChatUserTurnsLimit turns from the
// latest ChatUserTurnsScanBudget bytes. Older history pages below that window
// use ReadChatUserTurnsPage.
const (
	ChatUserTurnsLimit      = maxChatUserTurns
	ChatUserTurnsScanBudget = userTurnsScanBudget
)

// ChatUserTurnPage is one bounded reverse page of deduplicated real user
// prompts from complete native records strictly before a byte boundary. Turns
// are ordered oldest first, matching ReadChatUserTurns.
type ChatUserTurnPage struct {
	Turns []ChatUserTurn
	// Before is the next exclusive byte boundary: pass it as before to read
	// older records. It is 0 when the scan reached the start of the file.
	Before int64
	// Complete reports that the scan reached the start of the file.
	Complete bool
	// Damaged reports that a user-looking record could not be decoded.
	Damaged bool
	// Scanned counts the bytes read from the transcript for this page.
	Scanned int64
}

// ReadChatUserTurnsPage reads up to limit deduplicated real user turns from
// complete records strictly before `before` (0 means the end of the complete
// transcript), scanning backwards at most budget bytes. The caller owns the
// overall request budget by passing a bounded budget and by checking Before
// for progress. A before value that is not a record boundary returns
// ErrBadCursor.
func ReadChatUserTurnsPage(ctx context.Context, engine, path string, before int64, limit int, budget int64) (ChatUserTurnPage, error) {
	if limit <= 0 {
		limit = maxChatUserTurns
	}
	if budget <= 0 {
		return ChatUserTurnPage{}, nil
	}
	if engine != "claude" && engine != "codex" {
		return ChatUserTurnPage{}, nil
	}
	f, stamp, size, err := openTranscriptContext(ctx, path)
	if err != nil {
		return ChatUserTurnPage{}, err
	}
	defer f.Close()
	if size == 0 {
		return ChatUserTurnPage{Complete: true}, nil
	}
	if before == 0 {
		before = size
	}
	if err := checkCursor(f, before, size); err != nil {
		return ChatUserTurnPage{}, err
	}
	if before == 0 {
		return ChatUserTurnPage{Complete: true}, nil
	}

	scanStart := max(int64(0), before-budget)
	// Read one byte before the window, as the full reverse scan does, so a
	// record starting at scanStart still finds its terminating newline.
	readStart := max(int64(0), scanStart-1)
	end := before
	pos := before
	rev := make([]ChatUserTurn, 0, min(limit, 32))
	seenIdx := map[messageKey]int{}
	var scanned int64
	damaged := false
	stopped := false

	chunk := boundedChunkPool.Get().(*[]byte)
	defer boundedChunkPool.Put(chunk)
	buf := *chunk
	var chunkLo int64
	var fullChunk []byte
	var starts []uint32
	var headBuf [pageHead]byte

	processRecord := func(i int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := chunkLo + int64(starts[i])
		recordEnd := end
		end = start
		n := recordEnd - start
		if n <= 1 { // A bare LF has no prompt.
			return nil
		}
		var head, line []byte
		if recordEnd <= chunkLo+int64(len(fullChunk)) {
			line = fullChunk[starts[i]:starts[i+1]]
			head = line[:min(len(line), pageHead)]
		} else {
			head = headBuf[:min(n, pageHead)]
			read, err := f.ReadAt(head, start)
			if err != nil && !(errors.Is(err, io.EOF) && int64(read) == int64(len(head))) {
				return err
			}
			scanned += int64(read)
			head = head[:read]
			if int64(len(head)) < min(n, pageHead) {
				return io.ErrUnexpectedEOF
			}
		}
		wanted := navRecordWanted(engine, "user", head)
		if n > maxRecord {
			if !wanted || n > maxChatImageRecord {
				return nil
			}
			hasImg, err := fileHasEmbeddedImageMarker(f, start, recordEnd, head)
			if err != nil {
				return err
			}
			if !hasImg {
				return nil
			}
		} else if !wanted {
			if line != nil {
				if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 && trimmed[0] != '{' {
					damaged = true
				}
			}
			return nil
		}
		if line == nil {
			line = make([]byte, n)
			copy(line, head)
			if int64(len(head)) < n {
				read, err := f.ReadAt(line[len(head):], start+int64(len(head)))
				if err != nil && !(errors.Is(err, io.EOF) && int64(read) == n-int64(len(head))) {
					return err
				}
				scanned += int64(read)
			}
		}
		if len(line) == 0 || line[len(line)-1] != '\n' {
			return io.ErrUnexpectedEOF
		}

		// end already advanced to start; if this record does not fit the
		// page limit, restore the boundary so the next page sees it again.
		var turn ChatUserTurn
		var peer string
		ok := false
		switch engine {
		case "claude":
			ev, err := buildClaudeUserTurnsEvent(start, line, true, false)
			if err != nil {
				return err
			}
			if ev != nil && ev.kind == evClaudeTurn && ev.turnOK {
				turn, peer, ok = ev.turn, ev.peerDelivery, true
			}
		case "codex":
			if t, _, p, okTurn := extractCodexUserTurn(start, line); okTurn {
				turn, peer, ok = t, p, true
			}
		}
		if !ok {
			if len(line) <= maxRecord && !json.Valid(bytes.TrimSpace(line)) {
				// The head classified it as a user candidate but its JSON is
				// broken; report the damaged source instead of silently
				// dropping it.
				damaged = true
			}
			return nil
		}
		key := promptKey(turn.NativeID, peer)
		idx, dup := seenIdx[key]
		if !dup {
			if len(rev) >= limit {
				end = recordEnd
				stopped = true
				return nil
			}
			idx = len(rev)
			seenIdx[key] = idx
			rev = append(rev, turn)
		}
		rev[idx] = turn
		return nil
	}

	for pos > readStart && !stopped {
		if err := ctx.Err(); err != nil {
			return ChatUserTurnPage{}, err
		}
		lo := max(pos-int64(len(buf)), readStart)
		fullChunk = buf[:pos-lo]
		read, err := f.ReadAt(fullChunk, lo)
		if err != nil {
			return ChatUserTurnPage{}, err
		}
		fullChunk = fullChunk[:read]
		scanned += int64(read)
		chunkLo = lo
		search := fullChunk
		if pos == before && len(search) > 0 {
			search = search[:len(search)-1]
		}
		pos = lo
		starts = starts[:0]
		if lo == 0 && scanStart == 0 {
			starts = append(starts, 0)
		}
		for off := 0; off < len(search); {
			i := bytes.IndexByte(search[off:], '\n')
			if i < 0 {
				break
			}
			off += i + 1
			starts = append(starts, uint32(off))
		}
		starts = append(starts, uint32(read))
		for i := len(starts) - 2; i >= 0 && !stopped; i-- {
			if err := processRecord(i); err != nil {
				return ChatUserTurnPage{}, err
			}
		}
	}

	if err := checkSnapshot(f, stamp); err != nil {
		return ChatUserTurnPage{}, err
	}
	if len(rev) > 0 {
		slices.SortFunc(rev, func(a, b ChatUserTurn) int {
			return cmp.Compare(a.Offset, b.Offset)
		})
	}
	return ChatUserTurnPage{
		Turns:    rev,
		Before:   end,
		Complete: end == 0,
		Damaged:  damaged,
		Scanned:  scanned,
	}, nil
}
