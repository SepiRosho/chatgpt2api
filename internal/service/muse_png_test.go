package service

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func TestAsPNGConvertsOtherFormats(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 4, 3))
	src.Set(1, 1, color.RGBA{255, 0, 0, 255})
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, src, nil); err != nil {
		t.Fatal(err)
	}
	out, err := asPNG(jpg.Bytes())
	if err != nil || !bytes.HasPrefix(out, []byte("\x89PNG")) {
		t.Fatalf("jpeg -> %v %q", err, out[:min(8, len(out))])
	}
	if again, _ := asPNG(out); !bytes.Equal(again, out) {
		t.Fatal("PNG input must pass through unchanged")
	}
	if _, err := asPNG([]byte("not an image")); err == nil {
		t.Fatal("garbage accepted")
	}
}
