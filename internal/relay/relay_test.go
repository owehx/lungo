//go:build !windows

package relay

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary plays the parts: the machine's side (Serve, behind a slow link) and the
// programs it runs.
func TestMain(m *testing.M) {
	switch os.Getenv("RELAY_TEST") {
	case "server":
		var out io.Writer = os.Stdout
		if r, _ := strconv.ParseFloat(os.Getenv("RELAY_RATE"), 64); r > 0 {
			d, _ := time.ParseDuration(os.Getenv("RELAY_DELAY"))
			out = newSlowLink(os.Stdout, r, d)
		}
		args := strings.Split(os.Getenv("RELAY_ARGS"), "\x1f")
		code, err := Serve(context.Background(), os.Stdin, out, Options{Cols: 100, Rows: 30, Args: args, Env: []string{"RELAY_TEST=" + os.Getenv("RELAY_PROGRAM")}})
		if err != nil {
			fmt.Fprintln(os.Stderr, "serve:", err)
		}
		if l, ok := out.(*slowLink); ok {
			l.drain()
		}
		os.Exit(code)
	case "ticker":
		// Draws the time as fast as it can, as a busy program (or a scroll) does.
		w := bufio.NewWriter(os.Stdout)
		pad := strings.Repeat(".", 80)
		for {
			fmt.Fprintf(w, "t=%d %s\n", time.Now().UnixMilli(), pad)
			if w.Buffered() > 4096 {
				if w.Flush() != nil {
					os.Exit(0)
				}
			}
		}
	}
	os.Exit(m.Run())
}

// slowLink is a congested line: everything written is accepted at once (a deep buffer, as on
// a bloated home router) and delivered at rate bytes per second, delay later.
type slowLink struct {
	w     io.Writer
	rate  float64
	delay time.Duration
	mu    sync.Mutex
	cond  *sync.Cond
	q     []piece
	done  chan struct{}
}

type piece struct {
	b  []byte
	at time.Time
}

func newSlowLink(w io.Writer, rate float64, delay time.Duration) *slowLink {
	l := &slowLink{w: w, rate: rate, delay: delay, done: make(chan struct{})}
	l.cond = sync.NewCond(&l.mu)
	go l.run()
	return l
}

func (l *slowLink) Write(p []byte) (int, error) {
	l.mu.Lock()
	l.q = append(l.q, piece{append([]byte(nil), p...), time.Now()})
	l.mu.Unlock()
	l.cond.Signal()
	return len(p), nil
}

func (l *slowLink) run() {
	for {
		l.mu.Lock()
		for len(l.q) == 0 {
			l.cond.Wait()
		}
		p := l.q[0]
		l.q = l.q[1:]
		l.mu.Unlock()
		time.Sleep(time.Until(p.at.Add(l.delay)))
		time.Sleep(time.Duration(float64(len(p.b)) / l.rate * float64(time.Second)))
		l.w.Write(p.b)
		l.mu.Lock()
		empty := len(l.q) == 0
		l.mu.Unlock()
		if empty {
			select {
			case l.done <- struct{}{}:
			default:
			}
		}
	}
}

func (l *slowLink) drain() {
	for {
		l.mu.Lock()
		n := len(l.q)
		l.mu.Unlock()
		if n == 0 {
			time.Sleep(l.delay + 50*time.Millisecond)
			return
		}
		select {
		case <-l.done:
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// machine starts a Client whose "ssh" is this test binary serving args.
func machine(t *testing.T, program string, args []string, env ...string) *Client {
	t.Helper()
	exe, _ := os.Executable()
	e := append(os.Environ(), "RELAY_TEST=server", "RELAY_PROGRAM="+program, "RELAY_ARGS="+strings.Join(args, "\x1f"))
	c, err := Start(exe, nil, append(e, env...), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Kill)
	return c
}

// screen collects what the client gives the pane.
type screen struct {
	mu   sync.Mutex
	text strings.Builder
	last time.Time
	done chan struct{}
}

func watch(c *Client) *screen {
	s := &screen{done: make(chan struct{})}
	go func() {
		defer close(s.done)
		b := make([]byte, 32<<10)
		for {
			n, err := c.Read(b)
			s.mu.Lock()
			s.text.Write(b[:n])
			s.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return s
}

func (s *screen) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text.String()
}

func (s *screen) waitFor(t *testing.T, want string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if strings.Contains(s.String(), want) {
			return
		}
	}
	t.Fatalf("never saw %q in %q", want, s.String())
}

func TestTypingSizeAndExit(t *testing.T) {
	c := machine(t, "", []string{"/bin/sh", "-c", `stty size; read x; echo "got:$x"; stty size; exit 7`})
	s := watch(c)
	s.waitFor(t, "30 100")
	c.Resize(120, 40)
	c.Write([]byte("hello\n"))
	s.waitFor(t, "got:hello")
	s.waitFor(t, "40 120")
	code, _ := c.Wait()
	if code != 7 {
		t.Fatalf("exit code %d, want 7", code)
	}
}

// What the machine says instead of starting the relay (a missing agent) reaches the pane.
func TestNoRelayThere(t *testing.T) {
	c, err := Start("/bin/sh", []string{"-c", `echo "sky-agent: not found" >&2; echo plain; exit 127`}, os.Environ(), "")
	if err != nil {
		t.Fatal(err)
	}
	s := watch(c)
	code, _ := c.Wait()
	<-s.done
	if code != 127 || !strings.Contains(s.String(), "plain") || !strings.Contains(s.String(), "not found") {
		t.Fatalf("code %d, screen %q", code, s.String())
	}
}

// When the connection goes, the program is hung up on (tmux then detaches).
func TestHangUp(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "hup")
	c := machine(t, "", []string{"/bin/sh", "-c", `trap 'echo hup > ` + mark + `; exit 0' HUP; echo ready; while :; do sleep 0.1; done`})
	s := watch(c)
	s.waitFor(t, "ready")
	c.Kill()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(mark); strings.TrimSpace(string(b)) == "hup" {
			return
		}
	}
	t.Fatal("the program wasn't hung up on")
}

// The point of it all: over a slow, deeply buffered line, a program drawing as fast as it
// can is never shown more than about a round trip late. (Over plain ssh the delay grows by
// the second, as the line's buffer fills.)
func TestStaysCurrentOnASlowLine(t *testing.T) {
	const rate = 200 << 10 // 200 KB/s, 60 ms each way
	exe, _ := os.Executable()
	c := machine(t, "ticker", []string{exe}, fmt.Sprintf("RELAY_RATE=%d", rate), "RELAY_DELAY=60ms")
	s := watch(c)
	var worst time.Duration
	var got int
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		// The newest whole line.
		lines := strings.Split(s.String(), "\n")
		var ms int64
		for i := len(lines) - 2; i >= 0 && ms == 0; i-- {
			if f := strings.Fields(lines[i]); len(f) == 2 && strings.HasPrefix(f[0], "t=") && len(f[1]) == 80 {
				ms, _ = strconv.ParseInt(f[0][2:], 10, 64)
			}
		}
		if ms == 0 {
			continue
		}
		got++
		late := time.Since(time.UnixMilli(ms))
		if time.Since(end.Add(-4*time.Second)) > time.Second && late > worst { // after the first second
			worst = late
		}
	}
	t.Logf("received %d KB, worst lag %v", len(s.String())>>10, worst)
	if got == 0 || worst > 900*time.Millisecond {
		t.Fatalf("the screen fell %v behind (want well under a second)", worst)
	}
}

func TestFlowWindow(t *testing.T) {
	now := time.Unix(1000, 0)
	f := newFlow(func() time.Time { return now })
	// A line of 1 MB/s with 100 ms round trips, always kept full.
	const rate, rtt = 1 << 20, 100 * time.Millisecond
	type out struct {
		end int64
		at  time.Time
	}
	var flying []out
	var delivered int64
	for step := 0; step < 400; step++ {
		for {
			out_, w := f.inFlight()
			if out_ >= w {
				break
			}
			n := int(min(w-out_, 16<<10))
			f.onSend(n)
			flying = append(flying, out{f.sent, now})
		}
		// The line delivers rate×10ms per 10 ms; an ack comes back a round trip after sending.
		now = now.Add(10 * time.Millisecond)
		delivered = min(delivered+rate/100, f.sent)
		for len(flying) > 0 && flying[0].end <= delivered && now.Sub(flying[0].at) >= rtt {
			f.onAck(flying[0].end)
			flying = flying[1:]
		}
	}
	// About 0.4 s of what the line carries.
	_, w := f.inFlight()
	if want := int64(float64(rate) * horizon.Seconds()); w < want*3/4 || w > want*5/4 {
		t.Fatalf("window %d KB on a 1 MB/s line, want about %d KB", w>>10, want>>10)
	}
}
