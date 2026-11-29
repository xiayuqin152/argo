package phone

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
)

// The MCP image budget. Claude's vision input downsizes images whose long
// edge is over ~1568 px or whose pixel count is over ~1.15 MP. Returning a
// larger screenshot makes the model read coordinates in the shrunk image
// while phone_tap works in device pixels, so the click lands up-left of the
// target. Keep the returned image inside the same budget and tell the model
// exactly how to convert back.
const (
	MaxImageEdge   = 1568
	MaxImagePixels = 1150000 // ~1.15 MP
	// PNGs above this are re-encoded as JPEG (quality 85): base64 then stays
	// well below the per-image API limit, and a huge PNG in the session
	// history would make every later request fail.
	MaxPNGBytes  = 2 << 20
	MaxImageByte = 3 << 20
)

// screenshotFit is one encoded screenshot ready for an MCP image block.
type screenshotFit struct {
	Data   []byte
	Format string // "png" or "jpeg"
	Width  int    // returned image pixels
	Height int
	// Scale converts an image coordinate to a device coordinate:
	// device = image * Scale. 1 when the original was not resized.
	Scale float64
}

// fitScreenshot shrinks a screencap PNG to the MCP budget if it is over it,
// using an area-average (box) resize. An image already inside the budget is
// returned byte-for-byte.
func fitScreenshot(data []byte, img image.Image) (screenshotFit, error) {
	return fitScreenshotLimits(data, img, MaxImageEdge, MaxImagePixels, MaxPNGBytes)
}

// fitScreenshotLimits reuses img when the caller already decoded the
// screenshot (the MCP path validates it once) and decodes only when nil.
func fitScreenshotLimits(data []byte, img image.Image, maxEdge, maxPixels, maxPNG int) (screenshotFit, error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return screenshotFit{}, fmt.Errorf("手机截图不是有效 PNG：%w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return screenshotFit{}, errors.New("手机截图的尺寸无效")
	}
	if cfg.Width <= maxEdge && cfg.Height <= maxEdge && cfg.Width*cfg.Height <= maxPixels {
		// Never re-scale an image that already fits. A very large file is
		// still re-encoded so one image cannot poison the model session.
		if len(data) <= maxPNG {
			return screenshotFit{Data: data, Format: "png", Width: cfg.Width, Height: cfg.Height, Scale: 1}, nil
		}
		if img == nil {
			img, err = png.Decode(bytes.NewReader(data))
			if err != nil {
				return screenshotFit{}, fmt.Errorf("手机截图无法解码：%w", err)
			}
		}
		return encodeScreenshot(img, cfg.Width, cfg.Height, 1, maxPNG)
	}
	if img == nil {
		img, err = png.Decode(bytes.NewReader(data))
		if err != nil {
			return screenshotFit{}, fmt.Errorf("手机截图无法解码：%w", err)
		}
	}
	tw, th, scale := fitSize(cfg.Width, cfg.Height, maxEdge, maxPixels)
	resized := boxResize(img, tw, th)
	return encodeScreenshot(resized, tw, th, scale, maxPNG)
}

// fitSize returns the target size and device/image scale. Both constraints
// are applied together; the aspect ratio follows from using one factor.
func fitSize(w, h, maxEdge, maxPixels int) (int, int, float64) {
	factor := 1.0
	long := w
	if h > long {
		long = h
	}
	if long > maxEdge {
		factor = math.Min(factor, float64(maxEdge)/float64(long))
	}
	if w*h > maxPixels {
		factor = math.Min(factor, math.Sqrt(float64(maxPixels)/float64(w*h)))
	}
	if factor >= 1 {
		return w, h, 1
	}
	tw := int(math.Floor(float64(w) * factor))
	th := int(math.Floor(float64(h) * factor))
	if tw < 1 {
		tw = 1
	}
	if th < 1 {
		th = 1
	}
	// Flooring cannot exceed the limits, but keep the invariant explicit if
	// integer rounding ever changes.
	for tw > 1 && th > 1 && (tw*th > maxPixels || tw > maxEdge || th > maxEdge) {
		if tw >= th {
			tw--
		} else {
			th--
		}
	}
	return tw, th, float64(w) / float64(tw)
}

func encodeScreenshot(img image.Image, w, h int, scale float64, maxPNG int) (screenshotFit, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return screenshotFit{}, fmt.Errorf("截图编码失败：%w", err)
	}
	if buf.Len() <= maxPNG {
		return screenshotFit{Data: buf.Bytes(), Format: "png", Width: w, Height: h, Scale: scale}, nil
	}
	buf.Reset()
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		return screenshotFit{}, fmt.Errorf("截图编码失败：%w", err)
	}
	if buf.Len() > MaxImageByte {
		return screenshotFit{}, fmt.Errorf("缩小后的截图仍然超过 %d MiB", MaxImageByte>>20)
	}
	return screenshotFit{Data: buf.Bytes(), Format: "jpeg", Width: w, Height: h, Scale: scale}, nil
}

// boxResize averages every source rectangle that maps to one target pixel,
// which keeps text readable instead of picking one sample (nearest
// neighbour).
func boxResize(src image.Image, tw, th int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, tw, th))
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	for ty := 0; ty < th; ty++ {
		y0 := b.Min.Y + ty*sh/th
		y1 := b.Min.Y + (ty+1)*sh/th
		if y1 <= y0 {
			y1 = y0 + 1
		}
		if y1 > b.Max.Y {
			y1 = b.Max.Y
		}
		for tx := 0; tx < tw; tx++ {
			x0 := b.Min.X + tx*sw/tw
			x1 := b.Min.X + (tx+1)*sw/tw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if x1 > b.Max.X {
				x1 = b.Max.X
			}
			n := uint64((x1 - x0) * (y1 - y0))
			var sr, sg, sb, sa uint64
			nonPremultiplied := false
			switch m := src.(type) {
			case *image.NRGBA:
				nonPremultiplied = true
				for y := y0; y < y1; y++ {
					i := m.PixOffset(x0, y)
					for x := x0; x < x1; x++ {
						a := uint64(m.Pix[i+3])
						sr += uint64(m.Pix[i]) * a
						sg += uint64(m.Pix[i+1]) * a
						sb += uint64(m.Pix[i+2]) * a
						sa += a
						i += 4
					}
				}
			case *image.RGBA:
				for y := y0; y < y1; y++ {
					i := m.PixOffset(x0, y)
					for x := x0; x < x1; x++ {
						sr += uint64(m.Pix[i])
						sg += uint64(m.Pix[i+1])
						sb += uint64(m.Pix[i+2])
						sa += uint64(m.Pix[i+3])
						i += 4
					}
				}
			default:
				for y := y0; y < y1; y++ {
					for x := x0; x < x1; x++ {
						r, g, bl, a := src.At(x, y).RGBA()
						sr += uint64(r >> 8)
						sg += uint64(g >> 8)
						sb += uint64(bl >> 8)
						sa += uint64(a >> 8)
					}
				}
			}
			avgA := sa / n
			var r, g, bl uint8
			if sa > 0 {
				if nonPremultiplied {
					// Σ r·a / Σ a is the straight-alpha average.
					r = uint8(sr / sa)
					g = uint8(sg / sa)
					bl = uint8(sb / sa)
				} else {
					// Premultiplied sums: undo alpha to get straight RGB.
					r = uint8(sr * 255 / sa)
					g = uint8(sg * 255 / sa)
					bl = uint8(sb * 255 / sa)
				}
			}
			dst.SetNRGBA(tx, ty, color.NRGBA{R: r, G: g, B: bl, A: uint8(avgA)})
		}
	}
	return dst
}
