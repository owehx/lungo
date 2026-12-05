package relay

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// Client is this computer's side: it runs ssh (with -T, no remote terminal) to `sky-agent
// pty` on the machine and gives the pane what it draws. Each piece of output is acknowledged
// as the pane takes it, which is what lets the machine send more. It works like the pane's
// usual pseudo-terminal: Read what is drawn, Write what is typed, Resize, Wait.
type Client struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *os.File

	wmu sync.Mutex // writes to ssh: typing, acknowledgements, sizes

	chunks   chan chunk
	cur      chunk
	off      int
	consumed int64

	mu     sync.Mutex
	code   int
	ended  bool          // the machine said the program ended
	closed chan struct{} // all output is in (chunks closed)
}

type chunk struct {
	b    []byte
	data bool // relayed output, to acknowledge (not ssh's own messages)
}

// Start runs the ssh command line (program path and arguments) whose remote command is
// `sky-agent pty …`.
func Start(path string, args, env []string, dir string) (*Client, error) {
	cmd := exec.Command(path, args...)
	cmd.Env, cmd.Dir = env, dir
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	er, ew, err := os.Pipe()
	if err != nil {
		pr.Close()
		pw.Close()
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = pw, ew
	stdin, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	pw.Close()
	ew.Close()
	if err != nil {
		pr.Close()
		er.Close()
		return nil, err
	}
	c := &Client{cmd: cmd, stdin: stdin, out: pr, chunks: make(chan chunk, 64), closed: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); c.readFrames(pr) }()
	go func() { defer wg.Done(); c.readStderr(er) }()
	go func() { wg.Wait(); close(c.chunks); close(c.closed) }()
	return c, nil
}

// readFrames turns the machine's output into chunks. What comes before the marker (or
// instead of it) is shown as it is: an error from the machine's shell, say.
func (c *Client) readFrames(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	var pre []byte
	for !bytes.HasSuffix(pre, []byte(marker)) {
		b, err := br.ReadByte()
		if err != nil {
			if len(pre) > 0 {
				c.chunks <- chunk{b: pre}
			}
			return
		}
		pre = append(pre, b)
		if len(pre) > 64<<10 { // no relay there: everything is plain output
			c.chunks <- chunk{b: pre}
			c.raw(br)
			return
		}
	}
	if p := pre[:len(pre)-len(marker)]; len(p) > 0 {
		c.chunks <- chunk{b: p}
	}
	for {
		t, p, err := readFrame(br)
		if err != nil {
			return
		}
		switch t {
		case frameData:
			c.chunks <- chunk{b: p, data: true}
		case frameExit:
			if v, ok := parseUvarints(p, 1); ok {
				c.mu.Lock()
				c.code, c.ended = int(v[0]), true
				c.mu.Unlock()
			}
			return
		}
	}
}

func (c *Client) raw(r io.Reader) {
	for {
		b := make([]byte, 32<<10)
		n, err := r.Read(b)
		if n > 0 {
			c.chunks <- chunk{b: b[:n]}
		}
		if err != nil {
			return
		}
	}
}

// readStderr shows ssh's own messages (a refused connection, a lost one) in the pane, as
// they would be in a terminal.
func (c *Client) readStderr(r io.ReadCloser) {
	defer r.Close()
	for {
		b := make([]byte, 4096)
		n, err := r.Read(b)
		if n > 0 {
			c.chunks <- chunk{b: bytes.ReplaceAll(b[:n], []byte("\n"), []byte("\r\n"))}
		}
		if err != nil {
			return
		}
	}
}

func (c *Client) send(t byte, p []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return writeFrame(c.stdin, t, p)
}

// Read gives what the machine drew. Output is acknowledged once the pane has all of it.
func (c *Client) Read(b []byte) (int, error) {
	if c.off >= len(c.cur.b) {
		ck, ok := <-c.chunks
		if !ok {
			return 0, io.EOF
		}
		c.cur, c.off = ck, 0
	}
	n := copy(b, c.cur.b[c.off:])
	c.off += n
	if c.cur.data && c.off == len(c.cur.b) {
		c.consumed += int64(len(c.cur.b))
		c.send(frameAck, uvarints(uint64(c.consumed)))
	}
	return n, nil
}

// Write sends what was typed.
func (c *Client) Write(b []byte) (int, error) {
	for p := b; len(p) > 0; {
		n := min(len(p), 32<<10)
		if err := c.send(frameInput, p[:n]); err != nil {
			return len(b) - len(p), err
		}
		p = p[n:]
	}
	return len(b), nil
}

// Resize tells the machine's terminal its new size.
func (c *Client) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return nil
	}
	return c.send(frameResize, uvarints(uint64(cols), uint64(rows)))
}

// Wait waits for the connection to end and returns the program's exit code (ssh's, if the
// connection ended before the program did).
func (c *Client) Wait() (int, error) {
	err := c.cmd.Wait()
	select {
	case <-c.closed:
	case <-time.After(2 * time.Second):
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return c.code, nil
	}
	if c.cmd.ProcessState != nil {
		return c.cmd.ProcessState.ExitCode(), err
	}
	return -1, err
}

// Kill ends the connection; the machine hangs up on the program (tmux detaches).
func (c *Client) Kill() {
	c.stdin.Close()
	if c.cmd.Process != nil {
		c.cmd.Process.Kill()
	}
}

func (c *Client) Close() error { return c.out.Close() }

func (c *Client) Pid() int {
	if c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}
