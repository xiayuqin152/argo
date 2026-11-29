package hostres

import (
	"testing"
	"time"
)

// Task admission's CPU number is a busy share over a span of the same
// counters the monitor reads: iowait is not CPU work, and the memory number
// is used = total − available (page cache is available, not used).
func TestUsageFromCounters(t *testing.T) {
	base := time.Unix(1000, 0)
	mem := Memory{TotalBytes: 16 << 30, UsedBytes: 7 << 30, AvailableBytes: 9 << 30, UsedPercent: 43.75}
	a := counters{at: base, cpuTotal: 10_000, cpuIdle: 8_000, cpuIOWait: 500, hasCPU: true, hasIOWait: true}
	b := counters{at: base.Add(2 * time.Second), cpuTotal: 12_000, cpuIdle: 9_600, cpuIOWait: 600, hasCPU: true, hasIOWait: true}
	u, err := usageFrom(a, b, mem)
	if err != nil {
		t.Fatal(err)
	}
	// 2000 ticks passed, 1600 idle and 100 waiting: 15 % busy.
	if u.CPUPercent != 15 || u.MemPercent != 43.8 || u.SpanSec != 2 {
		t.Fatalf("usage %+v", u)
	}
	// No iowait counter (Darwin): idle already holds all of it.
	b = counters{at: base.Add(time.Second), cpuTotal: 11_000, cpuIdle: 9_000, hasCPU: true}
	if u, err = usageFrom(a, b, mem); err != nil || u.CPUPercent != 0 || u.SpanSec != 1 {
		t.Fatalf("without iowait: %+v %v", u, err)
	}
	// Full load.
	b = counters{at: base.Add(time.Second), cpuTotal: 11_000, cpuIdle: 8_000, cpuIOWait: 500, hasCPU: true, hasIOWait: true}
	if u, err = usageFrom(a, b, mem); err != nil || u.CPUPercent != 100 {
		t.Fatalf("full load: %+v %v", u, err)
	}
}

// A counter that does not move or goes backwards is an error, not a
// fabricated zero; admission turns that into a queue reason.
func TestUsageFromBrokenCounters(t *testing.T) {
	mem := Memory{TotalBytes: 1 << 30, UsedBytes: 1, UsedPercent: 0.5}
	a := counters{at: time.Unix(1000, 0), cpuTotal: 100, cpuIdle: 50, cpuIOWait: 10, hasCPU: true, hasIOWait: true}
	for _, b := range []counters{
		{at: a.at.Add(time.Second), cpuTotal: 100, cpuIdle: 50, cpuIOWait: 10, hasCPU: true, hasIOWait: true},
		{at: a.at.Add(time.Second), cpuTotal: 90, cpuIdle: 40, cpuIOWait: 10, hasCPU: true, hasIOWait: true},
		{at: a.at.Add(time.Second), cpuTotal: 200, cpuIdle: 10, cpuIOWait: 10, hasCPU: true, hasIOWait: true},
		{at: a.at.Add(time.Second), cpuTotal: 200, cpuIdle: 200, cpuIOWait: 10, hasCPU: true, hasIOWait: true},
		{at: a.at.Add(time.Second), cpuTotal: 200, cpuIdle: 100, cpuIOWait: 5, hasCPU: true, hasIOWait: true},
	} {
		if _, err := usageFrom(a, b, mem); err == nil {
			t.Errorf("accepted broken counters %+v", b)
		}
	}
	if _, err := usageFrom(counters{at: a.at}, a, mem); err == nil {
		t.Error("accepted missing CPU counters")
	}
}

// The real machine can be sampled on both platforms; the numbers are
// percentages.
func TestReadUsageOnThisHost(t *testing.T) {
	u, err := ReadUsage()
	if err != nil {
		t.Fatalf("ReadUsage: %v", err)
	}
	if u.CPUPercent < 0 || u.CPUPercent > 100 || u.MemPercent <= 0 || u.MemPercent > 100 || u.SpanSec <= 0 {
		t.Fatalf("usage out of range: %+v", u)
	}
}
