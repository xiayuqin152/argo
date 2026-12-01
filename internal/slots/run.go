package slots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"loom/internal/agent/store"
	"loom/internal/procid"
)

// pollInterval is how often a waiter looks at the queue and the places.
var pollInterval = 500 * time.Millisecond

// staleGrace keeps a just-created ticket from being taken for a dead one in
// the instant between its creation and its waiter's flock.
var staleGrace = 2 * time.Second

// maxAncestors bounds the parent walk; real chains are a few levels deep.
const maxAncestors = 64

// Progress is a waiter's view, reported whenever it changes.
type Progress struct {
	Ahead  int // live tickets before this one
	Busy   int // places held
	Max    int
	Waited time.Duration
}

// Held is a taken place. Nested is true when this process already runs
// inside a place of the slot (it inherited the lock): it runs without
// taking a second one, so a held command that calls `loomd slot run` again
// cannot wait on itself.
type Held struct {
	Name   string
	Slot   int
	Nested bool
	Waited time.Duration
	file   *os.File
}

// Request is one `loomd slot run`.
type Request struct {
	Name     string
	High     bool // --priority high: allowed only for a team Lead's process tree
	Command  []string
	Progress func(Progress)
}

// Acquire waits for a place of req.Name. It returns once this process holds
// one; Exec then runs the command with it.
func Acquire(ctx context.Context, req Request) (*Held, error) {
	max, err := maxOf(req.Name)
	if err != nil {
		return nil, err
	}
	dir, err := slotDir(req.Name)
	if err != nil {
		return nil, err
	}
	if i, ok, err := inside(dir); err != nil {
		return nil, err
	} else if ok {
		return &Held{Name: req.Name, Slot: i, Nested: true}, nil
	}
	e := Entry{PID: os.Getpid(), Start: procid.Start(os.Getpid()), Command: req.Command, Priority: PriorityNormal, Queued: time.Now().UTC()}
	e.Dir, _ = os.Getwd()
	if req.High {
		if e.Lead, err = callerLead(); err != nil {
			return nil, err
		}
		e.Priority = PriorityHigh
	}
	queue := filepath.Join(dir, "queue")
	if err := os.MkdirAll(queue, 0700); err != nil {
		return nil, err
	}
	ticket, err := enqueue(queue, e)
	if err != nil {
		return nil, err
	}
	defer func() {
		os.Remove(ticket.Name())
		ticket.Close()
	}()
	var last *Progress
	timer := time.NewTimer(0)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	for {
		if max, err = maxOf(req.Name); err != nil {
			return nil, err
		}
		ahead, err := ticketsAhead(queue, ticket.Name())
		if err != nil {
			return nil, err
		}
		held, free, err := places(dir, max)
		if err != nil {
			return nil, err
		}
		if ahead == 0 && held < max {
			for _, i := range free {
				h, err := take(dir, i, e)
				if err != nil {
					return nil, err
				}
				if h != nil {
					h.Name, h.Waited = req.Name, time.Since(e.Queued)
					return h, nil
				}
			}
		}
		p := Progress{Ahead: ahead, Busy: held, Max: max, Waited: time.Since(e.Queued)}
		if req.Progress != nil && (last == nil || p.Ahead != last.Ahead || p.Busy != last.Busy || p.Max != last.Max || p.Waited-last.Waited >= time.Minute) {
			req.Progress(p)
			last = &p
		}
		timer.Reset(pollInterval)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// enqueue creates and locks this waiter's ticket. The name orders the queue:
// priority, then arrival.
func enqueue(queue string, e Entry) (*os.File, error) {
	pri := 1
	if e.Priority == PriorityHigh {
		pri = 0
	}
	name := fmt.Sprintf("%d-%020d-%d", pri, e.Queued.UnixNano(), e.PID)
	f, err := os.OpenFile(filepath.Join(queue, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	// Blocking: a waiter cleaning the queue may hold it for an instant, and
	// never removes a ticket younger than staleGrace.
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	b, _ := json.Marshal(e)
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}

// ticketsAhead counts the live tickets ordered before mine, removing the
// dead ones it meets (their waiter exited without cleaning up).
func ticketsAhead(queue, mine string) (int, error) {
	entries, err := os.ReadDir(queue)
	if err != nil {
		return 0, err
	}
	ahead := 0
	for _, entry := range entries {
		path := filepath.Join(queue, entry.Name())
		if path >= mine {
			break // ReadDir sorts by name, which is the admission order
		}
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		free, err := tryLock(f)
		if err == nil && free {
			if info, statErr := f.Stat(); statErr == nil && time.Since(info.ModTime()) > staleGrace {
				os.Remove(path) // removed while locked: no waiter can own it now
			} else {
				ahead++ // just created: its waiter is about to lock it
			}
		} else if err == nil {
			ahead++
		}
		f.Close()
		if err != nil {
			return 0, err
		}
	}
	return ahead, nil
}

// places counts the held places (any index on disk, so lowering max never
// admits more than max) and lists the free indexes below max.
func places(dir string, max int) (held int, free []int, err error) {
	onDisk, err := placeFiles(dir)
	if err != nil {
		return 0, nil, err
	}
	seen := map[int]bool{}
	for _, i := range onDisk {
		seen[i] = true
		busy, err := locked(placePath(dir, i))
		if err != nil {
			return 0, nil, err
		}
		if busy {
			held++
		} else if i < max {
			free = append(free, i)
		}
	}
	for i := 0; i < max; i++ {
		if !seen[i] {
			free = append(free, i)
		}
	}
	return held, free, nil
}

// take locks place i and records e as its holder; nil when another waiter
// got it first.
func take(dir string, i int, e Entry) (*Held, error) {
	path := placePath(dir, i)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ok, err := tryLock(f)
	if err != nil || !ok {
		f.Close()
		return nil, err
	}
	now := time.Now().UTC()
	e.Acquired = &now
	b, _ := json.Marshal(e)
	tmp := filepath.Join(dir, ".slot."+strconv.Itoa(i)+".json.tmp")
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		f.Close()
		return nil, err
	}
	if err := os.Rename(tmp, path+".json"); err != nil {
		f.Close()
		return nil, err
	}
	return &Held{Slot: i, file: f}, nil
}

// inside reports the place of this slot whose lock this process inherited:
// one of its open descriptors is that place's file.
func inside(dir string) (int, bool, error) {
	onDisk, err := placeFiles(dir)
	if err != nil || len(onDisk) == 0 {
		return 0, false, err
	}
	type id struct{ dev, ino uint64 }
	want := map[id]int{}
	for _, i := range onDisk {
		var st syscall.Stat_t
		if err := syscall.Stat(placePath(dir, i), &st); err == nil {
			want[id{uint64(st.Dev), uint64(st.Ino)}] = i
		}
	}
	fds, err := os.ReadDir("/dev/fd")
	if err != nil {
		return 0, false, err
	}
	for _, fd := range fds {
		n, err := strconv.Atoi(fd.Name())
		if err != nil {
			continue
		}
		var st syscall.Stat_t
		if syscall.Fstat(n, &st) != nil {
			continue
		}
		if i, ok := want[id{uint64(st.Dev), uint64(st.Ino)}]; ok {
			return i, true, nil
		}
	}
	return 0, false, nil
}

// callerLead returns the team Leader run this process belongs to. LOOM_RUN_ID
// alone is self-reported, so the run must be a Leader whose current launch is
// running and whose wrapper process is an ancestor of this process.
func callerLead() (string, error) {
	run := os.Getenv("LOOM_RUN_ID")
	if run == "" {
		return "", errors.New("--priority high 只给团队 Lead：当前进程不在 Agent 里（没有 LOOM_RUN_ID）")
	}
	m, err := store.Manifest(run)
	if err != nil {
		return "", fmt.Errorf("--priority high：读不到 Agent %s：%w", run, err)
	}
	if !m.Leader {
		return "", fmt.Errorf("--priority high 只给团队 Lead：Agent %s 不是 Leader", run)
	}
	rt, err := store.ReadLaunchRuntime(m)
	if err != nil || rt.PID <= 0 || rt.Exited != nil || rt.ProcessStart == "" || procid.Start(rt.PID) != rt.ProcessStart {
		return "", fmt.Errorf("--priority high：Leader %s 当前没有在运行", run)
	}
	for pid, n := os.Getpid(), 0; pid > 1 && n < maxAncestors; n++ {
		if pid == rt.PID {
			return run, nil
		}
		info, ok := procid.Stat(pid)
		if !ok || info.PPID == pid {
			break
		}
		pid = info.PPID
	}
	return "", fmt.Errorf("--priority high 只给团队 Lead：当前进程不在 Leader %s 的进程树里（LOOM_RUN_ID 不能自报）", run)
}

// Release gives the place back: for a holder that runs its work itself
// instead of exec'ing a command (an Argo mutation check, FT29-05). The
// descriptor is close-on-exec there, so children never hold the place.
func (h *Held) Release() {
	if h != nil && h.file != nil {
		h.file.Close()
		h.file = nil
	}
}

// Exec replaces this process with argv. The place's lock descriptor is left
// open across exec, so the command and every child that inherits it hold the
// place; it is released when the last of them exits.
func Exec(h *Held, argv []string) error {
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	if h.file != nil {
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, h.file.Fd(), syscall.F_SETFD, 0); errno != 0 {
			return errno
		}
	}
	err = syscall.Exec(path, argv, os.Environ())
	if h.file != nil {
		h.file.Close() // exec failed: give the place back
	}
	return err
}
