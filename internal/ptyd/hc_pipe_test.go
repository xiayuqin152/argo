package ptyd

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"testing"

	"loom/internal/herdrcore"
)

// A plain or framed HC peer for startup, recovery and shutdown tests. Returning
// nil drops the connection before the RPC reply, as during a core restart.
func hcPipe(t *testing.T, reply func(string, json.RawMessage) any) func(context.Context, string) (net.Conn, error) {
	return (&hcPipeServer{reply: reply}).dial(t)
}

// A script declares which RPCs a peer accepts. A handler may inspect the
// request or return nil to simulate a dropped reply.
type hcRPCScript map[string]func(json.RawMessage) any

func (script hcRPCScript) peer(t *testing.T) *hcPipeServer {
	return &hcPipeServer{reply: func(method string, raw json.RawMessage) any {
		if handler, ok := script[method]; ok {
			return handler(raw)
		}
		t.Errorf("unexpected HC RPC %q", method)
		return nil
	}}
}

func hcReply(result any) func(json.RawMessage) any {
	return func(json.RawMessage) any { return result }
}

type hcPipeServer struct {
	reply func(string, json.RawMessage) any
	peers chan net.Conn
	frame func(uint32, byte, []byte)
	wrap  func(net.Conn) net.Conn
}

func (s *hcPipeServer) serveConn(t *testing.T, peer net.Conn) {
	defer peer.Close()
	br := bufio.NewReader(peer)
	var req struct {
		ID     int64
		Method string
		Params json.RawMessage
	}
	framed := false
	for {
		var payload []byte
		if framed {
			ch, kind, data, err := readMockHCFrame(br)
			if err != nil {
				return
			}
			if ch != 0 {
				if s.frame != nil {
					s.frame(ch, kind, data)
				}
				continue
			}
			payload = data
		} else {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			payload = line
		}
		if err := json.Unmarshal(payload, &req); err != nil {
			t.Errorf("decode HC request: %v", err)
			return
		}
		upgrade := false
		var result any
		if req.Method == "hello" {
			var hello herdrcore.HelloParams
			if err := json.Unmarshal(req.Params, &hello); err != nil {
				t.Error(err)
				return
			}
			upgrade = hello.Framed
			result = herdrcore.HelloResult{Generation: herdrcore.RequiredGeneration, Version: herdrcore.PinnedVersion, Framed: upgrade}
		} else {
			result = s.reply(req.Method, req.Params)
			if result == nil {
				return
			}
		}
		response := map[string]any{"id": req.ID, "jsonrpc": "2.0"}
		if e, ok := result.(*herdrcore.Error); ok {
			response["error"] = map[string]any{"message": e.Message, "data": map[string]string{"kind": e.Kind}}
		} else {
			response["result"] = result
		}
		data, err := json.Marshal(response)
		if err != nil {
			t.Error(err)
			return
		}
		if framed {
			data = encodeMockHCFrame(0, herdrcore.FrameData, data)
		} else {
			data = append(data, '\n')
		}
		if _, err := peer.Write(data); err != nil {
			return
		}
		framed = framed || upgrade
	}
}

func (s *hcPipeServer) listenUnix(t *testing.T, sockPath string) {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if s.peers != nil {
				s.peers <- conn
			}
			go s.serveConn(t, conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
}

func (s *hcPipeServer) dial(t *testing.T) func(context.Context, string) (net.Conn, error) {
	return func(context.Context, string) (net.Conn, error) {
		client, peer := net.Pipe()
		if s.peers != nil {
			s.peers <- peer
		}
		go s.serveConn(t, peer)
		if s.wrap != nil {
			client = s.wrap(client)
		}
		return client, nil
	}
}
