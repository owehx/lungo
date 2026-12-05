package clip

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 7), uint8(y * 13), uint8(x ^ y), 255}) // hard to compress
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A pasteboard of the test's own: the person's clipboard is never touched.
const board = "dev.skybuild.clip-test"

func TestImage(t *testing.T) {
	if !Supported {
		t.Skip("no clipboard here")
	}
	small := testPNG(t, 40, 30)
	before := Change(board)
	SetForTest(board, small)
	if Change(board) == before {
		t.Error("the change count didn't move")
	}
	if got := Image(board, 100, 1<<30); !bytes.Equal(got, small) {
		t.Errorf("a PNG comes back as it is: %d bytes, want %d", len(got), len(small))
	}
	// Bigger than big: scaled to maxSide on its longer side.
	big := testPNG(t, 400, 200)
	SetForTest(board, big)
	got := Image(board, 100, 1000)
	cfg, err := png.DecodeConfig(bytes.NewReader(got))
	if err != nil {
		t.Fatalf("not a PNG: %v", err)
	}
	if cfg.Width != 100 || cfg.Height != 50 {
		t.Errorf("scaled to %dx%d, want 100x50", cfg.Width, cfg.Height)
	}
	SetForTest(board, nil) // text only
	if got := Image(board, 100, 1<<30); got != nil {
		t.Errorf("text read as an image: %d bytes", len(got))
	}
}
