package phone

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"testing"
)

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func solid(w, h int, c color.NRGBA) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

func TestFitSizeThreeLimits(t *testing.T) {
	// Long edge over the limit (and pixels over too).
	w, h, k := fitSize(1440, 3200, 1568, 1150000)
	if w != 705 || h != 1568 || math.Abs(k-1440.0/705.0) > 1e-9 {
		t.Fatalf("1440x3200 -> %dx%d k=%v", w, h, k)
	}
	if w > 1568 || h > 1568 || w*h > 1150000 {
		t.Fatalf("budget broken: %dx%d", w, h)
	}
	// Pixel count over the limit while the long edge is fine.
	w, h, _ = fitSize(1000, 1000, 1568, 500000)
	if w != 707 || h != 707 || w*h > 500000 {
		t.Fatalf("1000x1000 -> %dx%d", w, h)
	}
	// Already inside both limits: unchanged.
	w, h, k = fitSize(800, 600, 1568, 1150000)
	if w != 800 || h != 600 || k != 1 {
		t.Fatalf("800x600 -> %dx%d k=%v", w, h, k)
	}
}

func TestFitScreenshotDoesNotTouchAnImageThatFits(t *testing.T) {
	data := solid(800, 600, color.NRGBA{R: 10, G: 200, B: 30, A: 255})
	fit, err := fitScreenshot(data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fit.Format != "png" || fit.Width != 800 || fit.Height != 600 || fit.Scale != 1 {
		t.Fatalf("fit: %+v", fit)
	}
	if !bytes.Equal(fit.Data, data) {
		t.Fatal("an image inside the budget was re-encoded")
	}
}

func TestFitScreenshotShrinksARealDevicePNG(t *testing.T) {
	data := solid(1440, 3200, color.NRGBA{R: 20, G: 20, B: 20, A: 255})
	fit, err := fitScreenshot(data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fit.Format != "png" || fit.Width != 705 || fit.Height != 1568 {
		t.Fatalf("fit: %s %dx%d", fit.Format, fit.Width, fit.Height)
	}
	if fit.Width > MaxImageEdge || fit.Height > MaxImageEdge || fit.Width*fit.Height > MaxImagePixels {
		t.Fatalf("returned image is over budget: %dx%d", fit.Width, fit.Height)
	}
	if math.Abs(fit.Scale-1440.0/705.0) > 1e-9 {
		t.Fatalf("scale %v", fit.Scale)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(fit.Data))
	if err != nil || cfg.Width != 705 || cfg.Height != 1568 {
		t.Fatalf("encoded image: %+v %v", cfg, err)
	}
}

func TestBoxResizeKeepsTwoHalves(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 100, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			c := color.NRGBA{R: 255, A: 255}
			if x >= 50 {
				c = color.NRGBA{B: 255, A: 255}
			}
			src.SetNRGBA(x, y, c)
		}
	}
	dst := boxResize(src, 50, 50)
	if got := dst.NRGBAAt(10, 25); got.R < 240 || got.B > 15 {
		t.Fatalf("left half became %+v", got)
	}
	if got := dst.NRGBAAt(40, 25); got.B < 240 || got.R > 15 {
		t.Fatalf("right half became %+v", got)
	}
	if got := dst.NRGBAAt(24, 25); got.R < 240 {
		t.Fatalf("left of the boundary became %+v", got)
	}
	if got := dst.NRGBAAt(25, 25); got.B < 240 {
		t.Fatalf("right of the boundary became %+v", got)
	}
}

func TestBoxResizeAveragesInsteadOfSampling(t *testing.T) {
	// 2x2: three black, one white. A nearest-neighbour 1x1 would keep one
	// sample; an area average must be 25% white.
	src := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			src.SetNRGBA(x, y, color.NRGBA{A: 255})
		}
	}
	src.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	dst := boxResize(src, 1, 1)
	if got := dst.NRGBAAt(0, 0); got.R < 60 || got.R > 68 {
		t.Fatalf("area average = %+v, want about 64", got)
	}
}

func TestFitScreenshotFallsBackToJPEG(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 100, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			src.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 2), G: uint8(y * 2), B: 128, A: 255})
		}
	}
	fit, err := fitScreenshotLimits(encodePNG(t, src), nil, 50, 1000000, 100)
	if err != nil {
		t.Fatal(err)
	}
	if fit.Format != "jpeg" {
		t.Fatalf("format %q, want jpeg when the resized PNG is over the byte limit", fit.Format)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(fit.Data))
	if err != nil || cfg.Width != 50 || cfg.Height != 50 {
		t.Fatalf("jpeg: %+v %v", cfg, err)
	}
}

func TestBoxResizeRGBAImage(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 100, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			c := color.RGBA{R: 255, A: 255}
			if x >= 50 {
				c = color.RGBA{B: 255, A: 255}
			}
			src.SetRGBA(x, y, c)
		}
	}
	dst := boxResize(src, 50, 50)
	if got := dst.NRGBAAt(10, 25); got.R < 240 || got.B > 15 {
		t.Fatalf("left half became %+v", got)
	}
	if got := dst.NRGBAAt(40, 25); got.B < 240 || got.R > 15 {
		t.Fatalf("right half became %+v", got)
	}
}

func TestBoxResizePalettedFallback(t *testing.T) {
	pal := color.Palette{color.RGBA{A: 255}, color.RGBA{R: 255, A: 255}}
	src := image.NewPaletted(image.Rect(0, 0, 100, 100), pal)
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			if x >= 50 {
				src.SetColorIndex(x, y, 1)
			}
		}
	}
	dst := boxResize(src, 50, 50)
	if got := dst.NRGBAAt(10, 25); got.R > 15 {
		t.Fatalf("paletted left half became %+v", got)
	}
	if got := dst.NRGBAAt(40, 25); got.R < 240 {
		t.Fatalf("paletted right half became %+v", got)
	}
}

func TestBoxResizeAlphaWeighting(t *testing.T) {
	// Two opaque red and two fully transparent blue pixels: the straight
	// average is opaque red at half alpha, not purple.
	src := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	src.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	src.SetNRGBA(1, 0, color.NRGBA{R: 255, A: 255})
	src.SetNRGBA(0, 1, color.NRGBA{B: 255, A: 0})
	src.SetNRGBA(1, 1, color.NRGBA{B: 255, A: 0})
	dst := boxResize(src, 1, 1)
	got := dst.NRGBAAt(0, 0)
	if got.R < 250 || got.B > 5 || got.A < 125 || got.A > 130 {
		t.Fatalf("alpha-weighted average = %+v", got)
	}
}
