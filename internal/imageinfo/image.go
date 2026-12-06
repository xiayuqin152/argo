package imageinfo

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"strconv"
	"strings"
)

func Pixels(w, h int) error {
	if w <= 0 || h <= 0 || w > 32768 || h > 32768 || int64(w)*int64(h) > 32_000_000 {
		return bad(413, "图片尺寸超过限制（单边 32768，总像素 32M）")
	}
	return nil
}

func Header(b []byte) (string, error) {
	kind, _, _, err := HeaderConfig(b)
	return kind, err
}

// HeaderConfig validates the image header and returns its MIME type plus
// pixel dimensions for supported raster formats (PNG, JPEG, GIF, WebP).
func HeaderConfig(b []byte) (string, int, int, error) {
	kind := ""
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		kind = "image/png"
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		kind = "image/jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		kind = "image/gif"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		w, h, err := webpSize(b)
		if err != nil {
			return "", 0, 0, err
		}
		return "image/webp", w, h, Pixels(w, h)
	}
	if kind != "" {
		c, _, err := image.DecodeConfig(bytes.NewReader(b))
		if err != nil {
			return "", 0, 0, bad(415, "图片头损坏或超过 1 MiB")
		}
		return kind, c.Width, c.Height, Pixels(c.Width, c.Height)
	}
	// XML is detected from its actual root, never the file extension.
	d := xml.NewDecoder(bytes.NewReader(b))
	for {
		t, err := d.Token()
		if err != nil {
			return "", 0, 0, nil
		}
		// Directives are rejected by ValidateSVG after we know this is SVG.
		if s, ok := t.(xml.StartElement); ok {
			if s.Name.Local == "svg" && (s.Name.Space == "" || s.Name.Space == "http://www.w3.org/2000/svg") {
				return "image/svg+xml", 0, 0, svgDimensions(s.Attr)
			}
			return "", 0, 0, nil
		}
	}
}

func webpSize(b []byte) (int, int, error) {
	if len(b) < 30 {
		return 0, 0, bad(415, "WebP 图片头损坏")
	}
	u24 := func(p []byte) int { return int(p[0]) | int(p[1])<<8 | int(p[2])<<16 }
	switch string(b[12:16]) {
	case "VP8X":
		if binary.LittleEndian.Uint32(b[16:20]) == 10 {
			return u24(b[24:27]) + 1, u24(b[27:30]) + 1, nil
		}
	case "VP8 ":
		if bytes.Equal(b[23:26], []byte{0x9d, 1, 0x2a}) {
			return int(binary.LittleEndian.Uint16(b[26:28]) & 0x3fff), int(binary.LittleEndian.Uint16(b[28:30]) & 0x3fff), nil
		}
	case "VP8L":
		if b[20] == 0x2f {
			x := binary.LittleEndian.Uint32(b[21:25])
			return int(x&0x3fff) + 1, int((x>>14)&0x3fff) + 1, nil
		}
	}
	return 0, 0, bad(415, "WebP 图片头损坏")
}

func svgNumber(s string) (float64, error) {
	s = strings.TrimSpace(s)
	factor := 1.0
	for unit, scale := range map[string]float64{"px": 1, "pt": 96.0 / 72, "cm": 96.0 / 2.54, "mm": 96.0 / 25.4, "in": 96} {
		if strings.HasSuffix(s, unit) {
			s = strings.TrimSuffix(s, unit)
			factor = scale
			break
		}
	}
	// Percentage dimensions rely on the embedding viewport, bounded by the
	// viewer; use SVG's default viewport for intrinsic dimensions.
	if strings.HasSuffix(s, "%") {
		s = strings.TrimSuffix(s, "%")
		factor = 3
	}
	n, err := strconv.ParseFloat(s, 64)
	n *= factor
	if err != nil || math.IsInf(n, 0) || math.IsNaN(n) || n <= 0 || n > 32768 {
		return 0, bad(413, "SVG 尺寸超过限制或无效")
	}
	return n, nil
}

func ValidateSVG(b []byte) error {
	d := xml.NewDecoder(bytes.NewReader(b))
	depth, roots := 0, 0
	for {
		t, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return bad(415, "SVG XML 损坏")
		}
		switch t := t.(type) {
		case xml.Directive:
			return bad(415, "SVG 不允许 XML 实体或文档类型声明")
		case xml.CharData:
			if depth == 0 && strings.TrimSpace(string(t)) != "" {
				return bad(415, "SVG 根元素之外存在内容")
			}
		case xml.StartElement:
			if depth == 0 {
				roots++
				if roots != 1 || t.Name.Local != "svg" || t.Name.Space != "" && t.Name.Space != "http://www.w3.org/2000/svg" {
					return bad(415, "无效的 SVG 根元素")
				}
				if err := svgDimensions(t.Attr); err != nil {
					return err
				}
			}
			depth++
		case xml.EndElement:
			depth--
		}
	}
	if roots != 1 || depth != 0 {
		return bad(415, "SVG XML 不完整")
	}
	return nil
}

// Error reports an unsupported image (415) or a size limit (413).
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string             { return e.Message }
func bad(status int, message string) error { return &Error{status, message} }

func svgDimensions(attrs []xml.Attr) error {
	w, h := 300.0, 150.0
	for _, a := range attrs {
		switch a.Name.Local {
		case "width", "height":
			n, err := svgNumber(a.Value)
			if err != nil {
				return err
			}
			if a.Name.Local == "width" {
				w = n
			} else {
				h = n
			}
		case "viewBox":
			v := strings.Fields(strings.ReplaceAll(a.Value, ",", " "))
			if len(v) != 4 {
				return bad(415, "无效的 SVG viewBox")
			}
			x, e := svgNumber(v[2])
			if e != nil {
				return e
			}
			y, e := svgNumber(v[3])
			if e != nil {
				return e
			}
			if err := Pixels(int(math.Ceil(x)), int(math.Ceil(y))); err != nil {
				return err
			}
		}
	}
	return Pixels(int(math.Ceil(w)), int(math.Ceil(h)))
}
