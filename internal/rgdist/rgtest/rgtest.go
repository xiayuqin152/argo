// Package rgtest is for tests that run the real ripgrep.
package rgtest

import (
	"os"
	"testing"

	"loom/internal/rgdist"
	"loom/internal/testisolate"
)

// startHome is the real home directory, read before any test points HOME at
// a temporary one.
var startHome, _ = os.UserHomeDir()

// Require returns the ripgrep binary (PATH, then ~/.local/bin/rg like the
// product) and fails the test when there is none. Skipping would turn every
// test that needs rg into a silent pass on a machine without it. Call it
// (the install location is looked up under the home directory the test
// process started with, so a test that already moved HOME still finds it).
// Test processes run with a PATH of system tools only, so the developer's rg
// comes from testisolate.RipgrepPath, found before that PATH was cut.
func Require(t testing.TB) string {
	t.Helper()
	p := testisolate.RipgrepPath()
	if p == "" {
		p = rgdist.FindIn(startHome)
	}
	if p == "" {
		t.Fatal("需要 ripgrep（rg）：PATH 和 ~/.local/bin/rg 里都没有。安装方法：运行 `argo setup`（或 `argo rg`）安装到 ~/.local/bin/rg，" +
			"或自行安装 rg 并把它放进 PATH；然后重新运行测试")
	}
	return p
}
