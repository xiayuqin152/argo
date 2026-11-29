package desktop

import (
	"bytes"
	"io"
	"net/http"
	"sort"
	"testing"
	"time"
)

// MeasureLoopbackHostRouting is test-only support for the external benchmark
// that supplies a real server.Handler (importing server here would form a
// cycle). It measures full response latency excluding setup and warm-up.
func MeasureLoopbackHostRouting(b *testing.B, leaf http.Handler) {
	for _, mode := range []string{"direct", "proxy_reuse", "proxy_no_reuse"} {
		b.Run(mode, func(b *testing.B) {
			h := newHarness(b, Options{})
			h.bindLocal()
			a := upstream(b, tokenA, leaf.ServeHTTP)
			h.bind(hostA, a.URL, tokenA)
			if mode == "proxy_no_reuse" {
				h.d.mu.Lock()
				h.d.hosts[hostA].transport.DisableKeepAlives = true
				h.d.mu.Unlock()
			}
			for _, method := range []string{"GET", "POST"} {
				b.Run(method, func(b *testing.B) {
					target, token := h.srv.URL+prefix+"/"+hostA, mainToken
					if mode == "direct" {
						target, token = a.URL+"/api", tokenA
					}
					path := "/health"
					var body []byte
					if method == "POST" {
						path, body = "/echo", []byte(`{"message":"small post","value":1}`)
					}
					request := func() {
						r, err := http.NewRequestWithContext(h.ctx, method, target+path, bytes.NewReader(body))
						if err != nil {
							b.Fatal(err)
						}
						r.Header.Set("Authorization", "Bearer "+token)
						r.Header.Set("Content-Type", "application/json")
						resp, err := h.client.Do(r)
						if err != nil {
							b.Fatal(err)
						}
						got, err := io.ReadAll(resp.Body)
						resp.Body.Close()
						if err != nil || resp.StatusCode != 200 || (method == "POST" && !bytes.Equal(body, got)) {
							b.Fatalf("benchmark response: status=%d body=%q error=%v", resp.StatusCode, got, err)
						}
					}
					for i := 0; i < 20; i++ {
						request()
					}
					samples := make([]time.Duration, b.N)
					b.ResetTimer()
					for i := range samples {
						start := time.Now()
						request()
						samples[i] = time.Since(start)
					}
					b.StopTimer()
					sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
					b.ReportMetric(float64(samples[(len(samples)*50+99)/100-1].Nanoseconds()), "p50-ns")
					b.ReportMetric(float64(samples[(len(samples)*95+99)/100-1].Nanoseconds()), "p95-ns")
				})
			}
		})
	}
}
