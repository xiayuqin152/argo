package logrotate

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"time"
)

// Tail returns the last n lines of the log, reading older files when the
// current one has fewer.
func Tail(path string, n int, o Options) ([]string, error) {
	if n <= 0 {
		return nil, nil
	}
	files := Files(path, o)
	if len(files) == 0 {
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
	}
	var lines []string // newest file first while collecting
	for i := len(files) - 1; i >= 0 && len(lines) < n; i-- {
		got, err := tailFile(files[i], n-len(lines))
		if err != nil {
			return nil, err
		}
		lines = append(got, lines...)
	}
	return lines, nil
}

// tailFile reads backwards in blocks until it has n lines.
func tailFile(path string, n int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil // rotated away meanwhile
		}
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	end := info.Size()
	var buf []byte
	const block = 64 << 10
	for off := end; off > 0 && bytes.Count(buf, []byte{'\n'}) <= n; {
		step := min(int64(block), off)
		off -= step
		chunk := make([]byte, step)
		if _, err := f.ReadAt(chunk, off); err != nil && err != io.EOF {
			return nil, err
		}
		buf = append(chunk, buf...)
	}
	text := string(bytes.TrimRight(buf, "\n"))
	if text == "" {
		return nil, nil
	}
	all := bytes.Split([]byte(text), []byte{'\n'})
	all = all[max(0, len(all)-n):]
	out := make([]string, len(all))
	for i, l := range all {
		out[i] = string(l)
	}
	return out, nil
}

// Follow calls line for every line appended to the log after the call,
// across rotations, until ctx ends. A missing log is waited for.
func Follow(ctx context.Context, path string, poll time.Duration, line func(string)) error {
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	var f *os.File
	var r *bufio.Reader
	var partial []byte
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	open := func(atEnd bool) error {
		nf, err := os.Open(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if atEnd {
			if _, err := nf.Seek(0, io.SeekEnd); err != nil {
				nf.Close()
				return err
			}
		}
		if f != nil {
			f.Close()
		}
		f, r, partial = nf, bufio.NewReader(nf), nil
		return nil
	}
	if err := open(true); err != nil {
		return err
	}
	drain := func() {
		for {
			b, err := r.ReadBytes('\n')
			if len(b) > 0 {
				partial = append(partial, b...)
			}
			if err != nil {
				return
			}
			line(string(bytes.TrimRight(partial, "\n")))
			partial = nil
		}
	}
	timer := time.NewTimer(0)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	for {
		if f != nil {
			drain()
			// Rotated: finish the old file, then read the new one from 0.
			held, err1 := f.Stat()
			now, err2 := os.Stat(path)
			if err1 == nil && err2 == nil && !os.SameFile(held, now) {
				drain()
				if len(partial) > 0 {
					line(string(partial))
				}
				if err := open(false); err != nil {
					return err
				}
				continue
			}
		} else if err := open(false); err != nil {
			return err
		}
		timer.Reset(poll)
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
	}
}
