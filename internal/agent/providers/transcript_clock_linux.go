package providers

import (
	"context"
	"time"

	"golang.org/x/sys/unix"
)

// Stable reports whether a subsequent write will get a distinct timestamp.
func (ct TranscriptStamp) Stable() bool {
	current, err := ct.currentTick()
	return err == nil && !current
}

func (ct TranscriptStamp) currentTick() (bool, error) {
	var now unix.Timespec
	err := unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &now)
	return ct.CTime == now.Nano(), err
}

// WaitStable allows stat-only lookups after reading a freshly changed file.
// Within a Linux coarse clock tick, an equal-size edit can reproduce
// both timestamps. Wait only on the read path, never on a cache hit.
func (ct TranscriptStamp) WaitStable(ctx context.Context) error {
	for {
		current, err := ct.currentTick()
		if err != nil || !current {
			return err
		}
		var res unix.Timespec
		if err := unix.ClockGetres(unix.CLOCK_REALTIME_COARSE, &res); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(res.Nano())):
		}
	}
}
