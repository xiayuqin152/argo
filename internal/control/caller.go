package control

import "context"

// Caller identifies the CLI even when a handler calls another feature in
// process (for example channel -> mac). It never carries request contents.
type Caller struct {
	Run      string
	Terminal string
	Session  string
	TaskRun  string
}

type callerKey struct{}

// WithCaller preserves a verified CLI identity when an HTTP adapter dispatches
// an approved request through another in-process feature.
func WithCaller(ctx context.Context, caller Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

func withCaller(ctx context.Context, req Request) context.Context {
	return context.WithValue(ctx, callerKey{}, Caller{Run: req.Run, Terminal: req.Terminal, Session: req.Session, TaskRun: req.TaskRun})
}

// CallerFromContext returns the caller of the current control request.
// Background work has an empty caller.
func CallerFromContext(ctx context.Context) Caller {
	caller, _ := ctx.Value(callerKey{}).(Caller)
	return caller
}
