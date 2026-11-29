package ios

import (
	"bytes"
	"fmt"
	_ "golang.org/x/image/tiff"
	"image"
	"image/png"
)

// screenshotr may return TIFF on older iOS. Normalize to the shared PNG path
// after checking dimensions before allocation.
func NormalizeScreenshot(data []byte) ([]byte, image.Image, int, int, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("iOS 截图格式无效：%w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 16384 || cfg.Height > 16384 || int64(cfg.Width)*int64(cfg.Height) > 32<<20 {
		return nil, nil, 0, 0, fmt.Errorf("iOS 截图尺寸超过上限")
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if format != "png" {
		var out bytes.Buffer
		if err := png.Encode(&out, img); err != nil {
			return nil, nil, 0, 0, err
		}
		data = out.Bytes()
	}
	return data, img, cfg.Width, cfg.Height, nil
}
