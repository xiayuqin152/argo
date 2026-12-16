package providers

import (
	"cmp"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"loom/internal/paths"

	"golang.org/x/sys/unix"
)

type TaskDiskUsage struct {
	Records           TaskDiskGroup `json:"records"`
	Worktrees         TaskDiskGroup `json:"worktrees"`
	UnreadableRecords int           `json:"unreadable_records"`
}

type TaskDiskGroup struct {
	Items       []TaskDiskItem `json:"items"`
	Bytes       int64          `json:"bytes"`
	ActiveBytes int64          `json:"active_bytes"`
	EndedBytes  int64          `json:"ended_bytes"`
	Unavailable int            `json:"unavailable"`
}

type TaskDiskItem struct {
	Path    string   `json:"path"`
	IDs     []string `json:"ids"` // one execution per record, possibly many per checkout
	Active  bool     `json:"active"`
	Adopted bool     `json:"adopted,omitempty"`
	Bytes   *int64   `json:"bytes"`
	Error   string   `json:"error,omitempty"`
}

// ReadTaskDiskUsage is a synchronous, explicit inventory. Use the saved run
// literally so selection needs no session, transcript or native home lookup.
func ReadTaskDiskUsage(run string) (TaskDiskUsage, error) {
	var usage TaskDiskUsage
	usage.Records.Items, usage.Worktrees.Items = []TaskDiskItem{}, []TaskDiskItem{}
	path, err := TasksDir()
	if err != nil {
		return usage, err
	}
	// HOME and the configured state root can be aliases (including /home
	// and /var on macOS). Resolve those trusted prefixes once. Never resolve
	// links from task metadata or entries found under either inventory root.
	home := filepath.Clean(os.Getenv("HOME"))
	realHome := paths.Canonical(home)
	resolveHome := func(name string) string {
		if filepath.IsAbs(home) && home != realHome && strings.HasPrefix(name, home+"/") {
			return realHome + name[len(home):]
		}
		return name
	}
	path = resolveHome(path)
	if state := os.Getenv("XDG_STATE_HOME"); state != "" {
		state = resolveHome(filepath.Clean(state))
		path = paths.Canonical(state) + strings.TrimPrefix(path, state)
	}
	root, err := openDiskDir(nil, path)
	if errors.Is(err, os.ErrNotExist) {
		return usage, nil
	}
	if err != nil {
		return usage, err
	}
	defer root.Close()
	entries, err := root.ReadDir(-1)
	if err != nil {
		return usage, err
	}
	trees := make(map[string]*TaskDiskItem)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		t, err := usage.Records.readRecord(root, entry.Name(), run)
		if errors.Is(err, os.ErrNotExist) {
			continue // directory prepared before atomic metadata publication
		}
		if err != nil {
			usage.UnreadableRecords++
			continue
		}
		w := t.Worktree
		if w == nil || w.RemovedAt != nil {
			continue
		}
		// Do not clean away a possible symlink before "..". The no-follow
		// walker rejects parent components instead of opening another path.
		key := resolveHome(w.Path)
		if !strings.Contains(key+"/", "/../") {
			key = filepath.Clean(key)
		}
		if trees[key] == nil {
			trees[key] = &TaskDiskItem{Path: key}
		}
		tree := trees[key]
		tree.IDs = append(tree.IDs, t.ID)
		tree.Active = tree.Active || !t.Ended()
		tree.Adopted = tree.Adopted || w.Adopted
	}
	for _, tree := range trees {
		slices.Sort(tree.IDs)
		n, err := worktreeDiskBytes(tree.Path)
		usage.Worktrees.add(*tree, n, err)
	}
	usage.Records.sort()
	usage.Worktrees.sort()
	return usage, nil
}

func (g *TaskDiskGroup) sort() {
	size := func(item TaskDiskItem) int64 {
		if item.Bytes == nil {
			return -1
		}
		return *item.Bytes
	}
	slices.SortFunc(g.Items, func(a, b TaskDiskItem) int {
		return cmp.Or(cmp.Compare(size(b), size(a)), cmp.Compare(a.Path, b.Path))
	})
}

func (g *TaskDiskGroup) add(item TaskDiskItem, size int64, err error) {
	if err != nil {
		g.Unavailable++
		item.Error = err.Error()
	} else {
		item.Bytes = &size
		g.Bytes += size
		if item.Active {
			g.ActiveBytes += size
		} else {
			g.EndedBytes += size
		}
	}
	g.Items = append(g.Items, item)
}

// Open absolute roots one component at a time. Descendants are single names
// relative to an already checked directory, including during concurrent writes.
func openDiskDir(parent *os.File, name string) (*os.File, error) {
	var fd int
	var err error
	if parent == nil {
		if !filepath.IsAbs(name) || name == "/" {
			return nil, errors.New("无效目录")
		}
		fd, err = openDirNoFollow("/")
		if err == nil {
			fd, err = walkSubdirsNoFollow(fd, strings.Split(name, "/"))
		}
	} else {
		fd, err = unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), name)
	if err := diskOwner(dir); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func diskOwner(f *os.File) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if st.Uid != uint32(os.Getuid()) {
		return os.ErrPermission
	}
	return nil
}

func (g *TaskDiskGroup) readRecord(root *os.File, id, run string) (TaskMeta, error) {
	dir, err := openDiskDir(root, id)
	if err != nil {
		return TaskMeta{}, err
	}
	defer dir.Close()
	path := filepath.Join(root.Name(), id, "meta.json")
	f, err := openRegularAt(int(dir.Fd()), "meta.json", os.O_RDONLY, 0, path)
	if err != nil {
		return TaskMeta{}, err
	}
	defer f.Close()
	if err := diskOwner(f); err != nil {
		return TaskMeta{}, err
	}
	doc, err := taskKind.LoadReadOnlyFile(f, maxTaskMeta)
	if err != nil {
		return TaskMeta{}, err
	}
	t, err := decodeTaskMeta(path, doc, true)
	if err != nil || run != "" && t.Run != run {
		return TaskMeta{}, err
	}
	n, err := diskBytes(dir)
	g.add(TaskDiskItem{Path: filepath.Dir(path), IDs: []string{id}, Active: !t.Ended()}, n, err)
	return t, nil
}

func worktreeDiskBytes(path string) (int64, error) {
	dir, err := openDiskDir(nil, path)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	// A stale path may have been reused as an unrelated directory or
	// a main checkout. Linked checkouts have a regular .git file.
	var st unix.Stat_t
	err = unix.Fstatat(int(dir.Fd()), ".git", &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, os.ErrNotExist) || err == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
		return 0, errors.New("缺少工作树 .git 文件")
	}
	if err != nil {
		return 0, err
	}
	if st.Uid != uint32(os.Getuid()) {
		return 0, os.ErrPermission
	}
	return diskBytes(dir)
}

// Count logical lengths without opening file contents. A failed walk has
// unknown size, even when some entries were already counted.
func diskBytes(dir *os.File) (int64, error) {
	var size int64
	uid := uint32(os.Getuid())
	for {
		names, err := dir.Readdirnames(256)
		if err == io.EOF {
			return size, nil
		}
		if err != nil {
			return 0, err
		}
		for _, name := range names {
			var st unix.Stat_t
			if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return 0, err
			}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFREG:
				if st.Uid != uid {
					return 0, os.ErrPermission
				}
				size += st.Size
			case unix.S_IFDIR:
				child, err := openDiskDir(dir, name)
				if err != nil {
					return 0, err
				}
				n, err := diskBytes(child)
				child.Close()
				if err != nil {
					return 0, err
				}
				size += n
			}
		}
	}
}
