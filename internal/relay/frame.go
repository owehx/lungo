// Package relay carries a pane's terminal between a machine and this computer so that a slow
// or bad link shows a slightly old screen instead of a frozen one.
//
// Over plain `ssh -t`, everything a program draws is queued in ssh and TCP buffers, often
// megabytes of them, and the screen can only catch up as fast as the link drains that queue:
// a scroll or a burst of output on a congested line leaves the pane seconds behind, and every
// keystroke waits behind it. Here the machine's side (sky-agent pty) runs the program in a
// pseudo-terminal of its own and lets only about one round trip's worth of output be on the
// way: what the link can carry, as measured from this side's acknowledgements. When that much
// is out, it stops reading. tmux, which draws every pane, then notices its terminal isn't
// keeping up and, instead of queueing more, skips to drawing the latest screen once there is
// room (its tty "block" mode). So the pane is never more than about a round trip behind.
//
// The stream is ssh's standard input and output (no remote pty, -T), in frames: a type byte, a
// length (uvarint) and the payload. Before the first frame the machine writes a marker line;
// anything printed before it (a shell's error, a missing agent) is shown in the pane as is.
package relay

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
)

const (
	frameData   = 'D' // machine → here: terminal output
	frameExit   = 'X' // machine → here: the program ended (payload: exit code)
	frameInput  = 'I' // here → machine: typed bytes
	frameAck    = 'A' // here → machine: output shown so far (payload: total bytes)
	frameResize = 'R' // here → machine: columns, rows
)

// marker starts the framed stream (version 1).
const marker = "\x00sky-relay/1\n"

const maxFrame = 1 << 20

func writeFrame(w io.Writer, t byte, p []byte) error {
	var hdr [1 + binary.MaxVarintLen64]byte
	hdr[0] = t
	n := 1 + binary.PutUvarint(hdr[1:], uint64(len(p)))
	b := make([]byte, 0, n+len(p))
	b = append(append(b, hdr[:n]...), p...)
	_, err := w.Write(b)
	return err
}

func readFrame(r *bufio.Reader) (byte, []byte, error) {
	t, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return 0, nil, err
	}
	if n > maxFrame {
		return 0, nil, errors.New("relay: frame too big")
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	return t, p, nil
}

func uvarints(vals ...uint64) []byte {
	b := make([]byte, 0, len(vals)*binary.MaxVarintLen64)
	for _, v := range vals {
		b = binary.AppendUvarint(b, v)
	}
	return b
}

func parseUvarints(p []byte, n int) ([]uint64, bool) {
	out := make([]uint64, 0, n)
	for i := 0; i < n; i++ {
		v, k := binary.Uvarint(p)
		if k <= 0 {
			return nil, false
		}
		out = append(out, v)
		p = p[k:]
	}
	return out, true
}
