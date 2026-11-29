// Package mcp is the stdio Model Context Protocol server shared by loomd's
// tool servers (loomd mac mcp, loomd browser mcp): newline-delimited
// JSON-RPC 2.0 with initialize, ping, tools/list and tools/call.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
)

// Protocol is the newest MCP revision these servers speak; a client asking
// for another one gets this one back and decides.
const Protocol = "2025-06-18"

// Server answers one client. Call returns the tools/call result (TextResult,
// or content the tool builds itself); tool failures are results with
// isError, not JSON-RPC errors.
type Server struct {
	Name         string
	Version      string
	Instructions string
	Tools        func() []map[string]any
	Call         func(ctx context.Context, name string, args map[string]any) map[string]any
	// OnInitialize, if set, runs after each initialize reply is written: the
	// client has connected (FT68-02 「已连上」).
	OnInitialize func()
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve answers requests from r on w until r ends. Calls run concurrently;
// replies are written whole, one per line.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	// The request context is also the client-lifetime context: when stdin
	// ends the client is gone, so in-flight tool calls (a browser grant wait,
	// a long browser command) must stop instead of keeping this process alive.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A canceled server lifetime must also end a blocking read. stdin is an
	// *os.File in production; closing it is safe because the process is about
	// to exit (SIGTERM, parent hangup).
	if c, ok := r.(io.Closer); ok {
		go func() {
			<-ctx.Done()
			_ = c.Close()
		}()
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	var wmu sync.Mutex
	var wg sync.WaitGroup
	var imu sync.Mutex
	// A protocol-violating client may reuse an id while the first call is
	// still running. Keep every entry: delete must remove only the call's own
	// token, and a cancel must reach all duplicates.
	type inflightCall struct{ cancel context.CancelFunc }
	inflight := map[string]map[*inflightCall]struct{}{}
	defer func() {
		cancel()
		wg.Wait()
	}()
	reply := func(resp rpcResponse) {
		resp.JSONRPC = "2.0"
		b, err := json.Marshal(resp)
		if err != nil {
			return
		}
		wmu.Lock()
		defer wmu.Unlock()
		w.Write(append(b, '\n'))
	}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			reply(rpcResponse{ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		if len(msg.ID) == 0 || string(msg.ID) == "null" {
			// A notification. MCP clients cancel a long tool call with
			// {"method":"notifications/cancelled","params":{"requestId":…}};
			// cancel the matching call so the server stops its control
			// request instead of waiting for its own timeout.
			if msg.Method == "notifications/cancelled" {
				var p struct {
					RequestID json.RawMessage `json:"requestId"`
				}
				if json.Unmarshal(msg.Params, &p) == nil && len(p.RequestID) > 0 {
					imu.Lock()
					entries := make([]*inflightCall, 0, len(inflight[string(p.RequestID)]))
					for entry := range inflight[string(p.RequestID)] {
						entries = append(entries, entry)
					}
					imu.Unlock()
					for _, entry := range entries {
						entry.cancel()
					}
				}
			}
			continue
		}
		callCtx, cancelCall := context.WithCancel(ctx)
		key := string(msg.ID)
		entry := &inflightCall{cancel: cancelCall}
		imu.Lock()
		if inflight[key] == nil {
			inflight[key] = map[*inflightCall]struct{}{}
		}
		inflight[key][entry] = struct{}{}
		imu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				imu.Lock()
				set := inflight[key]
				delete(set, entry)
				if len(set) == 0 {
					delete(inflight, key)
				}
				imu.Unlock()
				cancelCall()
			}()
			result, rerr := s.handle(callCtx, msg)
			reply(rpcResponse{ID: msg.ID, Result: result, Error: rerr})
			if msg.Method == "initialize" && rerr == nil && s.OnInitialize != nil {
				s.OnInitialize()
			}
		}()
	}
	return sc.Err()
}

func (s *Server) handle(ctx context.Context, msg rpcMessage) (any, *rpcError) {
	switch msg.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(msg.Params, &p)
		version := Protocol
		if p.ProtocolVersion != "" && p.ProtocolVersion <= Protocol {
			version = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": s.Name, "version": s.Version},
			"instructions":    s.Instructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": s.Tools()}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		return s.Call(ctx, p.Name, p.Arguments), nil
	}
	return nil, &rpcError{Code: -32601, Message: "method not found: " + msg.Method}
}

// TextResult is a tools/call result with one text block.
func TextResult(text string, isError bool) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isError}
}
