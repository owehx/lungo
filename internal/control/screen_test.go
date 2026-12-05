package control

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"skybuild/internal/engine"
)

// The clipboard tools, on a pasteboard of the test's own: the person's clipboard is never touched.
func TestClipboardTools(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the Mac's")
	}
	t.Setenv("SKYBUILD_HOME", t.TempDir())
	c := New(engine.New(), "test")
	c.board = "dev.skybuild.control-test"
	h := c.For(Caller{Machine: engine.LocalMachine})
	call := func(name string, a map[string]any) Result {
		raw, _ := json.Marshal(a)
		return h.Call(context.Background(), name, raw)
	}
	r := call("clipboard_set", map[string]any{"text": "héllo from a test"})
	if r.IsError {
		t.Fatalf("set text: %+v", r)
	}
	if r = call("clipboard", nil); !strings.HasSuffix(r.Content[0].Text, "\nhéllo from a test") {
		t.Fatalf("read text: %+v", r)
	}
	pic := filepath.Join(t.TempDir(), "p.png")
	png, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAYAAABytg0kAAAAFklEQVR4nGP8z8Dwn4GBgYGJAQoAAP//AwQBAeSO1SgAAAAASUVORK5CYII=")
	os.WriteFile(pic, png, 0o644)
	if r = call("clipboard_set", map[string]any{"image_path": pic, "device": "mac"}); r.IsError {
		t.Fatalf("set a picture: %+v", r)
	}
	if r = call("clipboard", nil); len(r.Content) != 2 || r.Content[1].Type != "image" {
		t.Fatalf("read a picture: %+v", r)
	}
	if r = call("clipboard_set", map[string]any{"image_path": filepath.Join(t.TempDir(), "none.png"), "device": "mac"}); !r.IsError {
		t.Fatalf("a missing picture: %+v", r)
	}
}

// SKY_LIVE_SCREEN=1 takes a real picture of the screen (it isn't looked at: only its size).
func TestScreenshotLive(t *testing.T) {
	if os.Getenv("SKY_LIVE_SCREEN") == "" {
		t.Skip("SKY_LIVE_SCREEN=1 to run")
	}
	c := New(engine.New(), "test")
	r, err := c.screenshot(context.Background(), args{})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := base64.StdEncoding.DecodeString(r.Content[1].Data)
	if r.Content[1].MimeType != "image/jpeg" || len(data) < 20000 {
		t.Fatalf("%s, %d bytes", r.Content[1].MimeType, len(data))
	}
	t.Logf("%s · %d KB", r.Content[0].Text, len(data)/1024)
}
