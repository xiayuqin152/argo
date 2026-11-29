package hostres

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"loom/internal/agent/model"
)

// ReadMemory reads the machine's memory once, without a Module.
func ReadMemory() (Memory, error) { return readMemory("/proc") }

// ReadMemoryPressure reads the "full avg60" of /proc/pressure/memory (PSI,
// FT47-04): the share of the last 60 seconds, in percent, in which every
// non-idle task was stalled waiting for memory. A kernel without PSI (and
// Darwin) has no such file.
func ReadMemoryPressure() (float64, error) { return readPressure("/proc") }

// readPressure parses "full avg10=0.00 avg60=12.34 avg300=… total=…".
func readPressure(proc string) (float64, error) {
	b, err := os.ReadFile(filepath.Join(proc, "pressure", "memory"))
	if err != nil {
		return 0, fmt.Errorf("读取内存压力失败：%w", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "full" {
			continue
		}
		for _, kv := range f[1:] {
			if v, ok := strings.CutPrefix(kv, "avg60="); ok {
				n, err := strconv.ParseFloat(v, 64)
				if err != nil {
					return 0, fmt.Errorf("读取内存压力失败：%w", err)
				}
				return n, nil
			}
		}
	}
	return 0, errors.New("读取内存压力失败：没有 full avg60")
}

// ReadEndMemory is the reading recorded with an Agent killed by SIGKILL and
// shown before 「全部续接」 (FT47-04); nil when neither part can be read.
func ReadEndMemory() *model.EndMemory {
	var m model.EndMemory
	if p, err := ReadMemoryPressure(); err == nil {
		m.FullAvg60 = &p
	}
	if mem, err := ReadMemory(); err == nil && mem.TotalBytes > 0 {
		pct := float64(mem.AvailableBytes) * 100 / float64(mem.TotalBytes)
		m.AvailablePercent = &pct
	}
	if m.FullAvg60 == nil && m.AvailablePercent == nil {
		return nil
	}
	return &m
}

// MemoryView is a reading as the API sends it.
type MemoryView struct {
	FullAvg60        *float64 `json:"fullAvg60,omitempty"`
	AvailablePercent *float64 `json:"availablePercent,omitempty"`
}

// View is m for the API; nil stays nil.
func View(m *model.EndMemory) *MemoryView {
	if m == nil {
		return nil
	}
	return &MemoryView{FullAvg60: m.FullAvg60, AvailablePercent: m.AvailablePercent}
}
