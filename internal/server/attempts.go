package server

// Client-numbered writes (FT37-01). A page sends one whole message — the
// composer's 「发送」/「重试」, a quick command, an answer — with an
// `X-Loom-Attempt` id it keeps for that message. When the response was lost
// on a flaky link the page retries with the same id, and loomd answers with
// the first outcome instead of typing the message a second time. Keep 2xx
// and explicit partial or uncertain writes. Pre-write refusals can retry.
// Queue writes also consult their durable per-item binding: a 500 may
// follow input and must not replay it. A request arriving while the first
// one still runs waits for it. This response cache lives in memory for
// attemptTTL; queue bindings survive a daemon restart.

import (
	"bytes"
	"errors"
	"net/http"
	"regexp"
	"sync"
	"time"
)

const (
	attemptHeader = "X-Loom-Attempt"
	attemptTTL    = 10 * time.Minute
	attemptMax    = 1024
)

var attemptPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

type attemptOutcome struct {
	status      int
	header      http.Header
	body        []byte
	fingerprint string // normalized queue semantics, checked even while waiting
	queueJSON   any    // complete queue snapshot, rendered per request on replay
	at          time.Time
	done        chan struct{} // closed once the first request finished
}

type attemptCache struct {
	mu  sync.Mutex
	m   map[string]*attemptOutcome
	now func() time.Time
}

func newAttemptCache() *attemptCache {
	return &attemptCache{m: map[string]*attemptOutcome{}, now: time.Now}
}

// recorder captures what a handler writes so a later duplicate can replay it.
type recorder struct {
	header       http.Header
	status       int
	body         bytes.Buffer
	keepAttempt  bool // repeating the input could duplicate a partial write
	queueJSON    any
	noQueueClone bool
}

// Preserve a non-2xx receipt only when repeating the request could type twice.
func keepAttempt(w http.ResponseWriter) {
	if rec, ok := w.(*recorder); ok {
		rec.keepAttempt = true
	}
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }
func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

// idempotent wraps a write handler with the attempt id rule. Requests
// without the header behave exactly as before.
func (s *Server) idempotent(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(attemptHeader)
		if id == "" {
			next(w, r)
			return
		}
		if !attemptPattern.MatchString(id) {
			fail(w, markNotSent(invalid("%s 只能是 8–64 个字母、数字、- 或 _", attemptHeader)))
			return
		}
		key := r.Method + " " + r.URL.Path + " " + id
		fingerprint := ""
		if req := queueRequest(r); req != nil && req.Metadata != nil {
			key, fingerprint = req.Metadata.Key, req.Metadata.Fingerprint
		}
		c := s.attempts
		for {
			c.mu.Lock()
			c.expire()
			o := c.m[key]
			if o == nil {
				o = &attemptOutcome{done: make(chan struct{}), fingerprint: fingerprint}
				c.m[key] = o
				c.mu.Unlock()
				rec := &recorder{header: http.Header{}}
				next(rec, r)
				canceled := rec.status == 0 && r.Context().Err() != nil
				if rec.status == 0 && !canceled {
					rec.status = http.StatusOK
				}
				c.mu.Lock()
				if rec.status/100 == 2 || rec.keepAttempt {
					o.status, o.header, o.body, o.at = rec.status, rec.header, rec.body.Bytes(), c.now()
					o.queueJSON = rec.queueJSON
				} else {
					delete(c.m, key) // queue retries recheck their durable input claim
				}
				close(o.done)
				c.mu.Unlock()
				if canceled {
					return // queue retries recover the actual durable receipt
				}
				replayOutcome(w, rec.status, rec.header, rec.body.Bytes(), false, rec.queueJSON)
				return
			}
			if o.fingerprint != fingerprint {
				c.mu.Unlock()
				queueFail(w, markNotSent(errHeld{"同一 X-Loom-Attempt 的消息内容或投递参数已改变，没有写入"}))
				return
			}
			c.mu.Unlock()
			select {
			case <-o.done:
			case <-r.Context().Done():
				fail(w, errors.New("请求已取消"))
				return
			}
			// o.status, o.header, o.body and o.queueJSON are written before
			// close(o.done) and never mutated afterwards. Check o.status directly
			// so a cache eviction in c.expire() cannot make a waiter re-execute a
			// completed write. Only retained outcomes have a nonzero status.
			if o.status != 0 {
				if s.replayQueueAttempt(w, r) {
					return
				}
				replayOutcome(w, o.status, o.header, o.body, true, o.queueJSON)
				return
			}
			// The first one failed and was forgotten: this request is the retry.
		}
	}
}

func replayOutcome(w http.ResponseWriter, status int, header http.Header, body []byte, duplicate bool, queueJSON any) {
	for k, v := range header {
		w.Header()[k] = v
	}
	if duplicate {
		w.Header().Set("X-Loom-Duplicate", "1")
	}
	if queueJSON != nil {
		writeQueueJSON(w, status, queueJSON)
		return
	}
	w.WriteHeader(status)
	w.Write(body) //nolint:errcheck
}

// expire drops outcomes older than attemptTTL and, past attemptMax, the
// oldest finished ones; c.mu is held.
func (c *attemptCache) expire() {
	now := c.now()
	for k, o := range c.m {
		if !o.at.IsZero() && now.Sub(o.at) > attemptTTL {
			delete(c.m, k)
		}
	}
	for len(c.m) > attemptMax {
		var oldest string
		var at time.Time
		for k, o := range c.m {
			if !o.at.IsZero() && (oldest == "" || o.at.Before(at)) {
				oldest, at = k, o.at
			}
		}
		if oldest == "" {
			return
		}
		delete(c.m, oldest)
	}
}
