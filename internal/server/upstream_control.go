package server

import (
	"bytes"
	"context"
	"encoding/json"

	"loom/internal/control"
	"loom/internal/usagestats"
)

// RegisterTaskUpstreamGateControl adds the read-only task.upstream-gate method
// to the control socket so task admission, automatic/confirmed checks, and
// restricted Agents/tasks below full autonomy can query the passive upstream
// gate status without calling cli.request.
func RegisterTaskUpstreamGateControl(c *control.Server, read func() (usagestats.UpstreamGateResponse, error)) {
	c.Handle("task.upstream-gate", func(ctx context.Context, req control.Request) (any, error) {
		trimmed := bytes.TrimSpace(req.Params)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(trimmed, &obj); err != nil || len(obj) > 0 {
				return nil, &control.Error{Msg: "参数无效：task.upstream-gate 不接受请求参数", Code: control.CodeUsage}
			}
		}
		if read == nil {
			return nil, &control.Error{Msg: "Argo 尚未就绪", Code: control.CodeFailed}
		}
		gate, err := read()
		if err != nil {
			return nil, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
		}
		return gate, nil
	})
}
