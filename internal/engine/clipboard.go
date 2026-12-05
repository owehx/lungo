package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"skybuild/internal/clip"
	"skybuild/internal/paths"
	"skybuild/internal/wsync"
)

// Pasting images into Claude on a machine.
//
// Claude Code on Linux reads a pasted image from the clipboard with `xclip -selection
// clipboard -o -t TARGETS` and then `-t image/png`. On a machine there is no clipboard: the
// person's is on this Mac. So while it runs, ShareClipboard sends each image copied here to the
// machines (~/.cache/sky/clipboard), and puts a stand-in xclip in the machine's ~/.local/bin
// that hands Claude that image. Ctrl+V in Claude there pastes what was copied here, as it does
// here. Text isn't sent: the terminal pastes text itself. The same connection carries the
// other way what an agent there opens (macopen.go).

// ClipOptions are for tests: a pasteboard of their own and a folder of their own.
type ClipOptions struct {
	Board string                  // "" is the clipboard
	Dir   string                  // under the machine's home; "" is .cache/sky/clipboard
	Log   func(level, msg string) // what happens

	// Showing on the Mac what's on the machine (macopen.go), over the same connection.
	OpenDir   string                               // under the machine's home; "" is .cache/sky/open
	Downloads string                               // where things from outside synced folders go; "" is ~/Downloads
	Opener    func(args ...string) error           // nil runs /usr/bin/open
	Folders   func() []SyncedFolder                // nil: the synced folders
	Forward   func(remote, local int) (int, error) // nil forwards the machine's port over ssh

	// Link, if set, runs while the connection lasts (lungo-control's way from the machine's
	// agents to here: internal/control).
	Link func(ctx context.Context, r wsync.Endpoint, home, machine string)
}

const (
	clipDir     = ".cache/sky/clipboard"
	clipMaxSide = 2560    // an image bigger than clipBig is scaled to this on its longer side
	clipBig     = 4 << 20 // bytes
	clipChunk   = 512 << 10
)

// clipShimMark names the stand-in, so it's never confused with a real xclip.
const clipShimMark = "xclip stand-in from sky"

// clipShim is the stand-in xclip on a machine. It answers what Claude asks for an image with
// the one sent from the Mac (while the Mac is there to send it: "alive" is touched every 30s),
// and passes anything else to a real xclip, if there is one.
const clipShim = `#!/bin/sh
# ` + clipShimMark + `: an image copied on your Mac pastes into Claude here (Ctrl+V).
# sky writes it to ~/.cache/sky/clipboard while it runs; anything else goes to a real xclip.
d="${SKY_CLIP_DIR:-$HOME/.cache/sky/clipboard}"
out=0 t="" sel=clipboard prev=""
for a in "$@"; do
  case "$prev" in -t|-target) t=$a ;; -selection|-sel) sel=$a ;; esac
  case "$a" in -o|-out) out=1 ;; esac
  prev=$a
done
st=$(cat "$d/state" 2>/dev/null)
fresh=$(find "$d/alive" -mmin -2 2>/dev/null)
if [ "$out" = 1 ] && [ "$sel" = clipboard ] && [ -n "$fresh" ] && { [ "$st" = ready ] || [ "$st" = pending ]; }; then
  case "$t" in
    TARGETS) printf 'TARGETS\nimage/png\n'; exit 0 ;;
    image/png)
      i=0
      while [ "$(cat "$d/state" 2>/dev/null)" = pending ] && [ $i -lt 250 ]; do sleep 0.1; i=$((i+1)); done
      [ "$(cat "$d/state" 2>/dev/null)" = ready ] && exec cat "$d/image.png"
      exit 1 ;;
  esac
fi
self=$(readlink -f "$0" 2>/dev/null || echo "$0")
oldifs=$IFS; IFS=:
for p in $PATH; do
  [ -x "$p/xclip" ] || continue
  [ "$(readlink -f "$p/xclip" 2>/dev/null)" = "$self" ] && continue
  IFS=$oldifs; exec "$p/xclip" "$@"
done
exit 1
`

type clipState struct {
	png []byte // nil: no image
	sum string
}

// ShareClipboard sends images copied on this Mac to the machines while ctx lasts (see the top
// of this file). Only one process does it for a machine at a time; others wait their turn.
func (e *Engine) ShareClipboard(ctx context.Context, machines []string, o ClipOptions) error {
	if !clip.Supported || len(machines) == 0 {
		return nil
	}
	if o.Dir == "" {
		o.Dir = clipDir
	}
	if o.Log == nil {
		o.Log = func(string, string) {}
	}
	chans := make([]chan clipState, len(machines))
	var wg sync.WaitGroup
	for i, m := range machines {
		chans[i] = make(chan clipState, 1)
		wg.Add(1)
		go func(m string, ch chan clipState) {
			defer wg.Done()
			e.clipTo(ctx, m, ch, o)
		}(m, chans[i])
	}
	// A copy is two steps for the app making it (clear, then write), and only the first moves
	// the change count: the clipboard is read a moment after a change, and once more later.
	last, published := int64(-1), "-"
	var due, recheck time.Time
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	publish := func() {
		st := clipState{png: clip.Image(o.Board, clipMaxSide, clipBig)}
		if st.png != nil {
			s := sha256.Sum256(st.png)
			st.sum = hex.EncodeToString(s[:])
		}
		if st.sum == published {
			return
		}
		published = st.sum
		for _, ch := range chans {
			select { // only the latest matters
			case <-ch:
			default:
			}
			ch <- st
		}
	}
	for {
		now := time.Now()
		if n := clip.Change(o.Board); n != last {
			last = n
			due, recheck = now.Add(150*time.Millisecond), now.Add(1200*time.Millisecond)
		}
		if !due.IsZero() && !now.Before(due) {
			due = time.Time{}
			publish()
		}
		if !recheck.IsZero() && !now.Before(recheck) {
			recheck = time.Time{}
			publish()
		}
		select {
		case <-ctx.Done():
			wg.Wait()
			return nil
		case <-t.C:
		}
	}
}

// clipTo keeps one machine's copy of the clipboard's image, connecting again when it drops.
func (e *Engine) clipTo(ctx context.Context, machine string, ch chan clipState, o ClipOptions) {
	lk := flock.New(filepath.Join(paths.State(), "clipboard-"+reUnsafeName.ReplaceAllString(machine, "_")+o.Dir[strings.LastIndex(o.Dir, "/")+1:]+".lock"))
	os.MkdirAll(paths.State(), 0o700)
	var cur clipState
	have := false
	wait := 2 * time.Second
	for ctx.Err() == nil {
		if ok, _ := lk.TryLock(); !ok {
			// Another sky or Lungo does it; take over if it stops.
			select {
			case <-ctx.Done():
				return
			case st := <-ch:
				cur, have = st, true
			case <-time.After(30 * time.Second):
			}
			continue
		}
		err := e.clipSession(ctx, machine, ch, &cur, &have, o)
		lk.Unlock()
		if ctx.Err() != nil {
			return
		}
		o.Log("warn", fmt.Sprintf("clipboard to %s: %v; trying again in %s", machine, err, wait))
		select {
		case <-ctx.Done():
			return
		case st := <-ch:
			cur, have = st, true
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
}

// clipSession is one connection to a machine: the stand-in, then each image as it comes.
func (e *Engine) clipSession(ctx context.Context, machine string, ch chan clipState, cur *clipState, have *bool, o ClipOptions) error {
	r, err := e.connectAgent(ctx, machine)
	if err != nil {
		return err
	}
	defer r.Close()
	home, _, err := r.Info(ctx)
	if err != nil {
		return err
	}
	dir := home + "/" + o.Dir
	if err := installClipShim(ctx, r, home, o); err != nil {
		return err
	}
	alive := func() error {
		return r.Put(ctx, dir+"/alive", 0, nil, &wsync.Meta{Mode: 0o600, Mtime: time.Now().UnixNano()})
	}
	if err := alive(); err != nil {
		return err
	}
	// `open` there opens things here.
	octx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		if err := e.ShowOnMac(octx, r, home, machine, o); err != nil && octx.Err() == nil {
			o.Log("warn", fmt.Sprintf("opening things from %s here: %v", machine, err))
		}
	}()
	if o.Link != nil {
		go o.Link(octx, r, home, machine)
	}
	defer func() { // the Mac stops sending: nothing stale stays to paste
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		writeClipState(c, r, dir, "none")
		r.Remove(c, dir, dir+"/image.png")
	}()
	sent := "-" // what the machine has: an image's sum, "" for none
	beat := time.NewTicker(30 * time.Second)
	defer beat.Stop()
	for {
		if *have && cur.sum != sent {
			next, err := sendClip(ctx, r, dir, *cur, ch)
			if err != nil {
				return err
			}
			if next != nil { // a newer one came while this one was on its way
				*cur = *next
				continue
			}
			sent = cur.sum
			if cur.png != nil {
				o.Log("info", fmt.Sprintf("image on the clipboard sent to %s (%s)", machine, byteSize(int64(len(cur.png)))))
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.Done():
			return r.Err()
		case st := <-ch:
			*cur, *have = st, true
		case <-beat.C:
			if err := alive(); err != nil {
				return err
			}
		}
	}
}

func writeClipState(ctx context.Context, r *wsync.Remote, dir, st string) error {
	return r.Put(ctx, dir+"/state", 0, []byte(st+"\n"), &wsync.Meta{Mode: 0o600, Mtime: time.Now().UnixNano()})
}

// sendClip puts an image (or none) on the machine. A newer one arriving midway stops it and
// is given back.
func sendClip(ctx context.Context, r *wsync.Remote, dir string, st clipState, ch chan clipState) (*clipState, error) {
	if st.png == nil {
		if err := writeClipState(ctx, r, dir, "none"); err != nil {
			return nil, err
		}
		return nil, r.Remove(ctx, dir, dir+"/image.png")
	}
	if err := writeClipState(ctx, r, dir, "pending"); err != nil {
		return nil, err
	}
	for off := 0; off < len(st.png); off += clipChunk {
		select {
		case n := <-ch:
			return &n, nil
		default:
		}
		end := min(off+clipChunk, len(st.png))
		var final *wsync.Meta
		if end == len(st.png) {
			final = &wsync.Meta{Mode: 0o600, Mtime: time.Now().UnixNano()}
		}
		if err := r.Put(ctx, dir+"/image.png", int64(off), st.png[off:end], final); err != nil {
			return nil, err
		}
	}
	return nil, writeClipState(ctx, r, dir, "ready")
}

// installClipShim puts the stand-in xclip in the machine's ~/.local/bin, unless a real one is
// there (it is then left alone, and images don't paste there).
func installClipShim(ctx context.Context, r *wsync.Remote, home string, o ClipOptions) error {
	p := home + "/.local/bin/xclip"
	st, err := r.Stat(ctx, "/", []string{strings.TrimPrefix(p, "/")})
	if err != nil {
		return err
	}
	if len(st) == 1 && st[0].Exists() {
		b, err := r.Read(ctx, p, 0, 64<<10)
		if err != nil {
			return err
		}
		if !bytes.Contains(b, []byte(clipShimMark)) {
			o.Log("warn", "a real xclip is in ~/.local/bin there: left as it is (images copied here won't paste there)")
			return nil
		}
		if string(b) == clipShim {
			return nil
		}
	}
	if err := r.Put(ctx, p, 0, []byte(clipShim), &wsync.Meta{Mode: 0o755, Mtime: time.Now().UnixNano()}); err != nil {
		return errors.New("putting the stand-in xclip there: " + err.Error())
	}
	return nil
}
