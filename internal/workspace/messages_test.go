package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// User-facing errors name the field being edited and use 「目录」 like the
// interface does; no raw Go/OS error text reaches the form (audit #6).
func TestFormErrorsAreChineseAndNameTheField(t *testing.T) {
	base := t.TempDir()
	s := OpenAt(filepath.Join(base, "data", "workspaces.json"))
	dir := filepath.Join(base, "d")
	os.Mkdir(dir, 0700)
	file := filepath.Join(base, "f")
	os.WriteFile(file, nil, 0600)
	denied := filepath.Join(base, "denied")
	os.Mkdir(denied, 0000)
	t.Cleanup(func() { os.Chmod(denied, 0700) })

	want := func(err error, parts ...string) {
		t.Helper()
		if err == nil {
			t.Fatalf("want error containing %v, got nil", parts)
		}
		for _, p := range parts {
			if !strings.Contains(err.Error(), p) {
				t.Fatalf("error %q lacks %q", err, p)
			}
		}
		for _, bad := range []string{"stat ", "no such file", "根目录", "permission denied"} {
			if strings.Contains(err.Error(), bad) {
				t.Fatalf("error %q leaks %q", err, bad)
			}
		}
	}
	_, _, err := s.CreateProject("  ", dir)
	want(err, "项目名称不能为空")
	if strings.Contains(err.Error(), "工作区") {
		t.Fatalf("project error mentions workspace: %v", err)
	}
	p, _, err := s.CreateProject("项目", dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Create("", p.ID)
	want(err, "工作区名称不能为空")
	_, _, err = s.CreateProject("项目2", filepath.Join(base, "missing"))
	want(err, "目录不存在：")
	_, _, err = s.CreateProject("项目2", "relative/dir")
	want(err, "目录必须是绝对路径")
	_, _, err = s.CreateProject("项目2", file)
	want(err, "不是文件夹：")
	if os.Geteuid() != 0 {
		_, _, err = s.CreateProject("项目2", filepath.Join(denied, "child"))
		want(err, "无权限访问：")
	}
}

// Two workspaces of one project cannot share a name (create or rename); the
// same name in another project is fine, and keeping a name is not a conflict (audit #7).
func TestWorkspaceNamesAreUniqueWithinProject(t *testing.T) {
	base := t.TempDir()
	s := OpenAt(filepath.Join(base, "data", "workspaces.json"))
	dir := filepath.Join(base, "d")
	os.Mkdir(dir, 0700)
	p, _, err := s.CreateProject("项目", dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("default", p.ID); err == nil || !strings.Contains(err.Error(), "已有同名工作区") {
		t.Fatalf("duplicate create: %v", err)
	}
	b, err := s.Create("需求 B", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	taken := "default"
	if _, err := s.Update(b.ID, &taken, nil); err == nil || !strings.Contains(err.Error(), "已有同名工作区") {
		t.Fatalf("duplicate rename: %v", err)
	}
	same := "需求 B"
	if _, err := s.Update(b.ID, &same, nil); err != nil {
		t.Fatalf("keeping the own name must pass: %v", err)
	}
	p2, _, err := s.CreateProject("另一个项目", dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("需求 B", p2.ID); err != nil {
		t.Fatalf("same name in another project: %v", err)
	}
}
