package ptyd

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"regexp"

	"loom/internal/herdrcore"
)

// Display is the complete color set Argo accepts from a viewer. HC itself
// also accepts partial reports. Validate at both JSON boundaries before a
// create or a live update can change the terminal.
type Display herdrcore.Display

var displayColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

func (d *Display) UnmarshalJSON(data []byte) error {
	// Decoding directly into HC's [2]int32 would silently truncate long arrays.
	var v struct {
		herdrcore.Display
		Cell json.RawMessage `json:"cell"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	for _, color := range []*string{v.FG, v.BG, v.Cursor} {
		if color == nil || !displayColor.MatchString(*color) {
			return errors.New("display.fg, bg and cursor must be #rrggbb")
		}
	}
	if v.Cell != nil {
		var cell []int32
		if err := json.Unmarshal(v.Cell, &cell); err != nil || len(cell) != 2 ||
			cell[0] < 1 || cell[0] > 1024 || cell[1] < 1 || cell[1] > 1024 {
			return errors.New("display.cell must be [width, height] in pixels (1..1024)")
		}
		v.Display.Cell = (*[2]int32)(cell)
	}
	*d = Display(v.Display)
	return nil
}

type displaySession interface {
	setDisplay(Display) error
}

// MaxFocusGroupLen bounds the opaque identifier retained for an attachment.
const MaxFocusGroupLen = 64

// Share the high-water mark for as long as any stream in this group is
// attached. In particular, disconnecting the winner cannot make an older
// frame eligible again, even if it is another stream's first report.
type focusGroup struct {
	id  string
	seq uint64 // guarded by terminal.viewMu
}

func (t *terminal) focusGroupLocked(id string) *focusGroup {
	if id == "" {
		return nil
	}
	for c := range t.clients {
		if c.focus != nil && c.focus.id == id {
			return c.focus
		}
	}
	return &focusGroup{id: id}
}

func (t *terminal) updateView(c *client, ev *Event) {
	g := c.focus
	if g != nil {
		// Keep admission and the write ordered, including across HC reattach.
		// Neither a slow write nor a waiting viewer may hold t.mu.
		t.viewMu.Lock()
		defer t.viewMu.Unlock()
		const maxFocusSeq = 1<<53 - 1 // largest safe integer on the page
		n := ev.FocusSeq
		if n == 0 || n > maxFocusSeq || n < g.seq || (n == g.seq && n != c.focusSeq) {
			return
		}
	}
	t.mu.Lock()
	sess, ok := t.sess.(displaySession)
	live := t.meta.Alive && !t.closedClients && !c.gone
	t.mu.Unlock()
	if !live {
		return
	}
	var err error
	if ev.Type == "resize" {
		err = t.resize(ev.Cols, ev.Rows)
		if errors.Is(err, errInvalidSize) {
			return
		}
	} else {
		if !ok || ev.Display == nil {
			return
		}
		err = sess.setDisplay(*ev.Display)
	}
	// A valid focus change survives a no-op resize or a failed HC write.
	if g != nil {
		g.seq, c.focusSeq = ev.FocusSeq, ev.FocusSeq
	}
	if err != nil && !errors.Is(err, os.ErrClosed) {
		log.Printf("ptyd: update %s: %v", ev.Type, err)
	}
}
