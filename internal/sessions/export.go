package sessions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// ExportRecord is what one record adds to a session export (FT17-02): its
// messages, its tool steps and the results of earlier calls it reports.
type ExportRecord struct {
	Offset  int64
	Entries []model.Entry
	Steps   []model.Entry
	Results []model.ToolResult
	// Commands maps a step's index to the shell command it runs.
	Commands map[int]string
}

// ReadAll reads every complete record of the transcript from the start, in
// order, with the CLI's call state kept between records (a tool result
// names its call). Records over 8 MiB are counted in skipped; ctx bounds
// the read.
func ReadAll(ctx context.Context, engine, path string) (records []ExportRecord, skipped int, err error) {
	return Session{Engine: engine, Transcript: path}.ReadAll(ctx)
}

// ReadAll keeps the indexed file identity through the export.
func (s Session) ReadAll(ctx context.Context) (records []ExportRecord, skipped int, err error) {
	f, stamp, err := s.openRecord(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	records, skipped, err = readAllFrom(ctx, s.Engine, io.LimitReader(f, stamp.Size), stamp.Size)
	if err == nil {
		err = checkSnapshot(f, stamp)
	}
	if err != nil {
		return nil, 0, err
	}
	return records, skipped, nil
}

func readAllFrom(ctx context.Context, engine string, src io.Reader, size int64) (records []ExportRecord, skipped int, err error) {
	reader := providers.NewSessionReader(engine)
	r := consumeReaderPool.Get().(*bufio.Reader)
	r.Reset(src)
	defer func() {
		r.Reset(nil)
		consumeReaderPool.Put(r)
	}()
	// Pair native Codex representations in file order. The named half
	// can follow an anonymous one, so defer dropping copies until EOF.
	var pairs codexPairs
	owners := messageOwners{}
	replays := map[int64]bool{}
	note := func(at int64, key messageKey) {
		if key.id == "" {
			return
		}
		if first, ok := owners[key]; ok && first != at {
			replays[max(first, at)] = true
		}
		owners.claim(key, at)
	}
	var long bytes.Buffer
	var seenTools map[messageKey]bool
	var at int64
	for at < size {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		start := at
		line, err := r.ReadSlice('\n')
		at += int64(len(line))
		head := line[:min(len(line), pageHead)]
		wanted := providers.ExportRecordWanted(engine, head)
		replay := engine == "codex" && codexReplayRecord(head)
		// Count only oversized message/step records in skipped, not export-only
		// turn metadata or raw command-output envelopes (e.g. turn_context).
		countSkipped := false
		if errors.Is(err, bufio.ErrBufferFull) {
			countSkipped = wanted && providers.SessionRecordWanted(engine, head)
			keep := wanted || replay || reader.NeedsRecordLinks()
			long.Reset()
			if keep {
				long.Write(line)
			}
			for errors.Is(err, bufio.ErrBufferFull) {
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
				line, err = r.ReadSlice('\n')
				at += int64(len(line))
				if keep && at-start <= maxRecord {
					long.Write(line)
				}
			}
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			line = long.Bytes()
		} else if at-start > maxRecord {
			countSkipped = wanted && providers.SessionRecordWanted(engine, head)
		}
		if errors.Is(err, io.EOF) {
			if at != size {
				return nil, 0, ErrSourceChanged
			}
			// Like ripgrep, accept a final JSON object without a newline.
			// An oversized unfinished tail is outside the skip count.
			if at-start > maxRecord {
				break
			}
		} else if err != nil {
			return nil, 0, err
		}
		if at-start > maxRecord {
			if countSkipped {
				skipped++
			}
			continue
		}
		if !wanted && !replay {
			reader.RecordLink(line)
			continue
		}
		var o map[string]any
		if json.Unmarshal(line, &o) != nil {
			continue
		}
		if replay {
			pairs.observe(start, o, false, note)
		}
		if !wanted {
			continue
		}
		if engine == "claude" {
			if k := claudeToolKey(o); k.call != "" {
				if seenTools[k] {
					continue
				}
				if seenTools == nil {
					seenTools = map[messageKey]bool{}
				}
				seenTools[k] = true
			}
		}
		entries, steps, results, commands := reader.Record(o)
		if engine == "claude" && len(entries) > 0 {
			note(start, historyKey(engine, o, entries, steps))
		}
		if len(entries)+len(steps)+len(results) == 0 {
			continue
		}
		for i := range entries {
			entries[i].Images = nil // image data stays in the transcript
		}
		records = append(records, ExportRecord{Offset: start, Entries: entries, Steps: steps, Results: results, Commands: commands})
	}
	if len(replays) > 0 {
		for i := range records {
			if replays[records[i].Offset] {
				records[i].Entries = nil
			}
		}
		records = slices.DeleteFunc(records, func(r ExportRecord) bool { return len(r.Entries)+len(r.Steps)+len(r.Results) == 0 })
	}
	return records, skipped, nil
}
