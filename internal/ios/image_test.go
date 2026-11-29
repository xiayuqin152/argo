package ios

import (
	"bytes"
	"golang.org/x/image/tiff"
	"image"
	"image/png"
	"testing"
)

func TestTIFFScreenshotIsConvertedToPNG(t *testing.T) {
	var data bytes.Buffer
	if err := tiff.Encode(&data, image.NewRGBA(image.Rect(0, 0, 3, 4)), nil); err != nil {
		t.Fatal(err)
	}
	converted, _, w, h, err := NormalizeScreenshot(data.Bytes())
	if err != nil || w != 3 || h != 4 {
		t.Fatalf("normalize %dx%d %v", w, h, err)
	}
	if _, err := png.Decode(bytes.NewReader(converted)); err != nil {
		t.Fatal(err)
	}
}
