package apierr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"loom/internal/testdisk"
)

// isMount reports whether dir is where its file system starts.
func isMount(t *testing.T, dir string) bool {
	t.Helper()
	var a, b syscall.Stat_t
	if err := syscall.Stat(dir, &a); err != nil {
		t.Fatal(err)
	}
	if dir == "/" {
		return true
	}
	if err := syscall.Stat(filepath.Dir(dir), &b); err != nil {
		t.Fatal(err)
	}
	return a.Dev != b.Dev
}

// FT47-02: a refused write names its mount point and what is left, with
// code disk_full / disk_readonly, wherever it comes from.
func TestDiskRefusalsNameTheMount(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "not", "yet", "layout.json") // the file and parents do not exist
	for _, c := range []struct {
		name, code, wantIn string
		err                error
		mount              bool
	}{
		{"ENOSPC on a path", "disk_full", "磁盘已满（剩余 ", fmt.Errorf("保存布局失败：%w", &fs.PathError{Op: "open", Path: missing, Err: syscall.ENOSPC}), true},
		{"EDQUOT", "disk_full", "磁盘已满（剩余 ", fmt.Errorf("保存失败：%w", &fs.PathError{Op: "write", Path: missing, Err: syscall.EDQUOT}), true},
		{"EROFS", "disk_readonly", "磁盘是只读的，这次没有写入", fmt.Errorf("保存失败：%w", &fs.PathError{Op: "open", Path: missing, Err: syscall.EROFS}), true},
		{"rename", "disk_full", "磁盘已满（剩余 ", fmt.Errorf("保存失败：%w", &os.LinkError{Op: "rename", Old: missing + ".tmp", New: missing, Err: syscall.ENOSPC}), true},
		{"bare errno", "disk_full", "远程磁盘已满，这次没有写入", fmt.Errorf("写入失败：%w", os.NewSyscallError("write", syscall.ENOSPC)), false},
		{"tool text with a path", "disk_full", "磁盘已满（剩余 ", fmt.Errorf("创建检查点失败：%w", diskTool{dirs: []string{dir}, text: "git write-tree: fatal: unable to write: No space left on device"}), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := BodyOf(c.err)
			if b.Code != c.code || !strings.Contains(b.Error, c.wantIn) || b.Detail == "" || strings.Contains(b.Error, b.Detail) {
				t.Fatalf("%+v", b)
			}
			if !c.mount {
				if b.Mount != "" {
					t.Fatalf("mount without a path: %+v", b)
				}
				return
			}
			if b.Mount == "" || !strings.Contains(b.Error, "远程 "+b.Mount+" 磁盘") || !isMount(t, b.Mount) {
				t.Fatalf("mount: %+v", b)
			}
			if rel, err := filepath.Rel(b.Mount, dir); err != nil || strings.HasPrefix(rel, "..") {
				t.Fatalf("mount %s does not hold %s", b.Mount, dir)
			}
			if (c.code == "disk_full") != (b.Free != nil) || (b.Free != nil && *b.Free < 0) {
				t.Fatalf("free: %+v", b)
			}
		})
	}
}

type diskTool struct {
	dirs []string
	text string
}

func (d diskTool) Error() string       { return d.text }
func (d diskTool) Summary() string     { return "" }
func (d diskTool) Code() string        { return DiskCodeInText(d.text) }
func (d diskTool) DiskPaths() []string { return d.dirs }

// A path through a symlink onto another file system names that file
// system's mount, not the link (macOS /tmp, a home linked onto /srv/data).
func TestDiskMountFollowsSymlinks(t *testing.T) {
	if !isMount(t, "/dev/shm") {
		t.Skip("needs /dev/shm on its own file system")
	}
	link := filepath.Join(t.TempDir(), "shm")
	if err := os.Symlink("/dev/shm", link); err != nil {
		t.Fatal(err)
	}
	b := BodyOf(&fs.PathError{Op: "open", Path: filepath.Join(link, "x"), Err: syscall.ENOSPC})
	if b.Mount != "/dev/shm" {
		t.Fatalf("mount %q, want /dev/shm", b.Mount)
	}
}

// Every exit answers a refused write with 507, whatever status it passed.
func TestDiskRefusalIs507(t *testing.T) {
	err := fmt.Errorf("保存失败：%w", &fs.PathError{Op: "open", Path: t.TempDir(), Err: syscall.ENOSPC})
	rec := httptest.NewRecorder()
	Write(rec, 500, err)
	var plain map[string]any
	json.Unmarshal(rec.Body.Bytes(), &plain)
	rec2 := httptest.NewRecorder()
	WriteBody(rec2, 409, BodyOf(err), map[string]any{"run": "r1"})
	var extra map[string]any
	json.Unmarshal(rec2.Body.Bytes(), &extra)
	for _, got := range []struct {
		code int
		body map[string]any
	}{{rec.Code, plain}, {rec2.Code, extra}} {
		if got.code != 507 || got.body["code"] != "disk_full" || got.body["mount"] == nil || got.body["free"] == nil {
			t.Fatalf("%d %v", got.code, got.body)
		}
	}
	if extra["run"] != "r1" {
		t.Fatalf("extra field lost: %v", extra)
	}
	rec3 := httptest.NewRecorder()
	Write(rec3, 409, errors.New("别的冲突"))
	if rec3.Code != 409 {
		t.Fatalf("other errors keep their status: %d", rec3.Code)
	}
}

func TestBytesText(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KB", 120 << 20: "120 MB", 1536 << 20: "1.5 GB", 5 << 40: "5.0 TB"} {
		if got := bytesText(n); got != want {
			t.Errorf("bytesText(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestDiskCodeInText(t *testing.T) {
	for text, want := range map[string]string{
		"fatal: unable to write new index file: No space left on device": "disk_full",
		"write /x: no space left on device":                              "disk_full",
		"error: Disk quota exceeded":                                     "disk_full",
		"open /x: read-only file system":                                 "disk_readonly",
		"fatal: bad object":                                              "",
	} {
		if got := DiskCodeInText(text); got != want {
			t.Errorf("%q → %q, want %q", text, got, want)
		}
	}
}

// BG143-01: of the places a refused write may have gone, the disk named is
// the one that refused: the fullest for disk_full, the read-only one for
// disk_readonly, wherever it is in the list.
func TestRefusedWriteNamesTheRefusingDisk(t *testing.T) {
	tiny := testdisk.Tiny(t, "64k")
	if tiny == "" {
		return
	}
	roomy := t.TempDir()
	testdisk.Fill(t, tiny)
	b := BodyOf(diskTool{text: "fatal: No space left on device", dirs: []string{roomy, filepath.Join(tiny, "index.lock")}})
	if b.Mount != tiny || b.Free == nil || *b.Free > 4096 {
		t.Fatalf("full: %+v", b)
	}
	if err := syscall.Mount("", tiny, "", syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != nil {
		t.Skipf("cannot remount read-only: %v", err)
	}
	b = BodyOf(diskTool{text: "fatal: Read-only file system", dirs: []string{roomy, tiny}})
	if b.Code != "disk_readonly" || b.Mount != tiny {
		t.Fatalf("read-only: %+v", b)
	}
}
