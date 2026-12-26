package hostres

import (
	"context"
	"errors"
	"time"

	"golang.org/x/sync/semaphore"
)

// Task admission (tasks.maxCPU / tasks.maxMem) reads the machine here, from
// the same counters the machine monitor uses (metrics.go): the aggregate CPU
// line of /proc/stat on Linux, host_statistics(HOST_CPU_LOAD_INFO) on Darwin,
// and the kernel's available memory (MemAvailable, or free+inactive pages on
// Darwin) — not the load average, which sleeping threads on a shared machine
// inflate, and not "used" memory that counts page cache twice.
//
// CPU is a busy share over a short span. The first reading takes a baseline
// and waits; a later reading reuses the last counter while it is young
// enough, so a queue that rechecks every few seconds measures the whole
// interval without sleeping and holding the queue lock on every round.
const (
	usageSampleSpan = 500 * time.Millisecond
	usageReuse      = 10 * time.Second
	// usageProc is the procfs root ReadLoad reads too; Darwin ignores it.
	usageProc = "/proc"
)

// Usage is one admission reading: CPU busy and memory in use, both as a
// percent of the whole machine (0–100).
type Usage struct {
	CPUPercent float64
	MemPercent float64
	SpanSec    float64
}

// A cold reading holds the sampler for the entire interval. Waiters must
// be able to leave before that reading finishes.
var (
	usageLock = semaphore.NewWeighted(1)
	lastUsage *counters
)

// ReadUsage samples CPU over at least usageSampleSpan and memory now. An
// error means the machine cannot be sampled; admission holds new work and
// says so instead of starting blind.
func ReadUsage() (Usage, error) {
	return ReadUsageContext(context.Background())
}

// ReadUsageContext lets a queue observer stop waiting for the CPU sample
// without making an admission decision from a shortened interval.
func ReadUsageContext(ctx context.Context) (Usage, error) {
	if err := usageLock.Acquire(ctx, 1); err != nil {
		return Usage{}, err
	}
	defer usageLock.Release(1)
	base := lastUsage
	if base == nil || time.Since(base.at) < usageSampleSpan || time.Since(base.at) > usageReuse {
		c, err := readCPUCountersFor(usageProc, defaultCgroupRoot)
		if err != nil {
			return Usage{}, err
		}
		c.at = time.Now()
		base, lastUsage = &c, &c
		select {
		case <-ctx.Done():
			return Usage{}, ctx.Err()
		case <-time.After(usageSampleSpan):
		}
	}
	cur, err := readCPUCountersFor(usageProc, defaultCgroupRoot)
	if err != nil {
		return Usage{}, err
	}
	cur.at = time.Now()
	lastUsage = &cur
	mem, err := readMemoryFor(usageProc, defaultCgroupRoot)
	if err != nil {
		return Usage{}, err
	}
	return usageFrom(*base, cur, mem)
}

// usageFrom turns two CPU counter readings and one memory gauge into the
// busy and used percentages. With a constrained container CPU quota the busy
// share is delta usage over the quota capacity; otherwise it is the monitor's
// /proc/stat arithmetic (fillRates): busy = total − idle − iowait, so time
// spent waiting for I/O does not count as CPU work. Inconsistent counters are
// an error, never a fabricated zero.
func usageFrom(a, b counters, mem Memory) (Usage, error) {
	var busy float64
	if pct, ok := cgroupCPUPercent(a, b); ok {
		busy = pct
	} else {
		if !a.hasCPU || !b.hasCPU {
			return Usage{}, errors.New("这台机器没有 CPU 计数器")
		}
		if b.cpuTotal <= a.cpuTotal {
			return Usage{}, errors.New("CPU 计数器没有前进，无法计算占用率")
		}
		total := float64(b.cpuTotal - a.cpuTotal)
		if b.cpuIdle < a.cpuIdle {
			return Usage{}, errors.New("CPU 计数器不一致，无法计算占用率")
		}
		idle := float64(b.cpuIdle - a.cpuIdle)
		wait := float64(0)
		if a.hasIOWait && b.hasIOWait {
			if b.cpuIOWait < a.cpuIOWait {
				return Usage{}, errors.New("CPU 计数器不一致，无法计算占用率")
			}
			wait = float64(b.cpuIOWait - a.cpuIOWait)
		}
		if idle+wait > total {
			return Usage{}, errors.New("CPU 计数器不一致，无法计算占用率")
		}
		busy = (total - idle - wait) / total * 100
	}
	return Usage{
		CPUPercent: round(clamp(busy), 1),
		MemPercent: round(mem.UsedPercent, 1),
		SpanSec:    round(b.at.Sub(a.at).Seconds(), 1),
	}, nil
}
