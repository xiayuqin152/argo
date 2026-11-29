package loginenv

import (
	"os"
	"reflect"
	"testing"
	"time"
)

func TestPeekNeverRefreshes(t *testing.T) {
	for _, state := range []string{"cold", "stale", "last-capture-failed"} {
		t.Run(state, func(t *testing.T) {
			checks, callbacks := 0, 0
			s := &Snapshot{Shell: "/nonexistent-fixture-shell", Exe: "/nonexistent-fixture-loomd", at: time.Now().Add(-time.Hour)}
			s.now = func() time.Time { checks++; return time.Now() }
			s.OnEnv = func([]string) { callbacks++ }
			if state != "cold" {
				s.last = []string{"PATH=/fixture/bin", "PRIVATE_ENV=not-for-preview"}
			}
			if state == "last-capture-failed" {
				s.err = os.ErrPermission
			}
			before := os.Getenv("PATH")
			for range 3 {
				env, ok := s.Peek()
				if ok != (state != "cold") || !reflect.DeepEqual(env, s.last) {
					t.Fatalf("snapshot: %v %v", env, ok)
				}
				if ok {
					env[0] = "PATH=caller-mutation"
				}
			}
			if checks != 0 || callbacks != 0 || s.running != nil || os.Getenv("PATH") != before || (s.last != nil && s.last[0] != "PATH=/fixture/bin") {
				t.Fatalf("Peek changed state: refresh checks=%d OnEnv=%d", checks, callbacks)
			}
			t.Log("3 reads: refresh checks=0, OnEnv calls=0, PATH mutations=0")
		})
	}
}
