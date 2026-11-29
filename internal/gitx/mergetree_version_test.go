package gitx

import (
	"context"
	"testing"
)

// resetVersionCacheForTest gives the test a fresh first-probe state; the
// production cache is process-wide and otherwise already populated by another
// test.
func resetVersionCacheForTest() {
	versionCache.Lock()
	versionCache.text, versionCache.ok = "", false
	versionCache.Unlock()
}

// TestVersionRetriesAfterCanceledProbe: the HTTP precheck passes a cancelable
// request context. A probe canceled before git answers must not be cached as
// a permanent "unsupported" answer; the same process must recover on the next
// normal request.
func TestVersionRetriesAfterCanceledProbe(t *testing.T) {
	resetVersionCacheForTest()
	t.Cleanup(resetVersionCacheForTest)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Version(canceled); err == nil {
		t.Fatal("a canceled first probe must fail")
	}
	text, err := Version(context.Background())
	if err != nil {
		t.Fatalf("version after canceled probe: %v", err)
	}
	if !mergeTreeOK(text) {
		t.Fatalf("version after canceled probe = %q, not a usable git", text)
	}
}
