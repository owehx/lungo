package engine

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"skybuild/internal/osx"
	panerelay "skybuild/internal/relay"
)

// TestRelayLive compares a pane over plain ssh -t with one through the relay, on a real
// machine and the real line: a throwaway tmux session floods output, then Ctrl-C and a
// marker are typed, and the time until the marker shows is measured. Over plain ssh, the
// output already queued must drain first. SKY_LIVE_RELAY=<machine> runs it.
func TestRelayLive(t *testing.T) {
	machine := os.Getenv("SKY_LIVE_RELAY")
	if machine == "" {
		t.Skip("SKY_LIVE_RELAY=<machine> runs it")
	}
	e := New()
	ctx := context.Background()
	session := fmt.Sprintf("relaytest-%d", rand.Intn(1e6))
	if _, err := e.runOn(ctx, machine, "tmux new-session -d -s "+session+" -x 120 -y 40 bash --norc --noprofile && tmux set -t "+session+" mouse on && tmux set -t "+session+" history-limit 10000"); err != nil {
		t.Fatal(err)
	}
	defer e.runOn(context.Background(), machine, "tmux kill-session -t ="+session)

	type pane struct {
		r     io.Reader
		w     io.Writer
		close func()
	}
	plain := func() pane {
		args, err := e.AttachArgs(machine, session)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(osx.Which(args[0]), args[1:]...)
		cmd.Env = append(os.Environ(), "TERM=xterm-256color")
		f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 120, Rows: 40})
		if err != nil {
			t.Fatal(err)
		}
		return pane{f, f, func() { cmd.Process.Kill(); f.Close() }}
	}
	relayed := func() pane {
		args, ok := e.RelayAttachArgs(ctx, machine, session, AttachOptions{}, 120, 40)
		if !ok {
			// The first pane puts the agent there; wait for it.
			if _, err := e.ensureAgent(ctx, machine); err != nil {
				t.Fatal(err)
			}
			args, ok = e.RelayAttachArgs(ctx, machine, session, AttachOptions{}, 120, 40)
			if !ok {
				t.Fatal("no relay")
			}
		}
		c, err := panerelay.Start(osx.Which(args[0]), args[1:], os.Environ(), "")
		if err != nil {
			t.Fatal(err)
		}
		return pane{c, c, c.Kill}
	}

	try := func(name string, open func() pane) time.Duration {
		p := open()
		defer p.close()
		var mu sync.Mutex
		var seen strings.Builder
		var bytes int
		go func() {
			b := make([]byte, 64<<10)
			for {
				n, err := p.r.Read(b)
				mu.Lock()
				bytes += n
				seen.Write(b[:n])
				if seen.Len() > 1<<20 { // keep the tail only
					s := seen.String()[seen.Len()-64<<10:]
					seen.Reset()
					seen.WriteString(s)
				}
				mu.Unlock()
				if err != nil {
					return
				}
			}
		}()
		waitFor := func(s string, limit time.Duration) (time.Duration, bool) {
			start := time.Now()
			for time.Since(start) < limit {
				mu.Lock()
				ok := strings.Contains(seen.String(), s)
				mu.Unlock()
				if ok {
					return time.Since(start), true
				}
				time.Sleep(5 * time.Millisecond)
			}
			return limit, false
		}
		time.Sleep(1500 * time.Millisecond) // attached
		if os.Getenv("SKY_LIVE_RELAY_SCROLL") != "" {
			// A long colourful history, then a fast flick of the wheel in tmux, as Lungo
			// sends it (one report per line, sixty times a second), and out of it.
			p.w.Write([]byte(`clear; for i in $(seq 1 4000); do printf '\033[3%dm%05d %s\033[0m\n' $((i%7+1)) $i "$(head -c 90 /dev/zero | tr '\0' '=')"; done` + "\r"))
			time.Sleep(5 * time.Second)
			for i := 0; i < 180; i++ {
				p.w.Write([]byte(strings.Repeat("\x1b[<64;10;10M", 6)))
				time.Sleep(16 * time.Millisecond)
			}
		} else {
			p.w.Write([]byte("clear; while :; do seq 1 200000; done\r"))
			time.Sleep(4 * time.Second) // flooding
		}
		mark := fmt.Sprintf("DONE%d", rand.Intn(1e6))
		mu.Lock()
		before := bytes
		mu.Unlock()
		p.w.Write([]byte("q\x03"))
		time.Sleep(200 * time.Millisecond)
		p.w.Write([]byte("echo " + mark[:2] + "''" + mark[2:] + "\r")) // the echoed command line isn't the marker
		took, ok := waitFor(mark, 60*time.Second)
		mu.Lock()
		after := bytes
		mu.Unlock()
		t.Logf("%-8s Ctrl-C → prompt: %v (shown: %v); %d KB arrived while catching up, %d KB during the flood", name, took, ok, (after-before)>>10, before>>10)
		p.w.Write([]byte("clear\r"))
		time.Sleep(500 * time.Millisecond)
		return took
	}
	var r, p time.Duration
	for i := 0; i < 2; i++ {
		r += try("relay", relayed)
		p += try("plain", plain)
	}
	t.Logf("in all: relay %v, plain ssh %v", r, p)
}
