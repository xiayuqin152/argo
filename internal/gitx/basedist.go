package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// FT30-03: a task worktree's branch has no upstream, so git status's
// ahead/behind stay 0; what matters is how far it is from the base it was
// made from. Only local refs are compared: nothing is fetched.

// Distance is how far branch is from base: Behind counts the commits base
// has that branch lacks, Ahead the branch's own.
type Distance struct {
	Ahead  int `json:"ahead"`
	Behind int `json:"behind"`
}

type distEntry struct {
	stamp string
	dist  Distance
	err   error
}

type distanceKey struct {
	repo, base, branch string
}

// distCache keeps one verified answer per (repo, base, branch).
var distCache = struct {
	sync.Mutex
	m map[distanceKey]distEntry
}{m: map[distanceKey]distEntry{}}

const maxDistanceEntries = 1024

// BaseDistances shares ref observations and comparisons within one list or
// snapshot. Its zero value is ready to use.
type BaseDistances struct {
	repos   map[string]*distanceRepo
	results map[distanceKey]distEntry
	tips    map[distanceKey]Distance
}

// BaseDistance compares the local branch with base (a branch, remote-tracking
// branch, tag, full ref or commit) in the repository at repo.
func BaseDistance(ctx context.Context, repo, base, branch string) (Distance, error) {
	var batch BaseDistances
	return batch.Compare(ctx, repo, base, branch)
}

// Compare is BaseDistance using this snapshot's already observed refs.
func (b *BaseDistances) Compare(ctx context.Context, repo, base, branch string) (Distance, error) {
	key := distanceKey{repo, base, branch}
	if result, ok := b.results[key]; ok {
		return result.dist, result.err
	}
	refs := b.repos[repo]
	if refs == nil {
		refs = readDistanceRepo(repo)
		if b.repos == nil {
			b.repos = make(map[string]*distanceRepo)
		}
		b.repos[repo] = refs
	}
	stamp, branchRef := refs.stamp(base, branch)
	result := b.compare(ctx, key, stamp, branchRef, refs.hasPackedRefs)
	if b.results == nil {
		b.results = make(map[distanceKey]distEntry)
	}
	b.results[key] = result
	if result.err == nil && result.stamp != "" && branchRef.exact {
		if b.tips == nil {
			b.tips = make(map[distanceKey]Distance)
		}
		b.tips[distanceKey{repo, base, stamp.value}] = result.dist
	}
	return result.dist, result.err
}

func (b *BaseDistances) compare(ctx context.Context, key distanceKey, stamp distanceStamp, branchRef distanceRef, packed bool) distEntry {
	distCache.Lock()
	e, ok := distCache.m[key]
	distCache.Unlock()
	if ok && stamp.value != "" && e.stamp == stamp.value {
		return e
	}
	if stamp.value != "" && branchRef.exact {
		if d, ok := b.tips[distanceKey{key.repo, key.base, stamp.value}]; ok {
			return distEntry{stamp: stamp.value, dist: d}
		}
	}
	rev := resolveDistanceBase(ctx, key.repo, key.base) + "...refs/heads/" + key.branch
	out, err := Run(ctx, key.repo, nil, "rev-list", "--left-right", "--count", "--end-of-options", rev)
	result := distEntry{err: err}
	if result.err == nil {
		f := strings.Fields(string(out))
		if len(f) == 2 {
			result.dist.Behind, _ = strconv.Atoi(f[0])
			result.dist.Ahead, _ = strconv.Atoi(f[1])
		} else {
			result.err = fmt.Errorf("git rev-list：无法解析 %q", out)
		}
	}
	// Only retain errors when Git agrees that a branch with no loose or
	// packed candidates cannot be resolved.
	keep := result.err == nil || !packed && branchRef.missing && unknownDistanceRef(result.err, rev)
	if !keep || ctx.Err() != nil || stamp.value == "" {
		return result
	}
	after, _ := readDistanceRepo(key.repo).stamp(key.base, key.branch)
	if after == stamp {
		result.stamp = stamp.value
		distCache.Lock()
		if _, exists := distCache.m[key]; !exists && len(distCache.m) >= maxDistanceEntries {
			for old := range distCache.m {
				delete(distCache.m, old)
				break
			}
		}
		distCache.m[key] = result
		distCache.Unlock()
	}
	return result
}

func resolveDistanceBase(ctx context.Context, repo, base string) string {
	if base == "" || base == "HEAD" || strings.HasPrefix(base, "refs/") || isHexOID(base) || !cacheableRefInput(base, true) {
		return base
	}
	if _, err := Run(ctx, repo, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+base); err == nil {
		return "refs/heads/" + base
	}
	if _, err := Run(ctx, repo, nil, "show-ref", "--verify", "--quiet", "refs/remotes/"+base); err == nil {
		return "refs/remotes/" + base
	}
	return base
}

func unknownDistanceRef(err error, rev string) bool {
	var ge *Error
	if !errors.As(err, &ge) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return ge.Stderr == "fatal: bad revision '"+rev+"'" ||
		strings.HasPrefix(ge.Stderr, "fatal: ambiguous argument '"+rev+"': unknown revision or path not in the working tree.\n")
}

func cacheableRefInput(ref string, isBase bool) bool {
	if ref == "" || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.Contains(ref, "//") {
		return false
	}
	if strings.HasPrefix(ref, "main-worktree/") || strings.HasPrefix(ref, "worktrees/") {
		return false
	}
	if isBase && (ref == "@" || strings.Contains(ref, "@{")) {
		return false
	}
	if !isBase && strings.Contains(ref, "@{") {
		return false
	}
	if strings.Contains(ref, "..") {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if c <= ' ' || c == 0x7f || c == '~' || c == '^' || c == ':' || c == '\\' {
			return false
		}
	}
	return true
}

func refFilePath(gitDir, common, ref string) string {
	rel := filepath.FromSlash(ref)
	if !strings.Contains(ref, "/") ||
		strings.HasPrefix(ref, "refs/bisect/") ||
		strings.HasPrefix(ref, "refs/worktree/") ||
		strings.HasPrefix(ref, "refs/rewritten/") {
		return filepath.Join(gitDir, rel)
	}
	return filepath.Join(common, rel)
}

func validSymrefTarget(target string) bool {
	if !cacheableRefInput(target, false) || target == "refs/heads/.invalid" {
		return false
	}
	return true
}

// appendRefChainStamp records the ref's value, leaving metadata-only changes
// to a loose ref out of the distance cache key.
func appendRefChainStamp(b, generation *strings.Builder, gitDir, common, startRef string) (oid string, ok bool) {
	cur := startRef
	var seen [8]string
	for hop := 0; hop < 8; hop++ {
		for k := 0; k < hop; k++ {
			if seen[k] == cur {
				return "", false
			}
		}
		seen[hop] = cur
		p := refFilePath(gitDir, common, cur)
		linfo, err := os.Lstat(p)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
				b.WriteString("-\x00")
				return "", true
			}
			return "", false
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
		if linfo.IsDir() {
			b.WriteString("-\x00")
			return "", true
		}
		if !linfo.Mode().IsRegular() {
			return "", false
		}
		f, err := os.Open(p)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
				b.WriteString("-\x00")
				return "", true
			}
			return "", false
		}
		info, statErr := f.Stat()
		var buf [4097]byte
		n, readErr := io.ReadFull(f, buf[:])
		_ = f.Close()
		if statErr != nil || !info.Mode().IsRegular() || n > 4096 {
			return "", false
		}
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return "", false
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			fmt.Fprintf(generation, "%d/%d/", st.Dev, st.Ino)
		}
		fmt.Fprintf(generation, "%d/%d;", info.Size(), info.ModTime().UnixNano())
		raw := bytes.TrimSpace(buf[:n])
		if !bytes.HasPrefix(raw, []byte("ref:")) {
			oid := string(raw)
			if !isHexOID(oid) {
				return "", false
			}
			b.WriteString(oid)
			b.WriteByte(0)
			return oid, true
		}
		target := strings.TrimSpace(string(raw[len("ref:"):]))
		if !validSymrefTarget(target) {
			return "", false
		}
		b.WriteString("->")
		b.WriteString(target)
		b.WriteByte(0)
		cur = target
	}
	return "", false
}

type distanceRepo struct {
	gitDir, common, files string
	hasPackedRefs         bool
	bases                 map[string]distanceRef
}

type distanceRef struct {
	distanceStamp
	exact, missing bool
}

// Compare value for cache hits and both fields before publishing a new
// result, so an intervening ref update invalidates the observation.
type distanceStamp struct {
	value, generation string
}

func readDistanceRepo(repo string) *distanceRepo {
	r := &distanceRepo{}
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_COMMON_DIR") != "" {
		return r
	}
	gitDir, common, ok := Dirs(repo)
	if !ok {
		return r
	}
	var b strings.Builder
	for _, dir := range []string{gitDir, common} {
		if _, err := os.Stat(filepath.Join(dir, "reftable")); !os.IsNotExist(err) {
			return r
		}
		info, err := os.Stat(dir)
		if err != nil {
			return r
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return r
		}
		fmt.Fprintf(&b, "%d/%d\x00", st.Dev, st.Ino)
		if gitDir == common {
			break
		}
	}
	packedPath := filepath.Join(common, "packed-refs")
	if pinfo, err := os.Lstat(packedPath); err != nil {
		if !os.IsNotExist(err) {
			return r
		}
		b.WriteString("-\x00")
	} else if !pinfo.Mode().IsRegular() {
		return r
	} else if st, ok := pinfo.Sys().(*syscall.Stat_t); ok {
		fmt.Fprintf(&b, "%d/%d/%d/%d/%d\x00", st.Dev, st.Ino, pinfo.Size(), pinfo.ModTime().UnixNano(), pinfo.Mode())
		r.hasPackedRefs = true
	} else {
		return r
	}
	r.gitDir, r.common, r.files = gitDir, common, b.String()
	return r
}

func (r *distanceRepo) ref(name string) distanceRef {
	var b, generation strings.Builder
	oid, ok := appendRefChainStamp(&b, &generation, r.gitDir, r.common, name)
	if !ok {
		return distanceRef{}
	}
	if strings.HasPrefix(name, "refs/") && oid != "" {
		return distanceRef{distanceStamp: distanceStamp{b.String(), generation.String()}, exact: true}
	}
	missing := b.String() == "-\x00"
	// Even a full name can be found through Git's DWIM lookup when it
	// is absent in the first location (gitrevisions(7)).
	for _, ref := range []string{"refs/" + name, "refs/tags/" + name, "refs/heads/" + name, "refs/remotes/" + name, "refs/remotes/" + name + "/HEAD"} {
		oid, ok := appendRefChainStamp(&b, &generation, r.gitDir, r.common, ref)
		if !ok {
			return distanceRef{}
		}
		missing = missing && oid == ""
	}
	return distanceRef{distanceStamp: distanceStamp{b.String(), generation.String()}, missing: missing}
}

func (r *distanceRepo) stamp(base, branch string) (distanceStamp, distanceRef) {
	if r.files == "" || !cacheableRefInput(base, true) || !cacheableRefInput(branch, false) {
		return distanceStamp{}, distanceRef{}
	}
	baseRef, ok := r.bases[base]
	if !ok {
		baseRef = r.ref(base)
		if r.bases == nil {
			r.bases = make(map[string]distanceRef)
		}
		r.bases[base] = baseRef
	}
	if baseRef.value == "" {
		return distanceStamp{}, distanceRef{}
	}
	branchRef := r.ref("refs/heads/" + branch)
	if branchRef.value == "" {
		return distanceStamp{}, distanceRef{}
	}
	return distanceStamp{
		value:      r.files + baseRef.value + "\x00" + branchRef.value,
		generation: baseRef.generation + "\x00" + branchRef.generation,
	}, branchRef
}

func refStamp(repo, base, branch string) string {
	stamp, _ := readDistanceRepo(repo).stamp(base, branch)
	return stamp.value
}
