package sessions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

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
	f, _, size, err := openTranscriptContext(ctx, path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	if size == 0 {
		return nil, 0, nil
	}
	return readAllFrom(ctx, engine, io.LimitReader(f, size), size)
}

func readAllFrom(ctx context.Context, engine string, src io.Reader, size int64) (records []ExportRecord, skipped int, err error) {
	reader := providers.NewSessionReader(engine)
	r := consumeReaderPool.Get().(*bufio.Reader)
	r.Reset(src)
	defer func() {
		r.Reset(nil)
		consumeReaderPool.Put(r)
	}()
	var long bytes.Buffer
	var seenTools map[messageKey]bool
	var at int64
	for at < size {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		chunk, err := r.ReadSlice('\n')
		start := at
		var line []byte
		switch {
		case err == nil:
			n := int64(len(chunk))
			at += n
			if n <= 1 || !providers.SessionRecordWanted(engine, chunk[:min(len(chunk), pageHead)]) {
				reader.RecordLink(chunk)
				continue
			}
			line = chunk
		case errors.Is(err, bufio.ErrBufferFull):
			n := int64(len(chunk))
			wanted := providers.SessionRecordWanted(engine, chunk[:min(len(chunk), pageHead)])
			keep := wanted || reader.NeedsRecordLinks()
			oversized := false
			long.Reset()
			if keep {
				long.Write(chunk)
			}
			for errors.Is(err, bufio.ErrBufferFull) {
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
				chunk, err = r.ReadSlice('\n')
				n += int64(len(chunk))
				if keep && !oversized {
					if n > maxRecord {
						oversized = true
						long.Reset()
					} else {
						long.Write(chunk)
					}
				}
			}
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			if errors.Is(err, io.EOF) {
				if at+n == size {
					return records, skipped, nil
				}
				return nil, 0, ErrSourceChanged
			}
			if err != nil {
				return nil, 0, err
			}
			at += n
			if !wanted {
				if !oversized {
					reader.RecordLink(long.Bytes())
				}
				continue
			}
			if oversized {
				skipped++
				continue
			}
			line = long.Bytes()
		case errors.Is(err, io.EOF):
			if at+int64(len(chunk)) == size {
				return records, skipped, nil
			}
			return nil, 0, ErrSourceChanged
		default:
			return nil, 0, err
		}
		var o map[string]any
		if json.Unmarshal(line, &o) != nil {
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
		if len(entries)+len(steps)+len(results) == 0 {
			continue
		}
		for i := range entries {
			entries[i].Images = nil // image data stays in the transcript
		}
		records = append(records, ExportRecord{Offset: start, Entries: entries, Steps: steps, Results: results, Commands: commands})
	}
	return records, skipped, nil
}
