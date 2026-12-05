package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

// closeFeatureUnavailable ends a feature socket whose backing capability cannot
// run on this host (for example inotify exhausted). It sits with the page's
// permanent 4003/4004 codes: the page must not retry or treat it as a lost
// connection to loomd, only mark that feature unavailable.
const closeFeatureUnavailable websocket.StatusCode = 4005

// accept upgrades to a WebSocket. The guard has checked the token and that
// the Origin is this origin; the library checks the Origin against Host
// once more.
func accept(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(1 << 20)
	return conn, nil
}

func sendJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return sendRawJSON(ctx, conn, b)
}

func sendRawJSON(ctx context.Context, conn *websocket.Conn, b []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, b)
}
