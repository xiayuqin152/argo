package providers

import (
	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// RunProcessAlive reports whether run's `loomd _agent` wrapper, and so its
// CLI, still runs, from any launch. PID plus its kernel start identity guards
// against PID reuse; a manifest's new launch never releases a living wrapper's
// session. An Exited record or missing kernel identity means no live wrapper.
func RunProcessAlive(run string) bool {
	rt, err := store.ReadWrapperProcess(run)
	return err == nil && wrapperProcessAlive(rt)
}

func wrapperProcessAlive(rt model.Runtime) bool {
	return rt.Exited == nil && rt.PID > 0 && rt.ProcessStart != "" && ProcessStart(rt.PID) == rt.ProcessStart
}
