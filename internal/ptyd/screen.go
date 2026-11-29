package ptyd

import (
	"io"
	"strings"

	termvt "github.com/charmbracelet/x/vt"
)

// Screen is what a terminal shows now, rebuilt from its buffered output: the
// rows as text and where the cursor is (0-based). Only as faithful as the
// buffered output is complete; a TUI that redraws its bottom lines is
// reproduced, a stream that began before the buffer is not guaranteed.
type Screen struct {
	Cols         int      `json:"cols"`
	Rows         int      `json:"rows"`
	Lines        []string `json:"lines"`
	CursorX      int      `json:"cursor_x"`
	CursorY      int      `json:"cursor_y"`
	CursorHidden bool     `json:"cursor_hidden,omitempty"`
}

func (t *terminal) screen() Screen {
	t.mu.Lock()
	out := t.replay.Bytes()
	out = out[leadingUTF8Continuations(out):]
	cols, rows := t.meta.Cols, t.meta.Rows
	t.mu.Unlock()
	return RenderScreen(out, cols, rows)
}

// RenderScreen replays terminal output into a cols×rows emulator and returns
// what it shows at the end.
func RenderScreen(out []byte, cols, rows int) Screen {
	emu := termvt.NewSafeEmulator(cols, rows)
	// The emulator answers terminal queries on an internal pipe; drain it and
	// never forward anything to the terminal.
	go io.Copy(io.Discard, emu) //nolint:errcheck
	if closer, ok := emu.InputPipe().(io.Closer); ok {
		defer closer.Close()
	}
	emu.Write(out) //nolint:errcheck
	pos := emu.CursorPosition()
	return Screen{Cols: cols, Rows: rows, Lines: strings.Split(emu.String(), "\n"), CursorX: pos.X, CursorY: pos.Y, CursorHidden: emu.CursorHidden()}
}
