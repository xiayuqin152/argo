package model

import (
	"testing"
	"time"
)

// A snapshot's clone keeps its own SCM builds and lanes (FT108-01,
// FT143-02): SetSCMResult and AddLanes change the slices in place, so a
// shared backing array would rewrite a snapshot already handed out.
func TestCloneOwnsSCMBuildsAndLanes(t *testing.T) {
	t.Parallel()
	a := Agent{}
	a.AddSCMBuilds("c1", time.Unix(0, 0), []SCMBuild{{Repo: "ad/a", Branch: "f", Type: "test"}})
	a.AddLanes([]LaneUse{{Env: "ppe_x"}, {Env: "ppe_y"}})
	c := a.Clone()
	a.SetSCMResult("c1", SCMSubmitted, "1.0.0.1")
	a.AddLanes([]LaneUse{{Env: "ppe_x"}})
	if c.SCMBuilds[0].Result != "" || c.SCMBuilds[0].Version != "" || c.Lanes[0].Env != "ppe_x" || c.Lanes[1].Env != "ppe_y" {
		t.Fatalf("clone changed with the original: %+v %+v", c.SCMBuilds, c.Lanes)
	}
}
