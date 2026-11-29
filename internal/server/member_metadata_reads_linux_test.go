package server

import (
	"fmt"
	"syscall"
	"testing"
	"unsafe"

	"loom/internal/agent/providers"
)

// Observe actual opens, without timing thresholds or a production read hook.
func memberMetadataOpens(t *testing.T, workers int) func() int {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	for i := 0; i < workers; i++ {
		path, err := providers.TaskFile(fmt.Sprintf("t%04d", i), "meta.json")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := syscall.InotifyAddWatch(fd, path, syscall.IN_OPEN); err != nil {
			t.Fatal(err)
		}
	}
	return func() int {
		t.Helper()
		opened := map[int32]bool{}
		buf := make([]byte, 65536)
		for {
			size, err := syscall.Read(fd, buf)
			if err == syscall.EAGAIN || size == 0 && err == nil {
				return len(opened)
			}
			if err != nil {
				t.Fatal(err)
			}
			for pos := 0; pos < size; {
				event := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[pos]))
				if event.Mask&syscall.IN_Q_OVERFLOW != 0 {
					t.Fatal("metadata observation queue overflow")
				}
				if event.Mask&syscall.IN_OPEN != 0 {
					opened[event.Wd] = true
				}
				pos += syscall.SizeofInotifyEvent + int(event.Len)
			}
		}
	}
}

func TestMemberMetadataReads(t *testing.T) {
	for _, n := range []int{20, 128} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s, run := metadataReuseServer(t, n)
			if _, err := s.agents.team(run, ""); err != nil {
				t.Fatal(err)
			}
			opens := memberMetadataOpens(t, n)
			memberMetadataRead(t, s, run, "t0000")
			if got := opens(); got != 0 {
				t.Fatalf("warm member reopened %d task metadata files", got)
			}
			t.Logf("warm team=%d requested=1 distinct_metadata_opened=0", n)
		})
	}
	t.Run("private", func(t *testing.T) {
		s, run := metadataReuseServer(t, 20)
		opens := memberMetadataOpens(t, 20)
		memberMetadataRead(t, s, run, "t0000")
		if got := opens(); got != 20 {
			t.Fatalf("first private membership read opened %d metadata files, want 20", got)
		}
		memberMetadataRead(t, s, run, "t0000")
		if got := opens(); got != 0 {
			t.Fatalf("unchanged private member reopened %d task metadata files", got)
		}
		t.Log("private first membership distinct_metadata_opened=20 unchanged_repeat=0")
	})
}
