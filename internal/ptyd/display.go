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

func (t *terminal) updateDisplay(c *client, display Display) {
	t.mu.Lock()
	sess, ok := t.sess.(displaySession)
	live := t.meta.Alive && !t.closedClients && !c.gone
	t.mu.Unlock()
	if !live || !ok {
		return
	}
	if err := sess.setDisplay(display); err != nil && !errors.Is(err, os.ErrClosed) {
		log.Printf("ptyd: update display: %v", err)
	}
}
