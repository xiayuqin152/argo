package server

import (
	"net/http"
	"testing"

	"loom/internal/usagestats"
)

func TestAttentionIncludesUpstreamBurst(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.s.UpstreamAttention = func() *usagestats.UpstreamBurst {
		return &usagestats.UpstreamBurst{Kind: "no_eligible_upstream", Sessions: 3, Errors: 6, Text: "近 10 分钟 3 个会话遇到上游 503（no eligible upstream account）（6 次）"}
	}
	var out struct {
		Upstream *usagestats.UpstreamBurst `json:"upstream"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &out)
	if out.Upstream == nil || out.Upstream.Sessions != 3 || out.Upstream.Errors != 6 || out.Upstream.Text == "" {
		t.Fatalf("upstream attention: %+v", out.Upstream)
	}
}
