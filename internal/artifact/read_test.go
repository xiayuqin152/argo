package artifact

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func pngBytes(w, h uint32) []byte {
	var b bytes.Buffer
	png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 1, 1)))
	p := b.Bytes()
	binary.BigEndian.PutUint32(p[16:20], w)
	binary.BigEndian.PutUint32(p[20:24], h)
	binary.BigEndian.PutUint32(p[29:33], crc32.ChecksumIEEE(p[12:29]))
	return p
}

func put(t *testing.T, path string, b []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func status(t *testing.T, err error, want int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected rejection %d, got success", want)
	}
	w := errorStatus(err)
	if w != want {
		t.Fatalf("status=%d want=%d: %v", w, want, err)
	}
}

func TestImageSafety(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	good := put(t, filepath.Join(root, "image.png"), pngBytes(1, 1))
	scope := Scope{Roots: []string{root}}
	for _, name := range []string{"name.txt", "画面 with spaces.png"} {
		f, err := Read(put(t, filepath.Join(root, name), pngBytes(1, 1)), scope, true)
		if err != nil || f.Type != "image/png" {
			t.Fatalf("magic sniff: %v %v", f, err)
		}
	}
	t.Run("scope", func(t *testing.T) {
		out := put(t, filepath.Join(base, "root-evil", "secret.png"), pngBytes(1, 1))
		for _, p := range []string{out, root + "/../root-evil/secret.png"} {
			_, err := Read(p, scope, true)
			status(t, err, 403)
		}
		link := filepath.Join(root, "escape.png")
		if err := os.Symlink(out, link); err != nil {
			t.Fatal(err)
		}
		_, err := Read(link, scope, true)
		status(t, err, 403)
		f, err := Read(out, Scope{CWD: filepath.Dir(out)}, true)
		if err != nil || f.Type != "image/png" {
			t.Fatalf("Agent cwd: %v", err)
		}
		_, err = Read("relative.png", scope, true)
		status(t, err, 400)
	})
	t.Run("temporary", func(t *testing.T) {
		out := put(t, filepath.Join(base, "out", "temp.png"), pngBytes(1, 1))
		_, err := Read(out, scope, true)
		status(t, err, 403)
		denied := Scope{Roots: scope.Roots, Recent: func(string) (bool, error) { return false, nil }}
		_, err = Read(out, denied, true)
		status(t, err, 403)
		granted := Scope{Recent: func(path string) (bool, error) { return path == out, nil }}
		if _, err = Read(out, granted, true); err != nil {
			t.Fatal(err)
		}
		// Printing a symlink grants neither its unprinted target nor a retarget:
		// the grant is checked against the canonical path.
		hidden := put(t, filepath.Join(base, "out", "hidden.png"), pngBytes(1, 1))
		printed := filepath.Join(base, "out", "printed.png")
		if err := os.Symlink(hidden, printed); err != nil {
			t.Fatal(err)
		}
		_, err = Read(printed, Scope{Recent: func(path string) (bool, error) { return path == printed, nil }}, true)
		status(t, err, 403)
		// A symlink in /tmp cannot grant a target outside temporary roots.
		_, err = Read("/etc/hosts", granted, true)
		status(t, err, 403)
		_, err = Read("/etc/hosts", Scope{Recent: func(string) (bool, error) { return true, nil }}, true)
		status(t, err, 403)
	})
	t.Run("nofollow", func(t *testing.T) {
		link := filepath.Join(root, "inside.png")
		if err := os.Symlink(good, link); err != nil {
			t.Fatal(err)
		}
		if f, err := openReal(link); err == nil {
			f.Close()
			t.Fatal("O_NOFOLLOW accepted leaf symlink")
		}
		dirlink := filepath.Join(base, "alias")
		if err := os.Symlink(root, dirlink); err != nil {
			t.Fatal(err)
		}
		if f, err := openReal(filepath.Join(dirlink, "image.png")); err == nil {
			f.Close()
			t.Fatal("O_NOFOLLOW accepted parent symlink")
		}
		// Canonical, in-root symlinks are permitted after realpath.
		if _, err := Read(link, scope, true); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("hardlink", func(t *testing.T) {
		link := filepath.Join(root, "hard.png")
		if err := os.Link(good, link); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(link)
		// 审计 #14：工作区内的多硬链接文件（git、pnpm、构建缓存）可读。
		for _, p := range []string{good, link} {
			if _, err := Read(p, scope, true); err != nil {
				t.Fatalf("hard-linked file inside the workspace: %v", err)
			}
		}
		// 经终端输出授权的临时文件仍要求唯一链接。
		tmp := put(t, filepath.Join(base, "out", "linked.png"), pngBytes(1, 1))
		if _, err := Read(tmp, Scope{Recent: func(p string) (bool, error) { return p == tmp, nil }}, true); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(base, "out", "linked-alias.png")
		if err := os.Link(tmp, alias); err != nil {
			t.Fatal(err)
		}
		_, err := Read(tmp, Scope{Recent: func(p string) (bool, error) { return p == tmp, nil }}, true)
		status(t, err, 403)
	})
	t.Run("regular", func(t *testing.T) {
		fifo := filepath.Join(root, "pipe.png")
		if err := syscall.Mkfifo(fifo, 0600); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", filepath.Join(root, "socket.png"))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		for _, p := range []string{root, fifo, filepath.Join(root, "socket.png")} {
			_, err := Read(p, scope, true)
			status(t, err, 403)
		}
	})
	t.Run("magic", func(t *testing.T) {
		for _, b := range [][]byte{[]byte("<html><script>alert(1)</script>"), []byte("not an image"), []byte("\x89PNG\r\n\x1a\n")} {
			_, err := Read(put(t, filepath.Join(root, "fake.png"), b), scope, true)
			status(t, err, 415)
		}
	})
	t.Run("bytes", func(t *testing.T) {
		p := put(t, filepath.Join(root, "huge.png"), pngBytes(1, 1))
		if err := os.Truncate(p, MaxBytes+1); err != nil {
			t.Fatal(err)
		}
		_, err := Read(p, scope, true)
		status(t, err, 413)
	})
	t.Run("pixels", func(t *testing.T) {
		for _, d := range [][2]uint32{{8000, 5000}, {32769, 1}, {1, 32769}} {
			_, err := Read(put(t, filepath.Join(root, "large.png"), pngBytes(d[0], d[1])), scope, true)
			status(t, err, 413)
		}
		for _, d := range [][2]uint32{{8000, 4000}, {32768, 1}, {1, 32768}} {
			if _, err := Read(put(t, filepath.Join(root, "edge.png"), pngBytes(d[0], d[1])), scope, true); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("svg", func(t *testing.T) {
		for _, svg := range []string{`<!DOCTYPE svg [<!ENTITY x SYSTEM "file:///etc/hosts">]><svg/>`, `<svg width="32769"/>`, `<svg width="8000" height="5000"/>`, `<svg viewBox="0 0 1 32769"/>`, `<svg width="1000in"/>`, `<svg/><svg/>`, `<svg><broken></svg>`, `<svg width="NaN"/>`} {
			_, err := Read(put(t, filepath.Join(root, "bad.svg"), []byte(svg)), scope, true)
			if err == nil {
				t.Fatalf("accepted %s", svg)
			}
		}
		if f, err := Read(put(t, filepath.Join(root, "valid.data"), []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><script>alert(1)</script></svg>`)), scope, true); err != nil || f.Type != "image/svg+xml" {
			t.Fatalf("SVG: %v", err)
		}
	})
}

func TestImageFormats(t *testing.T) {
	root := t.TempDir()
	s := Scope{Roots: []string{root}}
	var jpg, g bytes.Buffer
	jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 2, 3)), nil)
	gif.Encode(&g, image.NewPaletted(image.Rect(0, 0, 2, 3), color.Palette{color.Black}), nil)
	webp := make([]byte, 30)
	copy(webp, "RIFF")
	binary.LittleEndian.PutUint32(webp[4:8], 22)
	copy(webp[8:], "WEBPVP8X")
	binary.LittleEndian.PutUint32(webp[16:20], 10)
	webp[24] = 1
	webp[27] = 2
	for kind, b := range map[string][]byte{"image/jpeg": jpg.Bytes(), "image/gif": g.Bytes(), "image/webp": webp} {
		f, err := Read(put(t, filepath.Join(root, "image.dat"), b), s, true)
		if err != nil || f.Type != kind {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	webp[24], webp[25] = 0, 128 // width 32769
	_, err := Read(put(t, filepath.Join(root, "large.webp"), webp), s, true)
	status(t, err, 413)
}

func TestRuntimeDirectoryGrant(t *testing.T) {
	// /dev/shm is a temporary filesystem outside /tmp, so the XDG path is
	// tested independently of the /tmp allowance.
	runtime, err := os.MkdirTemp("/dev/shm", "loom-image-")
	if err != nil {
		t.Skip("runtime fixture unavailable: ", err)
	}
	defer os.RemoveAll(runtime)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	path := put(t, filepath.Join(runtime, "image.png"), pngBytes(1, 1))
	if _, err := Read(path, Scope{Recent: func(string) (bool, error) { return true, nil }}, true); err != nil {
		t.Fatal(err)
	}
	_, err = Read(path, Scope{Recent: func(string) (bool, error) { return false, nil }}, true)
	status(t, err, 403)
	t.Setenv("XDG_RUNTIME_DIR", "")
	_, err = Read(path, Scope{Recent: func(string) (bool, error) { return true, nil }}, true)
	status(t, err, 403)
}

func TestImageSnapshotValidation(t *testing.T) {
	// The opening header said "small PNG". These are the response bytes
	// after an in-place rewrite while the descriptor remained open.
	status(t, validateSnapshot(pngBytes(8000, 5000), "image/png"), 413)
	status(t, validateSnapshot([]byte("<html>changed</html>"), "image/png"), 415)
	status(t, validateSnapshot([]byte(`<svg width="1" height="1"/>`), "image/png"), 415)
	if err := validateSnapshot(pngBytes(1, 1), "image/png"); err != nil {
		t.Fatal(err)
	}
}

// Uploads live in <state>/uploads (BG7-01) and get the same output grant as
// temp files, so a pasted screenshot keeps its preview link; also when the
// state directory is reached through a symlink (macOS /tmp → /private/tmp).
func TestUploadsDirectoryGrant(t *testing.T) {
	real, err := os.MkdirTemp("/dev/shm", "loom-state-")
	if err != nil {
		t.Skip("state fixture unavailable: ", err)
	}
	defer os.RemoveAll(real)
	link := filepath.Join(real, "link")
	os.Mkdir(filepath.Join(real, "s"), 0700)
	os.Symlink(filepath.Join(real, "s"), link)
	t.Setenv("XDG_RUNTIME_DIR", "")
	for _, state := range []string{filepath.Join(real, "s"), link} {
		t.Setenv("XDG_STATE_HOME", state)
		path := put(t, filepath.Join(state, "loom", "uploads", "2026-11-06", "0123456789abcdef", "shot.png"), pngBytes(1, 1))
		real, _ := filepath.EvalSymlinks(path)
		if _, err := Read(path, Scope{Recent: func(p string) (bool, error) { return p == real, nil }}, true); err != nil {
			t.Fatal(state, err)
		}
		_, err = Read(path, Scope{Recent: func(string) (bool, error) { return false, nil }}, true)
		status(t, err, 403)
		// The rest of the state directory is not a temp area.
		_, err = Read(put(t, filepath.Join(state, "loom", "secret.png"), pngBytes(1, 1)), Scope{Recent: func(string) (bool, error) { return true, nil }}, true)
		status(t, err, 403)
	}
}

func TestMDXDocumentRead(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	scope := Scope{Roots: []string{root}}
	for _, name := range []string{"guide.mdx", "NOTES.MDX"} {
		p := put(t, filepath.Join(root, name), []byte("# Heading\n\n<Badge>ok</Badge>\n"))
		f, err := Read(p, scope, false)
		if err != nil || f.Type != "text/markdown; charset=utf-8" {
			t.Fatalf("%s: f=%+v err=%v", name, f, err)
		}
	}
	bin := put(t, filepath.Join(root, "binary.mdx"), []byte("bad\x00mdx"))
	_, err := Read(bin, scope, false)
	status(t, err, 415)
	outside := put(t, filepath.Join(base, "outside.mdx"), []byte("# Secret"))
	_, err = Read(outside, scope, false)
	status(t, err, 403)
}

func TestPersonaUploadsTempRootRequiresExplicitGrant(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	uploads := filepath.Join(home, ".persona", "uploads", "2026-12-24")
	if err := os.MkdirAll(uploads, 0o700); err != nil {
		t.Fatal(err)
	}
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\nIDATx\x9cc\x00\x01\x00\x00\x05\x00\x01\r\n-\xb4\x00\x00\x00\x00IEND\xaeB`\x82")
	imgPath := put(t, filepath.Join(uploads, "shot.png"), png)

	deniedScope := Scope{Roots: []string{t.TempDir()}, Recent: func(string) (bool, error) { return false, nil }}
	_, err := Read(imgPath, deniedScope, true)
	status(t, err, 403)

	realImg, err := filepath.EvalSymlinks(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	grantedScope := Scope{Roots: []string{t.TempDir()}, Recent: func(p string) (bool, error) { return p == realImg, nil }}
	f, err := Read(imgPath, grantedScope, true)
	if err != nil || f.Type != "image/png" {
		t.Fatalf("Persona upload read failed: f=%+v err=%v", f, err)
	}
}
