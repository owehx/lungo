package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"os"
	"strings"
	"testing"
	"time"

	"skybuild/internal/clip"
)

// SKY_LIVE_CLIP=<machine> go test ./internal/engine -run TestShareClipboardLive
//
// An image put on a pasteboard of the test's own (never the clipboard) reaches the machine,
// where the stand-in xclip hands it out as Claude asks for it; text afterwards takes it back.
func TestShareClipboardLive(t *testing.T) {
	machine := os.Getenv("SKY_LIVE_CLIP")
	if machine == "" || !clip.Supported {
		t.Skip("SKY_LIVE_CLIP=<machine> runs it")
	}
	const board, dir = "dev.skybuild.clip-live-test", ".cache/sky/clipboard-test"
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for i := range img.Pix {
		img.Pix[i] = uint8(i * 31)
	}
	img.Set(0, 0, color.RGBA{1, 2, 3, 255})
	var b bytes.Buffer
	png.Encode(&b, img)
	want := sha256.Sum256(b.Bytes())

	e := New()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		e.ShareClipboard(ctx, []string{machine}, ClipOptions{Board: board, Dir: dir, Log: func(l, m string) { t.Logf("%s: %s", l, m) }})
		close(done)
	}()
	defer func() { cancel(); <-done }()

	sh := func(script string) string {
		out, _ := e.shOn(context.Background(), machine, `export SKY_CLIP_DIR="$HOME/`+dir+`"; `+script)
		return strings.TrimSpace(out)
	}
	waitUntil := func(what string, f func() bool) {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
			if f() {
				return
			}
		}
		t.Fatalf("timed out: %s", what)
	}

	started := time.Now()
	clip.SetForTest(board, b.Bytes())
	waitUntil("the image there", func() bool {
		return strings.Contains(sh(`~/.local/bin/xclip -selection clipboard -o -t TARGETS`), "image/png") &&
			sh(`~/.local/bin/xclip -selection clipboard -o -t image/png | sha256sum | cut -d" " -f1`) == hex.EncodeToString(want[:])
	})
	t.Logf("copied here → pastable there in %s", time.Since(started).Round(10*time.Millisecond))

	clip.SetForTest(board, nil) // text copied: no image to paste any more
	waitUntil("no image there", func() bool {
		return sh(`~/.local/bin/xclip -selection clipboard -o -t TARGETS >/dev/null 2>&1; echo $?`) == "1"
	})

	again := time.Now()
	clip.SetForTest(board, b.Bytes())
	waitUntil("the image again", func() bool {
		return strings.Contains(sh(`~/.local/bin/xclip -selection clipboard -o -t TARGETS`), "image/png")
	})
	t.Logf("connected: copied here → pastable there in %s (each check is an ssh round trip)", time.Since(again).Round(10*time.Millisecond))
	cancel()
	<-done
	if got := sh(`cat "$SKY_CLIP_DIR/state"`); got != "none" {
		t.Errorf("after stopping, the state there is %q, want none", got)
	}
	sh(`rm -rf "$SKY_CLIP_DIR"`)
}
