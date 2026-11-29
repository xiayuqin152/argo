package review

import "testing"

func TestNotesOverflowRequestsResync(t *testing.T) {
	h := &hub{}
	ch, cancel := h.subscribe("")
	defer cancel()
	for i := 0; i < 33; i++ {
		h.publish(Event{Type: "notes", WS: "w1", ID: "note", Change: "updated"})
	}
	h.publish(Event{Type: "notes", WS: "w1", ID: "answer", Change: "replied"})

	var events []Event
	for len(ch) > 0 {
		events = append(events, <-ch)
	}
	resyncs, replied := 0, false
	for _, ev := range events {
		if ev.Type == "resync" && ev.WS == "w1" {
			resyncs++
		}
		if ev.Change == "replied" && ev.ID == "answer" {
			replied = true
		}
	}
	if resyncs != 1 || !replied {
		t.Fatalf("溢出后的事件必须明确重同步，resync=%d replied=%v events=%+v", resyncs, replied, events)
	}
	if events[0].Type != "resync" {
		t.Fatalf("重同步必须先于溢出后的新事件：%+v", events)
	}
}
