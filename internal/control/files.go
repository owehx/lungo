package control

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"skybuild/internal/sshx"
)

var imageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}

const (
	maxImage = 5 << 20
	maxText  = 4 << 20
)

func byteSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

func (c *Control) readFile(ctx context.Context, who Caller, a args) (Result, error) {
	if strings.TrimSpace(a.Path) == "" {
		return Result{}, errors.New("say which file (path)")
	}
	d, err := c.device(a.Device, who)
	if err != nil {
		return Result{}, err
	}
	p := pathExpr(a.Path)
	what, err := c.shOut(ctx, d, `f=`+p+`
if [ -d "$f" ]; then echo dir; ls -la "$f" 2>&1 | head -n 1000
elif [ -f "$f" ]; then echo file; wc -c < "$f"
else echo missing; fi`, nil)
	if err != nil {
		return Result{}, err
	}
	kind, rest, _ := strings.Cut(what, "\n")
	switch strings.TrimSpace(kind) {
	case "missing":
		return Result{}, fmt.Errorf("there's no %s on %s", a.Path, d.name)
	case "dir":
		return textResult(fmt.Sprintf("Folder %s on %s:\n%s", a.Path, d.name, strings.TrimRight(rest, "\n"))), nil
	}
	size, _ := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
	if mime := imageTypes[strings.ToLower(path.Ext(a.Path))]; mime != "" {
		if size > maxImage {
			return Result{}, fmt.Errorf("%s on %s is %s, too big to show; copy it here to work with it", a.Path, d.name, byteSize(size))
		}
		var b bytes.Buffer
		if _, err := c.sh(ctx, d, "cat "+p, nil, &b, false); err != nil {
			return Result{}, fmt.Errorf("reading %s on %s: %v", a.Path, d.name, err)
		}
		return Result{Content: []Content{
			{Type: "text", Text: fmt.Sprintf("%s on %s (%s):", a.Path, d.name, byteSize(size))},
			{Type: "image", Data: base64.StdEncoding.EncodeToString(b.Bytes()), MimeType: mime},
		}}, nil
	}
	var b bytes.Buffer
	if _, err := c.sh(ctx, d, fmt.Sprintf("head -c %d %s", maxText, p), nil, &b, false); err != nil {
		return Result{}, fmt.Errorf("reading %s on %s: %v", a.Path, d.name, err)
	}
	data := b.Bytes()
	if bytes.IndexByte(data[:min(len(data), 8192)], 0) >= 0 {
		return textResult(fmt.Sprintf("%s on %s is a binary file (%s). copy brings it to where you are, to open it with what fits.", a.Path, d.name, byteSize(size))), nil
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	off := max(a.Offset, 1)
	limit := a.Limit
	if limit <= 0 {
		limit = 2000
	}
	if off > len(lines) {
		return textResult(fmt.Sprintf("%s on %s has %d lines.", a.Path, d.name, len(lines))), nil
	}
	end := min(len(lines), off-1+limit)
	var out strings.Builder
	for i := off - 1; i < end; i++ {
		l := lines[i]
		if len(l) > 2000 {
			l = l[:2000] + "…"
		}
		fmt.Fprintf(&out, "%6d\t%s\n", i+1, l)
	}
	if end < len(lines) || int64(len(data)) < size {
		fmt.Fprintf(&out, "(lines %d–%d of %d", off, end, len(lines))
		if int64(len(data)) < size {
			fmt.Fprintf(&out, "; only the first %s of %s were read", byteSize(int64(len(data))), byteSize(size))
		}
		out.WriteString("; offset reads on)\n")
	}
	return textResult(out.String()), nil
}

func (c *Control) writeFile(ctx context.Context, who Caller, a args) (string, error) {
	if strings.TrimSpace(a.Path) == "" {
		return "", errors.New("say which file (path)")
	}
	d, err := c.device(a.Device, who)
	if err != nil {
		return "", err
	}
	op := ">"
	if a.Append {
		op = ">>"
	}
	if _, err := c.shOut(ctx, d, `f=`+pathExpr(a.Path)+`; mkdir -p "$(dirname -- "$f")" && cat `+op+` "$f"`, strings.NewReader(a.Content)); err != nil {
		return "", err
	}
	verb := "Wrote"
	if a.Append {
		verb = "Added"
	}
	return fmt.Sprintf("%s %s to %s on %s.", verb, byteSize(int64(len(a.Content))), a.Path, d.name), nil
}

type counter struct{ n atomic.Int64 }

func (w *counter) Write(p []byte) (int, error) { w.n.Add(int64(len(p))); return len(p), nil }

// copy brings a file or folder from one device into a folder on another, as tar does it:
// straight across from the Mac, or from a machine to another through the Mac.
func (c *Control) copy(ctx context.Context, who Caller, a args) (string, error) {
	src := strings.TrimRight(strings.TrimSpace(a.Path), "/")
	if src == "" || src == "~" {
		return "", errors.New("say what to copy (path): a file or a folder, not a whole home")
	}
	dest := strings.TrimSpace(a.ToFolder)
	if dest == "" {
		dest = "~"
	}
	from, err := c.device(a.From, who)
	if err != nil {
		return "", err
	}
	to, err := c.device(a.To, who)
	if err != nil {
		return "", err
	}
	base := path.Base(src)
	parent := path.Dir(src)
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	start := time.Now()
	if from.machine == to.machine {
		if _, err := c.shOut(ctx, from, "mkdir -p "+pathExpr(dest)+" && cp -R "+pathExpr(src)+" "+pathExpr(dest)+"/", nil); err != nil {
			return "", err
		}
		return fmt.Sprintf("Copied %s to %s/%s on %s.", src, dest, base, from.name), nil
	}
	flags := ""
	if from.m == nil {
		flags = " --no-xattrs --no-mac-metadata" // the Mac's own attributes only make Linux tar complain
	}
	pr, pw := io.Pipe()
	var n counter
	srcErr := make(chan error, 1)
	go func() {
		se, err := c.sh(ctx, from, "cd "+pathExpr(parent)+" && COPYFILE_DISABLE=1 tar"+flags+" -cf - "+sshx.Quote(base), nil, io.MultiWriter(pw, &n), true)
		if err != nil {
			if msg := strings.TrimSpace(se); msg != "" {
				err = errors.New(lastLine(msg))
			}
			pw.CloseWithError(err)
		} else {
			pw.Close()
		}
		srcErr <- err
	}()
	se, err := c.sh(ctx, to, "mkdir -p "+pathExpr(dest)+" && tar -xf - -C "+pathExpr(dest), pr, io.Discard, true)
	pr.CloseWithError(errors.New("stopped"))
	if e := <-srcErr; e != nil {
		return "", fmt.Errorf("reading %s on %s: %v", src, from.name, e)
	}
	if err != nil {
		msg := ""
		for _, l := range strings.Split(se, "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.Contains(l, "unknown extended header") {
				msg = l
			}
		}
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("writing into %s on %s: %s", dest, to.name, msg)
	}
	return fmt.Sprintf("Copied %s from %s to %s/%s on %s (%s in %s).", src, from.name, dest, base, to.name, byteSize(n.n.Load()), time.Since(start).Round(100*time.Millisecond)), nil
}
