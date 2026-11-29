package channel

import (
	"errors"
	"net"

	"loom/internal/peercred"
)

// checkPeer is the channel's boundary: only processes of loomd's own uid
// may use a channel. The unix socket also has its 0700 directory; the
// 127.0.0.1 TCP listener has nothing else, since every user of the dev
// machine can reach it (security audit M1).
func checkPeer(conn net.Conn, uid int) error {
	switch c := conn.(type) {
	case *net.UnixConn:
		return peercred.Check(c, uid)
	case *net.TCPConn:
		return peercred.CheckTCP(c, uid)
	}
	return peercred.ErrForeign
}

// refusal is the channel's lastError for a connection checkPeer refused: a
// peer of another user, or a check that could not run (for example no
// sock_diag in a container), which is refused too but is not the same thing.
func refusal(err error) string {
	if errors.Is(err, peercred.ErrForeign) {
		return "拒绝了一个连接：对端不是本用户的进程"
	}
	return "拒绝了一个连接：无法确认对端是本用户的进程（" + err.Error() + "）"
}
