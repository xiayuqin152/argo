package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"loom/internal/agent/model"
)

// AutoInputsFile is the run's record of the prompts Argo typed itself
// (FT50-01): one JSON object per line, oldest first. It keeps every write for
// the run's lifetime and goes with the run's directory: a dropped line would
// turn its 「继续」 back into the user's words in the rail and the ledger
// (BG87-01). Writes are at least one run cooldown apart, so it stays small.
const AutoInputsFile = "auto_inputs.jsonl"

// autoInputsMu serializes serve's read-modify-write; serve is the only writer.
var autoInputsMu sync.Mutex

// ReadAutoInputs returns the run's automatic writes, oldest first; none when
// the file does not exist. A line that cannot be decoded makes the record a
// CorruptError: it is kept as it is, never rewritten without that line.
func ReadAutoInputs(run string) ([]model.AutoInput, error) {
	dir, err := Dir(run)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, AutoInputsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, corruptError(dir, AutoInputsFile, err)
	}
	var out []model.AutoInput
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var in model.AutoInput
		if err := json.Unmarshal(line, &in); err != nil {
			return nil, corruptError(dir, AutoInputsFile, err)
		}
		out = append(out, in)
	}
	return out, nil
}

// AppendAutoInput records one automatic write. It is written before the PTY
// write, so the CLI's record of the prompt never exists without it.
func AppendAutoInput(run string, in model.AutoInput) error {
	return changeAutoInputs(run, func(list []model.AutoInput) []model.AutoInput {
		return append(list, in)
	})
}

// RemoveAutoInput drops the record written at `at`: the PTY write it stood
// for failed, so nothing was typed.
func RemoveAutoInput(run string, at time.Time) error {
	return changeAutoInputs(run, func(list []model.AutoInput) []model.AutoInput {
		out := list[:0]
		for _, in := range list {
			if !in.At.Equal(at) {
				out = append(out, in)
			}
		}
		return out
	})
}

func changeAutoInputs(run string, change func([]model.AutoInput) []model.AutoInput) error {
	autoInputsMu.Lock()
	defer autoInputsMu.Unlock()
	list, err := ReadAutoInputs(run)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, in := range change(list) {
		if err := enc.Encode(in); err != nil {
			return err
		}
	}
	return WriteFile(run, AutoInputsFile, b.Bytes())
}
