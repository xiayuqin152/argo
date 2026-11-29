package workspace

import (
	"sort"
	"strconv"
	"strings"

	"loom/internal/discover"
)

// BranchTaskName is the task name of worktrees linked by their branch
// (FT105-01): the branch without its first path segment ("trace/x" → "x"),
// spelled as a directory name.
func BranchTaskName(branch string) string {
	if _, rest, ok := strings.Cut(branch, "/"); ok && rest != "" {
		branch = rest
	}
	return TaskDir(branch)
}

// taskNames maps every worktree root to its task (FT105-01, BG309-01). A
// manual assignment (taskOf, by root path) wins. Otherwise worktrees are one
// task when they share a directory name or the same full Branch (Root.Branch
// is "" for default branches and detached HEADs, which never link). A
// retired task (by name) keeps the worktrees named after it but takes in no
// other worktree by branch. Names: a group whose members all have the same
// directory name keeps it; a group linked by a branch shows the branch
// without its first segment unless another group, a directory-named task or
// a retired task has that name, and then its full branch (with -2, -3… if
// even that is taken). Names never join groups.
func taskNames(roots []Root, taskOf map[string]string, retired []string) map[string]string {
	names := map[string]string{}
	gone := map[string]bool{}
	for _, n := range retired {
		gone[n] = true
	}
	var idx []int
	for i, r := range roots {
		if r.Kind != discover.KindWorktree || r.Worktree == "" {
			continue
		}
		if n := taskOf[r.Path]; n != "" {
			names[r.Path] = n
			continue
		}
		idx = append(idx, i)
	}
	parent := make([]int, len(idx))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	union := func(a, b int) { parent[find(a)] = find(b) }
	byDir, byBranch := map[string]int{}, map[string]int{}
	for k, i := range idx {
		r := roots[i]
		if j, ok := byDir[r.Worktree]; ok {
			union(k, j)
		} else {
			byDir[r.Worktree] = k
		}
		if r.Branch == "" || gone[r.Worktree] {
			continue
		}
		if j, ok := byBranch[r.Branch]; ok {
			union(k, j)
		} else {
			byBranch[r.Branch] = k
		}
	}
	groups := map[int][]int{}
	for k := range idx {
		groups[find(k)] = append(groups[find(k)], k)
	}
	// Directory-named groups first: their names are taken, like retired ones.
	taken := map[string]bool{}
	for n := range gone {
		taken[n] = true
	}
	type branchGroup struct {
		members []int
		branch  string
	}
	var linked []branchGroup
	for _, members := range groups {
		dir := roots[idx[members[0]]].Worktree
		counts := map[string]int{}
		for _, k := range members {
			r := roots[idx[k]]
			if r.Worktree != dir {
				dir = ""
			}
			if r.Branch != "" {
				counts[r.Branch]++
			}
		}
		if dir != "" {
			taken[dir] = true
			for _, k := range members {
				names[roots[idx[k]].Path] = dir
			}
			continue
		}
		best := ""
		for b, n := range counts {
			if best == "" || n > counts[best] || n == counts[best] && b < best {
				best = b
			}
		}
		linked = append(linked, branchGroup{members, best})
	}
	sort.Slice(linked, func(i, j int) bool { return linked[i].branch < linked[j].branch })
	wanted := map[string]int{}
	for _, g := range linked {
		wanted[BranchTaskName(g.branch)]++
	}
	for _, g := range linked {
		name := BranchTaskName(g.branch)
		if taken[name] || wanted[name] > 1 {
			full := TaskDir(g.branch)
			name = full
			for n := 2; taken[name]; n++ {
				name = full + "-" + strconv.Itoa(n)
			}
		}
		taken[name] = true
		for _, k := range g.members {
			names[roots[idx[k]].Path] = name
		}
	}
	return names
}
