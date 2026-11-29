package procid

import (
	"errors"
	"reflect"
	"testing"
)

func TestParseLsofCwds(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want map[int]string
	}{
		{
			name: "two processes",
			in:   "p123\nn/tmp/a\np456\nn/tmp/b\n",
			want: map[int]string{123: "/tmp/a", 456: "/tmp/b"},
		},
		{
			name: "permission denied after readable records",
			in:   "p10\nn/Users/x/one\np11\nn/Users/x/two\n",
			want: map[int]string{10: "/Users/x/one", 11: "/Users/x/two"},
		},
		{
			name: "n without a process is ignored",
			in:   "n/orphan\np12\nn/Users/x/two\n",
			want: map[int]string{12: "/Users/x/two"},
		},
		{
			name: "invalid pid resets the record",
			in:   "p12\nn/Users/x/two\npx\nn/Users/x/three\n",
			want: map[int]string{12: "/Users/x/two"},
		},
		{
			name: "last path wins for one pid",
			in:   "p12\nn/Users/x/old\nn/Users/x/new\n",
			want: map[int]string{12: "/Users/x/new"},
		},
		{
			name: "empty",
			in:   "",
			want: map[int]string{},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseLsofCwds([]byte(c.in)); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("parseLsofCwds(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestMergeCwdsKeepsKnownProcessesOnPartialRead(t *testing.T) {
	snap := Snapshot{Processes: []Info{
		{PID: 10, Start: "s10"},
		{PID: 11, Start: "s11"},
	}}
	starts := map[int]string{10: "s10", 11: "s11"}
	cwdErr := errors.New("lsof 退出码 1：部分目录没有权限")
	err := mergeCwds(&snap, map[int]string{10: "/Users/x/wt"}, func(pid int) string { return starts[pid] }, cwdErr)
	if !errors.Is(err, cwdErr) {
		t.Fatalf("部分读取的错误没有返回：%v", err)
	}
	if got := snap.Cwds[10]; got != "/Users/x/wt" {
		t.Fatalf("已读到的 cwd 丢了：%q", got)
	}
	if _, ok := snap.Cwds[11]; ok {
		t.Fatalf("没读到的进程被猜了 cwd：%+v", snap.Cwds)
	}
}

func TestMergeCwdsDropsReusedPid(t *testing.T) {
	snap := Snapshot{Processes: []Info{{PID: 10, Start: "old"}}}
	// The process table snapshot and the lsof listing saw different
	// incarnations of pid 10: binding the cwd would attribute one process's
	// directory to another. Linux drops it the same way, without an error.
	if err := mergeCwds(&snap, map[int]string{10: "/Users/x/wt"}, func(int) string { return "new" }, nil); err != nil {
		t.Fatalf("pid 复用的旧记录不应产生新的未知错误：%v", err)
	}
	if _, ok := snap.Cwds[10]; ok {
		t.Fatalf("pid 复用后仍绑定了旧 cwd：%+v", snap.Cwds)
	}
}

func TestMergeCwdsCompleteRead(t *testing.T) {
	snap := Snapshot{Processes: []Info{{PID: 10, Start: "s10"}}}
	if err := mergeCwds(&snap, map[int]string{10: "/Users/x/wt"}, func(int) string { return "s10" }, nil); err != nil {
		t.Fatalf("完整读取不应报错：%v", err)
	}
	if got := snap.Cwds[10]; got != "/Users/x/wt" {
		t.Fatalf("cwd = %q", got)
	}
}
