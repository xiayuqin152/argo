package hostres

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
)

// FT47-01: the disk numbers are those of the filesystems Argo and its
// Agents write to (the state directory, the temporary directory and every
// project root), one entry per device, not just `/`. A device whose free
// space is under lowShare of it or under lowBytes is Low: the status bar
// colours it whatever its percentage.
const (
	lowShare = 0.05
	lowBytes = 5 << 30
)

// DiskUse is one path whose filesystem matters, and what it is.
type DiskUse struct {
	Path string
	Role string // 状态目录, 临时目录, 仓库
}

// fsStat is one filesystem as seen from a path.
type fsStat struct {
	dev                uint64
	mount              string
	total, used, avail uint64
}

func low(s fsStat) bool {
	return s.avail < lowBytes || float64(s.avail) < lowShare*float64(s.used+s.avail)
}

// readDisks stats every use, merges the uses on one device and orders the
// devices low first, then by free share: the first is the single reading.
// A path that cannot be read is listed in problems instead of disappearing.
// With nothing to look at, the root filesystem is the answer.
func readDisks(uses []DiskUse, stat func(string) (fsStat, error)) (disks []Disk, problems []string) {
	if len(uses) == 0 {
		uses = []DiskUse{{Path: "/", Role: "根目录"}}
	}
	type acc struct {
		st    fsStat
		roles []string
		repos int
		seen  map[string]bool
	}
	byDev := map[uint64]*acc{}
	var order []uint64
	for _, u := range uses {
		st, err := stat(u.Path)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s %s：%v", u.Role, u.Path, err))
			continue
		}
		a := byDev[st.dev]
		if a == nil {
			a = &acc{st: st, seen: map[string]bool{}}
			byDev[st.dev] = a
			order = append(order, st.dev)
		}
		key := u.Role + "\x00" + filepath.Clean(u.Path)
		if a.seen[key] {
			continue
		}
		a.seen[key] = true
		if u.Role == "仓库" {
			a.repos++
		} else {
			a.roles = append(a.roles, u.Role)
		}
	}
	for _, dev := range order {
		a := byDev[dev]
		users := append([]string{}, a.roles...)
		if a.repos > 0 {
			users = append(users, fmt.Sprintf("%d 个仓库", a.repos))
		}
		disks = append(disks, Disk{
			Path: a.st.mount, TotalBytes: a.st.total, UsedBytes: a.st.used, AvailableBytes: a.st.avail,
			UsedPercent: percent(a.st.used, a.st.used+a.st.avail), Users: users, Low: low(a.st),
		})
	}
	freeShare := func(d Disk) float64 {
		if d.UsedBytes+d.AvailableBytes == 0 {
			return 1
		}
		return float64(d.AvailableBytes) / float64(d.UsedBytes+d.AvailableBytes)
	}
	sort.SliceStable(disks, func(i, j int) bool {
		if disks[i].Low != disks[j].Low {
			return disks[i].Low
		}
		return freeShare(disks[i]) < freeShare(disks[j])
	})
	return disks, problems
}

// statFS is the filesystem of path with df's arithmetic (used = blocks −
// free, available = what an unprivileged writer can use). Symlinks are
// followed; the mount point is the highest directory above the real path on
// the same device.
func statFS(path string) (fsStat, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fsStat{}, err
	}
	var sfs syscall.Statfs_t
	if err := syscall.Statfs(real, &sfs); err != nil {
		return fsStat{}, err
	}
	dev, err := devOf(real)
	if err != nil {
		return fsStat{}, err
	}
	mount := real
	for {
		parent := filepath.Dir(mount)
		if parent == mount {
			break
		}
		if d, err := devOf(parent); err != nil || d != dev {
			break
		}
		mount = parent
	}
	bsize := uint64(sfs.Bsize)
	return fsStat{
		dev: dev, mount: mount,
		total: uint64(sfs.Blocks) * bsize,
		used:  (uint64(sfs.Blocks) - uint64(sfs.Bfree)) * bsize,
		avail: uint64(sfs.Bavail) * bsize,
	}, nil
}

func devOf(path string) (uint64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("%s：没有设备号", path)
	}
	return uint64(st.Dev), nil
}
