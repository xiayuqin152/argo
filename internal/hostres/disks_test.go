package hostres

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FT47-01: the disks that matter are the ones Argo and its Agents write to,
// one entry per device, each saying who is on it; the first (the single
// reading) is the one with the least room.
func TestDisksAreTheDevicesArgoWritesTo(t *testing.T) {
	const GiB = 1 << 30
	mounts := map[string]fsStat{
		"/":         {dev: 1, mount: "/", total: 1000 * GiB, used: 730 * GiB, avail: 270 * GiB},
		"/srv/data": {dev: 2, mount: "/srv/data", total: 3000 * GiB, used: 2990 * GiB, avail: 3 * GiB}, // < 5 GiB left
		"/big":      {dev: 3, mount: "/big", total: 100000 * GiB, used: 96000 * GiB, avail: 4000 * GiB}, // < 5 % left
		"/half":     {dev: 4, mount: "/half", total: 1000 * GiB, used: 900 * GiB, avail: 100 * GiB},     // 10 % left: before / (27 %)
	}
	stat := func(p string) (fsStat, error) {
		if strings.HasPrefix(p, "/gone") {
			return fsStat{}, fmt.Errorf("no such file or directory")
		}
		for _, m := range []string{"/srv/data", "/big", "/half"} {
			if p == m || strings.HasPrefix(p, m+"/") {
				return mounts[m], nil
			}
		}
		return mounts["/"], nil
	}
	disks, problems := readDisks([]DiskUse{
		{Path: "/home/u/.local/state/loom", Role: "状态目录"},
		{Path: "/tmp", Role: "临时目录"},
		{Path: "/srv/data/repos/a", Role: "仓库"},
		{Path: "/srv/data/repos/b", Role: "仓库"},
		{Path: "/srv/data/repos/b", Role: "仓库"}, // the same root twice counts once
		{Path: "/big/repo", Role: "仓库"},
		{Path: "/half/cache", Role: "仓库"},
		{Path: "/gone/repo", Role: "仓库"},
	}, stat)
	got := []string{}
	for _, d := range disks {
		got = append(got, fmt.Sprintf("%s %v %v low=%v", d.Path, d.Users, d.UsedPercent, d.Low))
	}
	want := []string{
		"/srv/data [2 个仓库] 99.9 low=true",
		"/big [1 个仓库] 96 low=true",
		"/half [1 个仓库] 90 low=false",
		"/ [状态目录 临时目录] 73 low=false",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("disks\n got %v\nwant %v", got, want)
	}
	if fmt.Sprint(problems) != "[仓库 /gone/repo：no such file or directory]" {
		t.Fatalf("an unreadable root is named, not dropped: %v", problems)
	}
	// Nothing to look at (no state dir, no repos): the root filesystem.
	if d, _ := readDisks(nil, stat); len(d) != 1 || d[0].Path != "/" {
		t.Fatalf("default: %+v", d)
	}
}

// The real stat: a root reached through a symlink is on its target's
// device and merges with the other path on it; the mount point is a real
// directory above both.
func TestRealStatFollowsSymlinksToTheirDevice(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "via-link[1]*?")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	disks, problems := readDisks([]DiskUse{{Path: dir, Role: "临时目录"}, {Path: link, Role: "仓库"}}, statFS)
	if len(problems) != 0 || len(disks) != 1 || fmt.Sprint(disks[0].Users) != "[临时目录 1 个仓库]" || disks[0].TotalBytes == 0 {
		t.Fatalf("%+v %v", disks, problems)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if fi, err := os.Stat(disks[0].Path); err != nil || !fi.IsDir() || !strings.HasPrefix(real, disks[0].Path) {
		t.Fatalf("mount point %q for %q: %v", disks[0].Path, real, err)
	}
}
