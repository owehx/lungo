package control

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	pasteboard "skybuild/internal/clip"
)

// The Mac's clipboard, screen and notifications, for agents on any device. They run as Lungo
// does (its permissions: Screen Recording).

func (c *Control) clipboard(ctx context.Context) (Result, error) {
	if err := onMac(); err != nil {
		return Result{}, err
	}
	if files := pasteboard.Files(c.board); len(files) > 0 {
		return textResult("Files copied on the Mac (read_file or copy reach them):\n" + strings.Join(files, "\n")), nil
	}
	if png := pasteboard.Image(c.board, 1600, 2<<20); png != nil {
		return Result{Content: []Content{
			{Type: "text", Text: fmt.Sprintf("A picture is on the Mac's clipboard (%s):", byteSize(int64(len(png))))},
			{Type: "image", Data: base64.StdEncoding.EncodeToString(png), MimeType: "image/png"},
		}}, nil
	}
	if s, ok := pasteboard.Text(c.board); ok {
		if s == "" {
			return textResult("The Mac's clipboard holds empty text."), nil
		}
		return textResult("Text on the Mac's clipboard:\n" + cutText(s, 100000)), nil
	}
	return textResult("The Mac's clipboard is empty (or holds something other than text, a picture or files)."), nil
}

func cutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n… (%s more)", byteSize(int64(len(s)-cut)))
}

func (c *Control) clipboardSet(ctx context.Context, who Caller, a args) (string, error) {
	if err := onMac(); err != nil {
		return "", err
	}
	if a.ImagePath != "" {
		d, err := c.device(a.Device, who)
		if err != nil {
			return "", err
		}
		var b bytes.Buffer
		se, err := c.sh(ctx, d, "f="+pathExpr(a.ImagePath)+`; [ -f "$f" ] || { echo "there's no such file" >&2; exit 3; }; [ "$(wc -c < "$f")" -le 52428800 ] || { echo "it's over 50 MB" >&2; exit 3; }; cat "$f"`, nil, &b, false)
		if err != nil {
			msg := strings.TrimSpace(se)
			if msg == "" {
				msg = err.Error()
			}
			return "", fmt.Errorf("reading %s on %s: %s", a.ImagePath, d.name, lastLine(msg))
		}
		if err := pasteboard.SetImage(c.board, b.Bytes()); err != nil {
			return "", fmt.Errorf("%s: %v", a.ImagePath, err)
		}
		return fmt.Sprintf("The picture %s (from %s) is on the Mac's clipboard: the person can paste it anywhere.", a.ImagePath, d.name), nil
	}
	if a.Text == "" {
		return "", errors.New("say what to put there: text, or image_path for a picture")
	}
	if err := pasteboard.SetText(c.board, a.Text); err != nil {
		return "", err
	}
	return fmt.Sprintf("Put %s of text on the Mac's clipboard: the person can paste it anywhere.", byteSize(int64(len(a.Text)))), nil
}

func (c *Control) screenshot(ctx context.Context, a args) (Result, error) {
	if err := onMac(); err != nil {
		return Result{}, err
	}
	dir, err := os.MkdirTemp("", "lungo-screen-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(dir)
	shot := filepath.Join(dir, "screen.png")
	sargs := []string{"-x", "-t", "png"}
	which := "main display"
	if a.Display > 0 {
		sargs = append(sargs, "-D", fmt.Sprint(int(a.Display)))
		which = fmt.Sprintf("display %d", int(a.Display))
	} else {
		sargs = append(sargs, "-m")
	}
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(sctx, "/usr/sbin/screencapture", append(sargs, shot)...).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "could not create image") {
			return Result{}, errors.New("the Mac won't let this see its screen: Lungo needs Screen Recording (System Settings → Privacy & Security)")
		}
		if msg == "" {
			msg = err.Error()
		}
		return Result{}, fmt.Errorf("taking the picture: %s", lastLine(msg))
	}
	// Small enough to look at: at most 1600 pixels across, as JPEG.
	small := filepath.Join(dir, "screen.jpg")
	if out, err := exec.CommandContext(sctx, "/usr/bin/sips", "-Z", "1600", "-s", "format", "jpeg", "-s", "formatOptions", "80", shot, "--out", small).CombinedOutput(); err != nil {
		return Result{}, fmt.Errorf("making it smaller: %s", lastLine(string(out)+" "))
	}
	data, err := os.ReadFile(small)
	if err != nil {
		return Result{}, err
	}
	note := fmt.Sprintf("The Mac's screen (%s), %s:", which, time.Now().Format("15:04:05"))
	if locked() {
		note = "The Mac is locked, so this shows its lock screen. " + note
	}
	return Result{Content: []Content{
		{Type: "text", Text: note},
		{Type: "image", Data: base64.StdEncoding.EncodeToString(data), MimeType: "image/jpeg"},
	}}, nil
}

// locked says whether the Mac's screen is locked (as far as ioreg tells).
func locked() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-n", "Root", "-d1", "-a").Output()
	if err != nil {
		return false
	}
	i := bytes.Index(out, []byte("<key>IOConsoleLocked</key>"))
	return i >= 0 && bytes.HasPrefix(bytes.TrimSpace(out[i+len("<key>IOConsoleLocked</key>"):]), []byte("<true/>"))
}

const notifyScript = `on run argv
	display notification (item 1 of argv) with title (item 2 of argv) sound name "Glass"
end run`

func (c *Control) notify(ctx context.Context, who Caller, a args) (string, error) {
	if err := onMac(); err != nil {
		return "", err
	}
	text := strings.TrimSpace(a.Text)
	if text == "" {
		return "", errors.New("say what to tell the person (text)")
	}
	title := strings.TrimSpace(a.Title)
	if title == "" {
		title = "From " + who.String()
	}
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(sctx, "/usr/bin/osascript", "-", text, title)
	cmd.Stdin = strings.NewReader(notifyScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("the notification didn't show: %s", lastLine(string(out)+" "+err.Error()))
	}
	return "Shown on the Mac as a notification.", nil
}
