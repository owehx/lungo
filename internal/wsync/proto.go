package wsync

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// The agent's protocol: requests and answers as gob messages in frames, each frame compressed
// when that helps (zstd), over the agent's standard input and output (an ssh connection). Many
// requests can be under way at once; watch events come as answers nobody asked for.

const compressedBit = 1 << 31

var (
	zenc, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	zdec, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(1<<31))
)

// frameWriter writes each gob message as one frame.
type frameWriter struct {
	mu  sync.Mutex
	w   *bufio.Writer
	buf bytes.Buffer
	enc *gob.Encoder
	err error
}

func newFrameWriter(w io.Writer) *frameWriter {
	f := &frameWriter{w: bufio.NewWriterSize(w, 1<<16)}
	f.enc = gob.NewEncoder(&f.buf)
	return f
}

func (f *frameWriter) send(v any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.buf.Reset()
	if err := f.enc.Encode(v); err != nil {
		return err
	}
	payload := f.buf.Bytes()
	n := uint32(len(payload))
	if len(payload) > 512 {
		if z := zenc.EncodeAll(payload, nil); len(z) < len(payload)*9/10 {
			payload, n = z, uint32(len(z))|compressedBit
		}
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], n)
	if _, err := f.w.Write(hdr[:]); err != nil {
		f.err = err
		return err
	}
	if _, err := f.w.Write(payload); err != nil {
		f.err = err
		return err
	}
	if err := f.w.Flush(); err != nil {
		f.err = err
	}
	return f.err
}

// frameReader gives the bytes of frames one after another, for a gob decoder.
type frameReader struct {
	r   *bufio.Reader
	cur []byte
}

func (f *frameReader) Read(p []byte) (int, error) {
	for len(f.cur) == 0 {
		var hdr [4]byte
		if _, err := io.ReadFull(f.r, hdr[:]); err != nil {
			return 0, err
		}
		n := binary.BigEndian.Uint32(hdr[:])
		raw := make([]byte, n&^compressedBit)
		if _, err := io.ReadFull(f.r, raw); err != nil {
			return 0, err
		}
		if n&compressedBit != 0 {
			d, err := zdec.DecodeAll(raw, nil)
			if err != nil {
				return 0, err
			}
			raw = d
		}
		f.cur = raw
	}
	k := copy(p, f.cur)
	f.cur = f.cur[k:]
	return k, nil
}

type rpcReq struct {
	ID                    uint64
	Op                    string
	Root, Path, Path2     string
	Rels, Args, Paths     []string
	Off, N                int64
	Data                  []byte
	Final                 *Meta
	Files                 []FileData
	Tr                    *Translate
	Blobs                 []Blob
	StdinFile, StdoutFile string
	HasStdin              bool
	Check                 bool // append: Off is how long the file was seen (see Endpoint.Append)
}

type rpcResp struct {
	ID      uint64
	Err     string
	Entries []Entry
	Entry   Entry
	Data    []byte
	Files   []FileData
	Strs    []string
	S1, S2  string
	N       int64
	Code    int
	Lines   LineInfo
	Blobs   []Blob
	Event   bool // a watch's news: Strs changed, or Rescan
	Rescan  bool
}

// ---------- the agent's side ----------

// Serve answers requests from r on w with this computer's files, until r ends.
func Serve(ctx context.Context, r io.Reader, w io.Writer) error { return ServeAs(ctx, Local{}, r, w) }

// ServeAs is Serve with l's files (a home folder of its own, in tests).
func ServeAs(ctx context.Context, l Local, r io.Reader, w io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := newFrameWriter(w)
	dec := gob.NewDecoder(&frameReader{r: bufio.NewReaderSize(r, 1<<16)})
	sem := make(chan struct{}, 16)
	for {
		var q rpcReq
		if err := dec.Decode(&q); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		if q.Op == "watch" {
			ch, err := l.Watch(ctx, q.Paths)
			if err != nil {
				out.send(rpcResp{ID: q.ID, Err: err.Error()})
				continue
			}
			out.send(rpcResp{ID: q.ID})
			go func(id uint64) {
				for batch := range ch {
					if out.send(rpcResp{ID: id, Event: true, Strs: batch, Rescan: batch == nil}) != nil {
						return
					}
				}
			}(q.ID)
			continue
		}
		sem <- struct{}{}
		go func(q rpcReq) {
			defer func() { <-sem }()
			out.send(handle(ctx, l, q))
		}(q)
	}
}

func handle(ctx context.Context, l Local, q rpcReq) (a rpcResp) {
	a.ID = q.ID
	var err error
	defer func() {
		if p := recover(); p != nil {
			a.Err = fmt.Sprint("agent: ", p)
		}
	}()
	switch q.Op {
	case "info":
		a.S1, a.S2, err = l.Info(ctx)
	case "scan":
		a.Entries, err = l.Scan(ctx, q.Root)
	case "stat":
		a.Entries, err = l.Stat(ctx, q.Root, q.Rels)
	case "read":
		a.Data, err = l.Read(ctx, q.Path, q.Off, q.N)
	case "readmany":
		a.Files, err = l.ReadMany(ctx, q.Paths)
	case "put":
		err = l.Put(ctx, q.Path, q.Off, q.Data, q.Final)
	case "putmany":
		err = l.PutMany(ctx, q.Files)
	case "append":
		at := int64(-1) // an older sync: append as asked
		if q.Check {
			at = q.Off
		}
		a.N, a.Entry, err = l.Append(ctx, q.Path, at, q.Data)
	case "remove":
		err = l.Remove(ctx, q.Root, q.Path)
	case "symlink":
		err = l.Symlink(ctx, q.Path, q.Path2)
	case "hash":
		a.S1, err = l.Hash(ctx, q.Path, q.Tr)
	case "lines":
		a.Lines, err = l.Lines(ctx, q.Path, q.N, q.Tr)
	case "exec":
		var stdin []byte
		if q.HasStdin {
			stdin = q.Data
			if stdin == nil {
				stdin = []byte{}
			}
		}
		a.Data, a.Code, err = l.Exec(ctx, q.Root, q.Args, stdin, q.StdinFile, q.StdoutFile)
	case "clean":
		a.Blobs, err = l.CleanTracked(ctx, q.Root)
	case "materialize":
		var n int
		n, err = l.Materialize(ctx, q.Root, q.Path, q.Blobs)
		a.N = int64(n)
	case "convdirs":
		a.Strs, err = l.ConvDirs(ctx, q.Path, q.Path2)
	default:
		err = fmt.Errorf("the agent doesn't know %q (an older agent?)", q.Op)
	}
	if err != nil {
		a.Err = err.Error()
	}
	return a
}

// ---------- this computer's side ----------

// Remote is a machine as an Endpoint, through its agent.
type Remote struct {
	name   string
	out    *frameWriter
	closer func() error

	mu      sync.Mutex
	next    uint64
	waiting map[uint64]chan rpcResp
	watches map[uint64]*watchQueue
	dead    error
	done    chan struct{}
}

// NewRemote talks to an agent reading r and writing w (an ssh session's output and input);
// closer ends the session.
func NewRemote(name string, r io.Reader, w io.Writer, closer func() error) *Remote {
	c := &Remote{name: name, out: newFrameWriter(w), closer: closer,
		waiting: map[uint64]chan rpcResp{}, watches: map[uint64]*watchQueue{}, done: make(chan struct{})}
	go c.read(gob.NewDecoder(&frameReader{r: bufio.NewReaderSize(r, 1<<16)}))
	return c
}

func (c *Remote) read(dec *gob.Decoder) {
	var err error
	for {
		var a rpcResp
		if err = dec.Decode(&a); err != nil {
			break
		}
		c.mu.Lock()
		if a.Event {
			// Kept until the sync reads it, however long it is busy (a first copy).
			if q := c.watches[a.ID]; q != nil {
				q.add(a.Strs, a.Rescan)
			}
			c.mu.Unlock()
			continue
		}
		ch := c.waiting[a.ID]
		delete(c.waiting, a.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- a
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = errors.New("the connection to the machine ended")
	}
	c.mu.Lock()
	c.dead = err
	for id, ch := range c.waiting {
		close(ch)
		delete(c.waiting, id)
	}
	for id, q := range c.watches {
		q.close()
		delete(c.watches, id)
	}
	c.mu.Unlock()
	close(c.done)
}

// Done is closed when the connection ends; Err then says why.
func (c *Remote) Done() <-chan struct{} { return c.done }

func (c *Remote) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dead
}

func (c *Remote) call(ctx context.Context, q rpcReq) (rpcResp, error) {
	ch := make(chan rpcResp, 1)
	c.mu.Lock()
	if c.dead != nil {
		c.mu.Unlock()
		return rpcResp{}, c.dead
	}
	c.next++
	q.ID = c.next
	c.waiting[q.ID] = ch
	c.mu.Unlock()
	if err := c.out.send(q); err != nil {
		c.mu.Lock()
		delete(c.waiting, q.ID)
		c.mu.Unlock()
		return rpcResp{}, err
	}
	select {
	case a, ok := <-ch:
		if !ok {
			return rpcResp{}, c.Err()
		}
		if a.Err != "" {
			return a, errors.New(a.Err)
		}
		return a, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.waiting, q.ID)
		c.mu.Unlock()
		return rpcResp{}, ctx.Err()
	}
}

func (c *Remote) Name() string { return c.name }
func (c *Remote) Close() error {
	if c.closer != nil {
		return c.closer()
	}
	return nil
}

func (c *Remote) Info(ctx context.Context) (string, string, error) {
	a, err := c.call(ctx, rpcReq{Op: "info"})
	return a.S1, a.S2, err
}

func (c *Remote) Scan(ctx context.Context, root string) ([]Entry, error) {
	a, err := c.call(ctx, rpcReq{Op: "scan", Root: root})
	return a.Entries, err
}

func (c *Remote) Stat(ctx context.Context, root string, rels []string) ([]Entry, error) {
	a, err := c.call(ctx, rpcReq{Op: "stat", Root: root, Rels: rels})
	return a.Entries, err
}

func (c *Remote) Read(ctx context.Context, p string, off, n int64) ([]byte, error) {
	a, err := c.call(ctx, rpcReq{Op: "read", Path: p, Off: off, N: n})
	return a.Data, err
}

func (c *Remote) ReadMany(ctx context.Context, ps []string) ([]FileData, error) {
	a, err := c.call(ctx, rpcReq{Op: "readmany", Paths: ps})
	return a.Files, err
}

func (c *Remote) Put(ctx context.Context, p string, off int64, data []byte, final *Meta) error {
	_, err := c.call(ctx, rpcReq{Op: "put", Path: p, Off: off, Data: data, Final: final})
	return err
}

func (c *Remote) PutMany(ctx context.Context, files []FileData) error {
	_, err := c.call(ctx, rpcReq{Op: "putmany", Files: files})
	return err
}

func (c *Remote) Append(ctx context.Context, p string, at int64, data []byte) (int64, Entry, error) {
	a, err := c.call(ctx, rpcReq{Op: "append", Path: p, Data: data, Off: at, Check: at >= 0})
	return a.N, a.Entry, err
}

func (c *Remote) Remove(ctx context.Context, root, p string) error {
	_, err := c.call(ctx, rpcReq{Op: "remove", Root: root, Path: p})
	return err
}

func (c *Remote) Symlink(ctx context.Context, p, target string) error {
	_, err := c.call(ctx, rpcReq{Op: "symlink", Path: p, Path2: target})
	return err
}

func (c *Remote) Hash(ctx context.Context, p string, tr *Translate) (string, error) {
	a, err := c.call(ctx, rpcReq{Op: "hash", Path: p, Tr: tr})
	return a.S1, err
}

func (c *Remote) Lines(ctx context.Context, p string, k int64, tr *Translate) (LineInfo, error) {
	a, err := c.call(ctx, rpcReq{Op: "lines", Path: p, N: k, Tr: tr})
	return a.Lines, err
}

func (c *Remote) Exec(ctx context.Context, dir string, args []string, stdin []byte, stdinFile, stdoutFile string) ([]byte, int, error) {
	a, err := c.call(ctx, rpcReq{Op: "exec", Root: dir, Args: args, Data: stdin, HasStdin: stdin != nil, StdinFile: stdinFile, StdoutFile: stdoutFile})
	if err != nil {
		return nil, -1, err
	}
	return a.Data, a.Code, nil
}

func (c *Remote) CleanTracked(ctx context.Context, wt string) ([]Blob, error) {
	a, err := c.call(ctx, rpcReq{Op: "clean", Root: wt})
	return a.Blobs, err
}

func (c *Remote) Materialize(ctx context.Context, repo, wt string, blobs []Blob) (int, error) {
	a, err := c.call(ctx, rpcReq{Op: "materialize", Root: repo, Path: wt, Blobs: blobs})
	return int(a.N), err
}

func (c *Remote) ConvDirs(ctx context.Context, prefix, folder string) ([]string, error) {
	a, err := c.call(ctx, rpcReq{Op: "convdirs", Path: prefix, Path2: folder})
	return a.Strs, err
}

func (c *Remote) Watch(ctx context.Context, roots []string) (<-chan []string, error) {
	q := newWatchQueue(ctx, 0) // the agent gathers news itself
	c.mu.Lock()
	if c.dead != nil {
		c.mu.Unlock()
		q.close()
		return nil, c.dead
	}
	c.next++
	id := c.next
	ans := make(chan rpcResp, 1)
	c.waiting[id] = ans
	c.watches[id] = q
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.waiting, id)
		delete(c.watches, id)
		c.mu.Unlock()
		q.close()
	}
	if err := c.out.send(rpcReq{ID: id, Op: "watch", Paths: roots}); err != nil {
		forget()
		return nil, err
	}
	select {
	case a, ok := <-ans:
		if !ok {
			return nil, c.Err()
		}
		if a.Err != "" {
			forget()
			return nil, errors.New(a.Err)
		}
	case <-ctx.Done():
		forget()
		return nil, ctx.Err()
	}
	go func() {
		select {
		case <-ctx.Done():
			forget()
		case <-c.done:
		}
	}()
	return q.out, nil
}
