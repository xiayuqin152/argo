package checkpoints

import (
	"bytes"
	"crypto/rand"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writePNG writes a real PNG. Noise keeps the file from compressing below the
// text-diff limit: the image path must not inherit the 512 KB rule.
func writePNG(t *testing.T, path string, width, height int, noise bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	if noise {
		var raw []byte
		raw = make([]byte, width*height*4)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				i := (y*width + x) * 4
				img.SetRGBA(x, y, color.RGBA{raw[i], raw[i+1], raw[i+2], 255})
			}
		}
	} else {
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				img.SetRGBA(x, y, color.RGBA{uint8(x * 3), uint8(y * 3), 200, 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	return data
}

func getImage(t *testing.T, mux *http.ServeMux, cpID, repo, path, side string, ws string) *httptest.ResponseRecorder {
	t.Helper()
	q := url.Values{"ws": {ws}, "repo": {repo}, "path": {path}}
	if side != "" {
		q.Set("side", side)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/checkpoints/"+cpID+"/image?"+q.Encode(), nil))
	return rec
}

// Images are compared visually: both existing sides decide by content, the
// name only says where to look; added and deleted images keep one side.
func TestDiffFileImageComparison(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	writePNG(t, filepath.Join(api, "logo.png"), 24, 16, false)
	writePNG(t, filepath.Join(api, "gone.png"), 8, 8, false)
	writePNG(t, filepath.Join(api, "big.png"), 800, 800, true)
	writeFile(t, filepath.Join(api, "fake.png"), "not an image\n")
	writeFile(t, filepath.Join(api, "note.txt"), "text one\n")
	gitRun(t, api, "add", "-A")
	gitRun(t, api, "commit", "-qm", "images")

	base := f.create(TriggerManual)

	// A different pixel at the same size still counts as an image edit.
	writePNG(t, filepath.Join(api, "logo.png"), 24, 16, true)
	writePNG(t, filepath.Join(api, "added.png"), 10, 10, false)
	if err := os.Remove(filepath.Join(api, "gone.png")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(api, "fake.png"), "still not an image\n")
	writeFile(t, filepath.Join(api, "note.txt"), "text two\n")
	// A sparse oversized image proves the image bound is separate from the
	// 512 KB text bound without writing 20 MiB of real pixels.
	if err := os.WriteFile(filepath.Join(api, "huge.png"), []byte("\x89PNG\r\n\x1a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(api, "huge.png"), MaxImageBytes+1); err != nil {
		t.Fatal(err)
	}

	d, err := f.svc.DiffFile(f.ws.ID, base.ID, api, filepath.Join(api, "logo.png"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Image != "image/png" || !d.Before || !d.After || d.Diff != "" || d.Binary {
		t.Fatalf("modified image: %+v", d)
	}
	d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, filepath.Join(api, "added.png"))
	if err != nil || d.Image != "image/png" || d.Before || !d.After {
		t.Fatalf("added image: %+v %v", d, err)
	}
	d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, filepath.Join(api, "gone.png"))
	if err != nil || d.Image != "image/png" || !d.Before || d.After {
		t.Fatalf("deleted image: %+v %v", d, err)
	}
	// 800×800 noise is far above 512 KB: the text rule must not reject it.
	d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, filepath.Join(api, "big.png"))
	if err != nil || d.Image != "image/png" || d.TooLarge {
		t.Fatalf("large image: %+v %v", d, err)
	}
	d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, filepath.Join(api, "huge.png"))
	if err != nil || !d.TooLarge || d.Image != "" {
		t.Fatalf("oversized image: %+v %v", d, err)
	}
	// A real binary that is not an image keeps the existing answer.
	d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, filepath.Join(api, "fake.png"))
	if err != nil || d.Image != "" || !strings.Contains(d.Diff, "still not an image") {
		t.Fatalf("text named .png: %+v %v", d, err)
	}
	// Text files are untouched by the image path.
	d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, filepath.Join(api, "note.txt"))
	if err != nil || d.Image != "" || !strings.HasPrefix(d.Diff, "@@") {
		t.Fatalf("text file: %+v %v", d, err)
	}
}

// The endpoint serves the checkpoint blob and the working file with the same
// headers as /api/image, and refuses everything else.
func TestCheckpointImageEndpoint(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	before := writePNG(t, filepath.Join(api, "logo.png"), 12, 8, false)
	writeFile(t, filepath.Join(api, "doc.svg"), `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><rect width="10" height="10" fill="red"/></svg>`)
	writeFile(t, filepath.Join(api, "note.txt"), "one\n")
	gitRun(t, api, "add", "-A")
	gitRun(t, api, "commit", "-qm", "images")
	base := f.create(TriggerManual)

	after := writePNG(t, filepath.Join(api, "logo.png"), 12, 8, true)
	writeFile(t, filepath.Join(api, "doc.svg"), `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><rect width="10" height="10" fill="blue"/></svg>`)
	if err := os.Remove(filepath.Join(api, "note.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(api, "huge.png"), []byte("\x89PNG\r\n\x1a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(api, "huge.png"), MaxImageBytes+1); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	f.svc.Register(mux)
	file := filepath.Join(api, "logo.png")

	rec := getImage(t, mux, base.ID, api, file, "before", f.ws.ID)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("before: %d %v", rec.Code, rec.Header())
	}
	if !strings.HasPrefix(rec.Body.String(), "\x89PNG\r\n\x1a\n") || rec.Body.Len() != len(before) {
		t.Fatalf("before body is not the checkpoint blob: %d bytes", rec.Body.Len())
	}
	if et := rec.Header().Get("ETag"); !strings.HasPrefix(et, `"`) || !strings.HasSuffix(et, `"`) {
		t.Fatalf("ETag: %q", et)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("Cache-Control: %q", cc)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("nosniff missing: %v", rec.Header())
	}
	rec = getImage(t, mux, base.ID, api, file, "after", f.ws.ID)
	if rec.Code != 200 || rec.Body.Len() != len(after) || rec.Body.String() == string(before) {
		t.Fatalf("after: %d %d bytes", rec.Code, rec.Body.Len())
	}

	// SVG is sandboxed; the type comes from the XML root, not the extension.
	svg := filepath.Join(api, "doc.svg")
	rec = getImage(t, mux, base.ID, api, svg, "after", f.ws.ID)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("svg: %d %v", rec.Code, rec.Header())
	}
	if csp := rec.Header().Get("Content-Security-Policy"); csp != "sandbox; default-src 'none'" {
		t.Fatalf("svg CSP: %q", csp)
	}

	// Missing versions, non-images, oversized images and bad input.
	if rec = getImage(t, mux, base.ID, api, filepath.Join(api, "note.txt"), "after", f.ws.ID); rec.Code != 404 {
		t.Fatalf("deleted after: %d", rec.Code)
	}
	if rec = getImage(t, mux, base.ID, api, filepath.Join(api, "huge.png"), "after", f.ws.ID); rec.Code != 413 {
		t.Fatalf("oversized after: %d %s", rec.Code, rec.Body.String())
	}
	writeFile(t, filepath.Join(api, "plain.bin"), "\x00\x01binary")
	if rec = getImage(t, mux, base.ID, api, filepath.Join(api, "plain.bin"), "after", f.ws.ID); rec.Code != 415 {
		t.Fatalf("non-image: %d", rec.Code)
	}
	if rec = getImage(t, mux, base.ID, api, file, "sideways", f.ws.ID); rec.Code != 400 {
		t.Fatalf("bad side: %d", rec.Code)
	}
	if rec = getImage(t, mux, base.ID, api, filepath.Join(f.repos[1], "w.txt"), "after", f.ws.ID); rec.Code != 400 {
		t.Fatalf("outside repo: %d", rec.Code)
	}
	if rec = getImage(t, mux, "missing", api, file, "before", f.ws.ID); rec.Code != 404 {
		t.Fatalf("unknown checkpoint: %d", rec.Code)
	}
	// The service call behind the endpoint has the same errors.
	if _, err := f.svc.ImageFileBytes(f.ws.ID, base.ID, api, file, "nope"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("service side: %v", err)
	}
}

func makeLargeValidSVG(fill string) string {
	// Exceed the 1 MiB header sniff buffer (~1.2 MiB) while staying well under MaxImageBytes (20 MiB).
	pad := strings.Repeat(" L1 1", 250000)
	return `<svg xmlns="http://www.w3.org/2000/svg" width="100" height="100">` +
		`<rect width="100" height="100" fill="` + fill + `"/>` +
		`<path d="M0 0` + pad + `"/>` +
		`</svg>`
}

func TestDiffFileLargeValidSVG(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])

	beforeSVG := makeLargeValidSVG("red")
	if len(beforeSVG) <= 1<<20 || len(beforeSVG) >= MaxImageBytes {
		t.Fatalf("unexpected SVG test size: %d", len(beforeSVG))
	}
	writeFile(t, filepath.Join(api, "modified.svg"), beforeSVG)
	gitRun(t, api, "add", "-A")
	gitRun(t, api, "commit", "-qm", "large svg")

	base := f.create(TriggerManual)

	writeFile(t, filepath.Join(api, "modified.svg"), makeLargeValidSVG("blue"))
	writeFile(t, filepath.Join(api, "added.svg"), makeLargeValidSVG("green"))
	// Truncated >1 MiB SVG (missing closing tag) must still fail SVG validation.
	writeFile(t, filepath.Join(api, "broken.svg"), strings.TrimSuffix(makeLargeValidSVG("yellow"), "</svg>"))

	d, err := f.svc.DiffFile(f.ws.ID, base.ID, api, filepath.Join(api, "added.svg"))
	if err != nil {
		t.Fatalf("DiffFile(added.svg): %v", err)
	}
	if d.Image != "image/svg+xml" || d.Before || !d.After || d.TooLarge {
		t.Fatalf("added large svg: %+v", d)
	}

	d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, filepath.Join(api, "modified.svg"))
	if err != nil {
		t.Fatalf("DiffFile(modified.svg): %v", err)
	}
	if d.Image != "image/svg+xml" || !d.Before || !d.After || d.TooLarge {
		t.Fatalf("modified large svg: %+v", d)
	}

	d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, filepath.Join(api, "broken.svg"))
	if err != nil {
		t.Fatalf("DiffFile(broken.svg): %v", err)
	}
	if d.Image != "" || !d.TooLarge {
		t.Fatalf("broken large svg should fall back to text diff TooLarge: %+v", d)
	}
}
