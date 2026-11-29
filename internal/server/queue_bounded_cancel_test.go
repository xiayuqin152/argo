package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type cancelQueueChecks struct {
	context.Context
	cancel    context.CancelFunc
	remaining int
}

func (c *cancelQueueChecks) Err() error {
	c.remaining--
	if c.remaining == 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestQueueBoundedCancellation(t *testing.T) {
	v := boundaryQueue("中<&>", 2, 2, 2)
	before := cloneQueueView(v)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if body, err := boundedQueueBody(ctx, v, queueReadBinding{}); !errors.Is(err, context.Canceled) || len(body) != 0 {
		t.Fatal("pre-canceled queue produced a representation")
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	checks := &cancelQueueChecks{Context: ctx, cancel: cancel, remaining: 8}
	if body, err := boundedQueueBody(checks, DeliverResult{Item: &v.Items[0], Queue: v}, queueReadBinding{}); !errors.Is(err, context.Canceled) || len(body) != 0 {
		t.Fatal("queue ignored cancellation during complete-field preparation")
	}
	if !reflect.DeepEqual(before, v) || checks.remaining < -1 {
		t.Fatal("canceled work continued through later items or mutated originals")
	}
	errBody, _ := json.Marshal(map[string]any{"error": strings.Repeat("<&>", 1000), "code": "unchanged"})
	if body, err := boundedQueueError(ctx, errBody); !errors.Is(err, context.Canceled) || len(body) != 0 {
		t.Fatal("canceled error preview returned a representation")
	}
}

func TestQueueBoundedCanceledHTTPResponse(t *testing.T) {
	if isolate(t) {
		return
	}
	s, _, run := boundedQueueFixture(t)
	v := boundaryQueue("中<&>", 1, 1, 1)
	for _, mode := range []string{"before-handler", "after-handler", "during-preview", "during-error-preview"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var requestCtx context.Context = ctx
			if strings.HasPrefix(mode, "during-") {
				requestCtx = &cancelQueueChecks{Context: ctx, cancel: cancel, remaining: 8}
			}
			if mode == "before-handler" {
				cancel()
			}
			calls := 0
			handler := boundedQueueResponse(s.idempotent(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if mode == "after-handler" {
					cancel()
				}
				if mode == "during-error-preview" {
					writeError(w, 409, errors.New(strings.Repeat("<", 100<<10)))
				} else {
					writeQueueJSON(w, 200, DeliverResult{Item: &v.Items[0], Queue: v})
				}
			}))
			r := httptest.NewRequest("POST", "/api/agents/"+run+"/queue?bounded=1", nil).WithContext(requestCtx)
			r.SetPathValue("run", run)
			r.Header.Set(attemptHeader, "cancel-preview-"+mode)
			w := httptest.NewRecorder()
			handler(w, r)
			if ctx.Err() == nil || w.Body.Len() != 0 || w.Header().Get("Content-Type") != "" || mode == "before-handler" && calls != 0 || mode != "before-handler" && calls != 1 {
				t.Fatalf("canceled HTTP rendered size error/output or repeated handler: mode=%s calls=%d body=%d", mode, calls, w.Body.Len())
			}
			if mode == "during-preview" {
				// The write outcome precedes transport rendering. Losing its
				// receiver must not discard that outcome or repeat its effect.
				r = httptest.NewRequest("POST", "/api/agents/"+run+"/queue", nil)
				r.SetPathValue("run", run)
				r.Header.Set(attemptHeader, "cancel-preview-"+mode)
				w = httptest.NewRecorder()
				handler(w, r)
				var full DeliverResult
				if w.Code != 200 || calls != 1 || w.Header().Get("X-Loom-Duplicate") != "1" || json.Unmarshal(w.Body.Bytes(), &full) != nil || full.Item == nil || full.Item.Text != v.Items[0].Text {
					t.Fatal("canceled preview lost the complete immutable attempt result")
				}
			}
		})
	}
}
