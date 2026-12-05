//go:build !windows

package relay

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// Options say what the machine's side runs, and at what size.
type Options struct {
	Cols, Rows int
	Env        []string // added to the program's environment (TERM, …)
	Args       []string
	Dir        string
}

// Serve runs a program in a pseudo-terminal and relays it over in and out (ssh's standard
// input and output) to Client. It returns the program's exit code. When the other side goes
// away, the program is hung up on, as a closed terminal would.
func Serve(ctx context.Context, in io.Reader, out io.Writer, o Options) (int, error) {
	if len(o.Args) == 0 {
		return 2, errors.New("nothing to run")
	}
	cmd := exec.Command(o.Args[0], o.Args[1:]...)
	cmd.Env = append(os.Environ(), o.Env...)
	cmd.Dir = o.Dir
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(max(o.Cols, 1)), Rows: uint16(max(o.Rows, 1))})
	if err != nil {
		return 127, err
	}
	defer f.Close()

	bw := bufio.NewWriterSize(out, 64<<10)
	var wmu sync.Mutex
	send := func(t byte, p []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		if err := writeFrame(bw, t, p); err != nil {
			return err
		}
		return bw.Flush()
	}
	wmu.Lock()
	bw.WriteString(marker)
	wmu.Unlock()

	fl := newFlow(time.Now)
	// What is typed has a queue of its own: a program busy writing (and not reading) must
	// not hold up the acknowledgements that let its output through.
	typed := newQueue()
	go func() {
		for {
			b, ok := typed.pop()
			if !ok {
				return
			}
			if _, err := f.Write(b); err != nil {
				return
			}
		}
	}()

	gone := make(chan struct{})
	go func() {
		defer close(gone)
		r := bufio.NewReaderSize(in, 64<<10)
		for {
			t, p, err := readFrame(r)
			if err != nil {
				return
			}
			switch t {
			case frameInput:
				typed.push(p)
			case frameAck:
				if v, ok := parseUvarints(p, 1); ok {
					fl.onAck(int64(v[0]))
				}
			case frameResize:
				if v, ok := parseUvarints(p, 2); ok && v[0] > 0 && v[1] > 0 && v[0] < 10000 && v[1] < 10000 {
					pty.Setsize(f, &pty.Winsize{Cols: uint16(v[0]), Rows: uint16(v[1])})
				}
			}
		}
	}()

	waited := make(chan struct{})
	code := 0
	go func() {
		cmd.Wait()
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		close(waited)
	}()

	// The other side gone (or told to stop): hang up on the program and let go.
	go func() {
		select {
		case <-gone:
		case <-ctx.Done():
		case <-waited:
			return
		}
		fl.close()
		typed.close()
		syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP)
	}()

	// Reading the terminal ends when everything holding it has ended. Something left behind
	// holding it (a background job of the program's) gets a moment to let its last output
	// through after the program ends, then the terminal is closed under it.
	readDone := make(chan struct{})
	go func() {
		select {
		case <-waited:
		case <-readDone:
			return
		}
		select {
		case <-readDone:
		case <-time.After(time.Second):
			f.Close()
		}
	}()

	buf := make([]byte, 32<<10)
	for {
		n, ok := fl.room()
		if !ok {
			break
		}
		k, err := f.Read(buf[:min(n, len(buf))])
		if k > 0 {
			fl.onSend(k)
			if send(frameData, buf[:k]) != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	close(readDone)
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		cmd.Process.Kill()
		<-waited
	}
	if code < 0 {
		code = 255
	}
	send(frameExit, uvarints(uint64(code)))
	typed.close()
	return code, nil
}

// queue is an unbounded queue of byte slices.
type queue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  [][]byte
	closed bool
}

func newQueue() *queue {
	q := &queue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *queue) push(b []byte) {
	q.mu.Lock()
	if !q.closed {
		q.items = append(q.items, b)
	}
	q.mu.Unlock()
	q.cond.Signal()
}

func (q *queue) pop() ([]byte, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.items) == 0 {
		return nil, false
	}
	b := q.items[0]
	q.items = q.items[1:]
	return b, true
}

func (q *queue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.cond.Broadcast()
}
