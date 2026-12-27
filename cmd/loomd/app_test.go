package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/appupdate"
)

// cliZip writes a minimal Argo-macos-arm64.zip with the given build.
func cliZip(t *testing.T, build string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Argo-macos-arm64.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("Argo.app/Contents/Info.plist")
	w.Write([]byte(`<?xml version="1.0"?><plist version="1.0"><dict>` +
		`<key>CFBundleExecutable</key><string>Argo</string>` +
		`<key>CFBundleVersion</key><string>` + build + `</string>` +
		`<key>CFBundleShortVersionString</key><string>0.1.0</string></dict></plist>`))
	hdr := make([]byte, 32)
	binary.LittleEndian.PutUint32(hdr[0:], 0xfeedfacf)
	binary.LittleEndian.PutUint32(hdr[4:], 0x0100000c) // CPU_TYPE_ARM64
	binary.LittleEndian.PutUint32(hdr[12:], 2)         // MH_EXECUTE
	exe, _ := zw.Create("Argo.app/Contents/MacOS/Argo")
	exe.Write(hdr)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestAppPublishCommandOutput covers the CLI wrapper: Chinese output, the
// architecture derived from the file name, and the exit on a bad zip.
func TestAppPublishCommandOutput(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := cliZip(t, "1234")
	var out bytes.Buffer
	if err := appCommand([]string{"publish", path}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"已发布 Argo 更新包（arm64）", "版本：0.1.0（build 1234）", "sha256：", "签名：临时签名（ad-hoc）", "文件：Argo-macos-arm64-"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}

	if err := appCommand(nil, &out); err == nil {
		t.Fatal("missing subcommand accepted")
	}
	var help bytes.Buffer
	if err := appCommand([]string{"--help"}, &help); !errors.Is(err, flag.ErrHelp) || !strings.Contains(help.String(), "argo app publish") {
		t.Fatalf("help: %v %q", err, help.String())
	}
	bad := filepath.Join(t.TempDir(), "not-a-zip.zip")
	if err := os.WriteFile(bad, []byte("nope"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := appCommand([]string{"publish", bad}, &out); err == nil {
		t.Fatal("bad zip accepted")
	}
}

func TestAppNextVersionCommand(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out bytes.Buffer
	if err := appCommand([]string{"next-version", "--arch", "arm64"}, &out); err != nil || out.String() != "1.0.1\n" {
		t.Fatalf("first version: %q %v", out.String(), err)
	}
	if err := appCommand([]string{"publish", cliZip(t, "1")}, &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := appCommand([]string{"next-version"}, &out); err != nil || out.String() != "0.1.1\n" {
		t.Fatalf("next version: %q %v", out.String(), err)
	}
	for _, args := range [][]string{{"next-version", "--arch", "mips"}, {"next-version", "unexpected"}} {
		if err := appCommand(args, &out); err == nil {
			t.Fatalf("bad args accepted: %v", args)
		}
	}
}

// FT45-01: --notes reads the LD's text from a file (any name, through a
// symlink), before or after the zip; the output says how many lines, and a
// bad file publishes nothing.
func TestAppPublishReadsNotesFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	notes := filepath.Join(dir, "说明 [1]*?.txt")
	if err := os.WriteFile(notes, []byte("修好：切回 Agent 窗格不再卡顿\r\n新增：⌃⌘J 跳到下一个需要你的 Agent\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "notes-link")
	if err := os.Symlink(notes, link); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := appCommand([]string{"publish", cliZip(t, "2001"), "--notes", link}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "更新说明：2 行") {
		t.Fatalf("output:\n%s", out.String())
	}
	m, err := appupdate.Latest("arm64")
	if err != nil || m.Notes != "修好：切回 Agent 窗格不再卡顿\n新增：⌃⌘J 跳到下一个需要你的 Agent" {
		t.Fatalf("published notes: %q %v", m.Notes, err)
	}
	for _, c := range []struct{ name, body, want string }{
		{"missing", "", "读取更新说明"},
		{"too long", strings.Repeat("长", 81), "第 1 行有 81 个字"},
		{"too big", strings.Repeat("a", 64<<10+1), "超过 64 KB"},
	} {
		path := filepath.Join(dir, c.name+".txt")
		if c.body != "" {
			os.WriteFile(path, []byte(c.body), 0600)
		}
		err := appCommand([]string{"publish", "--notes", path, cliZip(t, "2002")}, &out)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
		if got, _ := appupdate.Latest("arm64"); got.Build != "2001" {
			t.Fatalf("%s: a refused publish replaced the release: %+v", c.name, got)
		}
	}
}
