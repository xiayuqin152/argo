package vscode

import (
	"context"
	"errors"
)

// extRequest forwards one loom-bridge extension request to Options.ExtCall with
// the window's workspace roots.
func (h *hub) extRequest(w *extWindow, msg extMsg) (any, error) {
	if h.m.opts.ExtCall == nil {
		return nil, errors.New("扩展不可用")
	}
	caller := h.callerOf(w)
	if len(caller.Roots) == 0 {
		return nil, errors.New("该窗口不属于 Argo 工作区")
	}
	ctx, cancel := context.WithTimeout(context.Background(), reviewTimeout)
	defer cancel()
	return h.m.opts.ExtCall(ctx, msg.Ext, msg.Method, msg.Params, caller.Roots)
}
