package server

// Queue previews are a transport representation, never new queue state.
// Keep complete immutable snapshots in the attempt cache so choosing another
// representation cannot execute a write again or replay a preview as full text.
import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"

	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/sessions"
)

const (
	queuePreviewBytes = 8 << 20
	queueFullBytes    = 16 << 20
)

type queueReadBinding struct {
	WS       string                `json:"ws"`
	Identity terminalAgentIdentity `json:"identity"`
}

func readQueueBinding(run string) (queueReadBinding, error) {
	m, err := store.ManifestReadOnly(run)
	if err != nil {
		return queueReadBinding{}, err
	}
	return queueReadBinding{WS: m.WorkspaceID, Identity: managedOrigin(m)}, nil
}

func cloneQueueItem(it queueItem) queueItem {
	it.Images = slices.Clone(it.Images)
	if it.Origin != nil {
		v := *it.Origin
		it.Origin = &v
	}
	if it.Pasted != nil {
		v := *it.Pasted
		it.Pasted = &v
	}
	if it.Target != nil {
		v := *it.Target
		it.Target = &v
	}
	if it.Native != nil {
		v := *it.Native
		it.Native = &v
	}
	return it
}

func cloneQueueView(v queueView) queueView {
	v.Items = slices.Clone(v.Items)
	for i := range v.Items {
		v.Items[i] = cloneQueueItem(v.Items[i])
	}
	v.Later = slices.Clone(v.Later)
	for i := range v.Later {
		v.Later[i] = cloneQueueItem(v.Later[i])
	}
	v.Steers = slices.Clone(v.Steers)
	v.NativeSources = slices.Clone(v.NativeSources)
	v.Sent = slices.Clone(v.Sent)
	v.SentOffsets = maps.Clone(v.SentOffsets)
	if v.PastedOut != nil {
		x := *v.PastedOut
		v.PastedOut = &x
	}
	if v.Moved != nil {
		x := *v.Moved
		v.Moved = &x
	}
	return v
}

// Only queue responses use this capture method; other idempotent routes keep
// the original encoded-body cache. Strings are immutable, so cloning pointer
// metadata and slices freezes the outcome without encoding a huge full queue.
func (r *recorder) captureQueueJSON(status int, value any) {
	if !r.noQueueClone {
		switch v := value.(type) {
		case queueView:
			value = cloneQueueView(v)
		case DeliverResult:
			v.Queue = cloneQueueView(v.Queue)
			if v.Item != nil {
				it := cloneQueueItem(*v.Item)
				v.Item = &it
			}
			value = v
		}
	}
	r.Header().Set("Content-Type", "application/json; charset=utf-8")
	r.WriteHeader(status)
	r.queueJSON = value
}

func writeQueueJSON(w http.ResponseWriter, status int, value any) {
	if capture, ok := w.(interface{ captureQueueJSON(int, any) }); ok {
		capture.captureQueueJSON(status, value)
		return
	}
	writeJSON(w, status, value)
}

// This wrapper is outside idempotency. It sees the same original outcome on
// first execution and replay, and renders it for the current request only.
func boundedQueueResponse(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query, queryErr := url.ParseQuery(r.URL.RawQuery)
		if queryErr != nil {
			fail(w, markNotSent(invalid("队列查询参数格式无效")))
			return
		}
		values, present := query["bounded"]
		if !present {
			next(w, r)
			return
		}
		if len(values) != 1 || values[0] != "1" {
			fail(w, markNotSent(invalid("队列预览仅支持一个 bounded=1")))
			return
		}
		ctx := r.Context()
		if ctx.Err() != nil {
			return
		}
		rec := &recorder{header: http.Header{}, noQueueClone: true}
		next(rec, r)
		if ctx.Err() != nil {
			return
		}
		var body []byte
		var err error
		if rec.queueJSON != nil {
			binding, bindErr := readQueueBinding(r.PathValue("run"))
			if bindErr == nil {
				body, err = boundedQueueBody(ctx, rec.queueJSON, binding)
			} else {
				// Preserve an actual storage/not-found error rather than label
				// it as a response size problem after a concurrent run removal.
				rec = &recorder{header: http.Header{}}
				queueFail(rec, bindErr)
				body, err = boundedQueueError(ctx, rec.body.Bytes())
			}
		} else {
			body, err = boundedQueueError(ctx, rec.body.Bytes())
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			writeQueueSizeError(w, "queue_response_too_large", queuePreviewBytes)
			return
		}
		replayOutcome(w, rec.status, rec.header, body, false, nil)
	}
}

type queuePreviewItem struct {
	queueItem
	TruncatedFields []string `json:"truncatedFields,omitempty"`
}

type queuePreviewView struct {
	queueView
	queueReadBinding
	Items           []queuePreviewItem `json:"items"`
	Later           []queuePreviewItem `json:"later"`
	TruncatedFields []string           `json:"truncatedFields,omitempty"`
}

type queuePreviewResult struct {
	DeliverResult
	Item            *queuePreviewItem `json:"item,omitempty"`
	Queue           queuePreviewView  `json:"queue"`
	TruncatedFields []string          `json:"truncatedFields,omitempty"`
	Bounded         bool              `json:"bounded"`
	ByteLimit       int               `json:"byteLimit"`
}

type queuePreviewText struct {
	prepared *sessions.BoundedJSONText
	text     string
	cut      bool
	cap      int
}

// Prepare each distinct display string once per response, even when a smaller
// cap is needed. Repeated fields also reuse the current cap's preview. Entries
// and attempt identities are never deduplicated.
type queuePreviewStrings struct {
	ctx    context.Context
	err    error
	cap    int
	values map[string]*queuePreviewText
}

func newQueuePreviewStrings(ctx context.Context) *queuePreviewStrings {
	return &queuePreviewStrings{ctx: ctx}
}

func previewQueueString(s *string, field string, fields *[]string, preview *queuePreviewStrings) {
	if preview.err != nil {
		return
	}
	if preview.err = preview.ctx.Err(); preview.err != nil {
		return
	}
	// Every byte JSON-encodes to at most 6 bytes (\uXXXX), plus 2 quotes.
	if preview.cap >= 2 && len(*s) <= (preview.cap-2)/6 {
		return
	}
	if preview.values == nil {
		preview.values = map[string]*queuePreviewText{}
	}
	value, found := preview.values[*s]
	if !found {
		value = &queuePreviewText{prepared: sessions.NewBoundedJSONText(*s)}
		preview.values[*s] = value
	}
	if value.cap != preview.cap {
		value.text, value.cut, preview.err = value.prepared.Bound(preview.ctx, preview.cap)
		if preview.err != nil {
			return
		}
		value.cap = preview.cap
	}
	text, cut := value.text, value.cut
	if cut {
		*s = text
		*fields = append(*fields, field)
	}
}

func previewQueueItem(it queueItem, preview *queuePreviewStrings) queuePreviewItem {
	v := queuePreviewItem{queueItem: cloneQueueItem(it)}
	clip := func(s *string, field string) { previewQueueString(s, field, &v.TruncatedFields, preview) }
	clip(&v.Text, "text")
	var imageTruncated []string
	for i := range v.Images {
		previewQueueString(&v.Images[i], "images", &imageTruncated, preview)
	}
	if len(imageTruncated) > 0 {
		v.TruncatedFields = append(v.TruncatedFields, "images")
	}
	clip(&v.Source, "source")
	clip(&v.DeliveryUnknown, "deliveryUnknown")
	if v.Native != nil {
		clip(&v.Native.Note, "native.note")
	}
	if v.Origin != nil {
		clip(&v.Origin.Label, "origin.label")
		clip(&v.Origin.Why, "origin.why")
	}
	if v.Pasted != nil {
		clip(&v.Pasted.Placeholder, "pasted.placeholder")
	}
	return v
}

func previewQueueView(v queueView, binding queueReadBinding, preview *queuePreviewStrings) queuePreviewView {
	base := v
	base.Items, base.Later = nil, nil
	base.Sent = slices.Clone(v.Sent)
	base.SentOffsets = maps.Clone(v.SentOffsets)
	if base.PastedOut != nil {
		x := *base.PastedOut
		base.PastedOut = &x
	}
	out := queuePreviewView{queueView: base, queueReadBinding: binding,
		Items: make([]queuePreviewItem, len(v.Items)), Later: make([]queuePreviewItem, len(v.Later))}
	for i, it := range v.Items {
		out.Items[i] = previewQueueItem(it, preview)
		if preview.err != nil {
			return out
		}
	}
	for i, it := range v.Later {
		out.Later[i] = previewQueueItem(it, preview)
		if preview.err != nil {
			return out
		}
	}
	clip := func(s *string, field string) { previewQueueString(s, field, &out.TruncatedFields, preview) }
	clip(&out.Hold, "hold")
	clip(&out.Notice, "notice")
	clip(&out.LaterError, "laterError")
	clip(&out.NativeSourcesError, "nativeSourcesError")
	if out.PastedOut != nil {
		clip(&out.PastedOut.Text, "pastedOut.text")
	}
	return out
}

var errQueueRepresentationSize = errors.New("queue representation exceeds byte budget")

func boundedQueueBody(ctx context.Context, value any, binding queueReadBinding) ([]byte, error) {
	preview := newQueuePreviewStrings(ctx)
	for cap := 32 << 10; cap >= 8; cap /= 2 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		preview.cap = cap
		var wire any
		switch v := value.(type) {
		case queueView:
			wire = struct {
				queuePreviewView
				Bounded   bool `json:"bounded"`
				ByteLimit int  `json:"byteLimit"`
			}{previewQueueView(v, binding, preview), true, queuePreviewBytes}
		case DeliverResult:
			out := queuePreviewResult{DeliverResult: v, Queue: previewQueueView(v.Queue, binding, preview), Bounded: true, ByteLimit: queuePreviewBytes}
			if v.Item != nil {
				it := previewQueueItem(*v.Item, preview)
				out.Item = &it
			}
			previewQueueString(&out.Note, "note", &out.TruncatedFields, preview)
			wire = out
		default:
			return nil, errors.New("unsupported queue response")
		}
		if preview.err != nil {
			return nil, preview.err
		}
		body, err := json.Marshal(wire)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(body)+1 < queuePreviewBytes {
			return append(body, '\n'), nil
		}
	}
	return nil, errQueueRepresentationSize
}

func boundedQueueError(ctx context.Context, body []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	var truncated []string
	preview := newQueuePreviewStrings(ctx)
	preview.cap = 32 << 10
	for _, name := range []string{"error", "detail"} {
		var text string
		if raw := fields[name]; raw != nil && json.Unmarshal(raw, &text) == nil {
			previewQueueString(&text, name, &truncated, preview)
			fields[name], _ = json.Marshal(text)
		}
	}
	if preview.err != nil {
		return nil, preview.err
	}
	if len(truncated) > 0 {
		fields["truncatedFields"], _ = json.Marshal(truncated)
	}
	fields["bounded"] = json.RawMessage("true")
	fields["byteLimit"] = json.RawMessage("8388608")
	out, err := json.Marshal(fields)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err == nil && len(out)+1 >= queuePreviewBytes {
		err = errQueueRepresentationSize
	}
	return append(out, '\n'), err
}

func writeQueueSizeError(w http.ResponseWriter, code string, limit int) {
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"error": "队列响应的身份或元数据超过读取上限；原文保留在主机，请勿重新发送", "code": code,
		"bounded": code == "queue_response_too_large", "byteLimit": limit,
	})
}

type queueItemView struct {
	Run string `json:"run"`
	queueReadBinding
	State state.State `json:"state"`
	Ended bool        `json:"ended"`
	Later bool        `json:"later"`
	Item  queueItem   `json:"item"`
}

func (s *Server) getQueueItem(w http.ResponseWriter, r *http.Request) {
	query, queryErr := url.ParseQuery(r.URL.RawQuery)
	if queryErr != nil {
		fail(w, markNotSent(invalid("队列查询参数格式无效")))
		return
	}
	if query.Has("bounded") {
		fail(w, markNotSent(invalid("单条队列读取始终返回全文，不支持 bounded")))
		return
	}
	run, id := r.PathValue("run"), r.PathValue("id")
	ctx := r.Context()
	q, target, _ := s.lockRequestQueue(w, r)
	if q == nil {
		return
	}
	defer s.queue.releaseContext(ctx, run, q)
	v := queueItemView{Run: run, State: target.view.State, Ended: target.info.ID == "" || !target.info.Alive}
	if i := indexOf(q.doc.Items, id); i >= 0 {
		v.Item = cloneQueueItem(q.doc.Items[i])
	} else if i := indexOf(q.later, id); i >= 0 {
		v.Item, v.Later = cloneQueueItem(q.later[i]), true
	}
	laterErr := q.laterErr
	q.mu.Unlock()
	var err error
	v.queueReadBinding, err = readQueueBinding(run)
	if err != nil {
		queueFail(w, err)
		return
	}
	if v.Item.ID == "" {
		if laterErr != "" {
			queueFail(w, errHeld{laterErr})
		} else {
			writeError(w, http.StatusNotFound, errNoItem)
		}
		return
	}
	body, err := json.Marshal(v)
	if err != nil {
		queueFail(w, err)
		return
	}
	if len(body)+1 >= queueFullBytes {
		writeQueueSizeError(w, "queue_item_too_large", queueFullBytes)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(append(body, '\n')) //nolint:errcheck
}
