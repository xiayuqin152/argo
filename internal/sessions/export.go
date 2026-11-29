package sessions

import (
	"bufio"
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
	// Commands maps a step's text to the shell command it runs.
	Commands map[string]string
}

// ReadAll reads every complete record of the transcript from the start, in
// order, with the CLI's call state kept between records (a tool result
// names its call). Records over 8 MiB are counted in skipped; ctx bounds
// the read.
func ReadAll(ctx context.Context, engine, path string) (records []ExportRecord, skipped int, err error) {
	f, size, err := openTranscript(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	reader := providers.NewSessionReader(engine)
	r := bufio.NewReaderSize(f, pageChunk)
	var at int64
	for at < size {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		n := int64(0)
		for {
			chunk, err := r.ReadSlice('\n')
			n += int64(len(chunk))
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, 0, err
			}
			break
		}
		if n == 0 || at+n > size {
			break
		}
		start := at
		at += n
		head := make([]byte, min(n, pageHead))
		if _, err := f.ReadAt(head, start); err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, err
		}
		if n <= 1 || !providers.SessionRecordWanted(engine, head) {
			continue
		}
		if n > maxRecord {
			skipped++
			continue
		}
		line := make([]byte, n)
		if _, err := f.ReadAt(line, start); err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, err
		}
		var o map[string]any
		if json.Unmarshal(line, &o) != nil {
			continue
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
