// Package perfmode resolves the optional ARGO_PERFORMANCE_MODE environment
// override ("high" default, "eco" conservative memory caps).
package perfmode

import (
	"os"
	"strings"
	"sync/atomic"
)

const EnvVar = "ARGO_PERFORMANCE_MODE"

type Mode string

const (
	High Mode = "high"
	Eco  Mode = "eco"
)

var current atomic.Int32 // 0 = High, 1 = Eco

func init() {
	Refresh()
}

// Parse normalizes a mode string, falling back to High for empty or unknown values.
func Parse(raw string) Mode {
	if strings.EqualFold(strings.TrimSpace(raw), string(Eco)) {
		return Eco
	}
	return High
}

// Refresh re-reads ARGO_PERFORMANCE_MODE from the process environment.
func Refresh() Mode {
	m := Parse(os.Getenv(EnvVar))
	if m == Eco {
		current.Store(1)
	} else {
		current.Store(0)
	}
	return m
}

// Current returns the active process performance mode.
func Current() Mode {
	if current.Load() == 1 {
		return Eco
	}
	return High
}

// IsEco reports whether ARGO_PERFORMANCE_MODE=eco is active.
func IsEco() bool {
	return current.Load() == 1
}

// Pick returns eco when ARGO_PERFORMANCE_MODE=eco, otherwise high.
func Pick[T any](high, eco T) T {
	if IsEco() {
		return eco
	}
	return high
}
