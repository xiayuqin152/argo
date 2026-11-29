package peercred

import (
	"net"

	"loom/internal/procid"
)

// Process binds a socket to the connecting process, including its start
// identity: a PID alone may later name nobody or another process.
type Process struct {
	PID   int
	Start string
}

func PeerProcess(conn *net.UnixConn) Process {
	pid, err := PeerPID(conn)
	if err != nil {
		return Process{}
	}
	return Process{PID: pid, Start: procid.Start(pid)}
}

// Alive rejects missing identities, exited processes and PID reuse. A
// zombie still has its original start identity, but no longer owns calls.
func (p Process) Alive() bool {
	return p.PID > 0 && p.Start != "" && procid.Start(p.PID) == p.Start && !procid.Zombie(p.PID)
}
