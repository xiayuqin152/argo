package main

import (
	"net/http"
	"testing"
)

func TestDesktopNamespaceFollowsServeMode(t *testing.T) {
	t.Parallel()
	for _, local := range []bool{false, true} {
		name := "remote"
		if local {
			name = "local"
		}
		t.Run(name, func(t *testing.T) {
			e := newE2E(t)
			if local {
				startLocal(t, e)
			} else {
				e.startDaemon()
			}
			var hosts []struct{ ID, Kind string }
			status := e.api(http.MethodGet, "/api/hosts", nil, &hosts)
			if local {
				if status != 200 || len(hosts) != 1 || hosts[0].ID != "self" || hosts[0].Kind != "local" {
					t.Fatalf("local desktop directory: status=%d hosts=%+v", status, hosts)
				}
			} else {
				if status != 404 {
					t.Fatalf("non-local desktop directory exists: status=%d", status)
				}
				if status := e.api(http.MethodGet, "/api/hosts/register", nil, nil); status != 404 {
					t.Fatalf("non-local registration exists: status=%d", status)
				}
			}
		})
	}
}
