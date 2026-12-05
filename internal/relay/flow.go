package relay

import (
	"sync"
	"time"
)

// flow decides how much output may be on its way to this computer at once: what the link
// delivered in the last 0.4 s at its best lately (or two round trips' worth, on a link
// slower to answer than that), and never less than 64 KB, so a whole redraw goes in one go.
// So when the line is what holds things up, the pane is at most about that far behind; and
// as the window doesn't follow the round trip (which grows with the queue this very output
// makes), it can't feed on itself. Throughput is measured over a second of
// acknowledgements, which smooths out a jittery line (a round trip that jumps between 100
// and 500 ms would make a window sized from single round trips collapse).
type flow struct {
	mu   sync.Mutex
	cond *sync.Cond
	now  func() time.Time

	sent, acked int64
	sends       []sendRec // what is out: where each piece ends and when it went
	acks        []ackRec  // the last second's acknowledgements
	rtt         extreme   // fastest round trip lately
	rate        extreme   // best throughput lately, bytes per second
	window      int64
	closed      bool
}

type sendRec struct {
	end int64
	at  time.Time
}

type ackRec struct {
	total int64
	at    time.Time
}

const (
	minWindow  = 64 << 10
	maxWindow  = 4 << 20
	horizon    = 400 * time.Millisecond
	filterSpan = 10 * time.Second
)

func newFlow(now func() time.Time) *flow {
	f := &flow{now: now, window: minWindow, rtt: extreme{span: filterSpan}, rate: extreme{span: filterSpan, max: true}}
	f.cond = sync.NewCond(&f.mu)
	return f
}

// room waits until less than the window is unacknowledged and says how much more may go
// now. false: the flow is closed.
func (f *flow) room() (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for !f.closed && f.sent-f.acked >= f.window {
		f.cond.Wait()
	}
	if f.closed {
		return 0, false
	}
	return int(f.window - (f.sent - f.acked)), true
}

func (f *flow) onSend(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// (After an idle spell the first throughput measured is low, spread over the idle time:
	// the filter keeps the best one, so it doesn't count.)
	f.sent += int64(n)
	f.sends = append(f.sends, sendRec{end: f.sent, at: f.now()})
}

func (f *flow) onAck(total int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if total <= f.acked || total > f.sent {
		return
	}
	now := f.now()
	i := 0
	for i < len(f.sends) && f.sends[i].end <= total {
		i++
	}
	if i > 0 {
		f.rtt.add(float64(now.Sub(f.sends[i-1].at)), now)
		f.sends = append(f.sends[:0], f.sends[i:]...)
	}
	if len(f.acks) == 0 {
		f.acks = append(f.acks, ackRec{f.acked, now})
	}
	f.acks = append(f.acks, ackRec{total, now})
	for len(f.acks) > 2 && now.Sub(f.acks[1].at) >= time.Second {
		f.acks = f.acks[1:]
	}
	if span := now.Sub(f.acks[0].at); span >= 200*time.Millisecond {
		f.rate.add(float64(total-f.acks[0].total)/span.Seconds(), now)
	}
	f.acked = total
	f.window = f.target(now)
	f.cond.Broadcast()
}

func (f *flow) target(now time.Time) int64 {
	rate, ok := f.rate.get(now)
	if !ok {
		return f.window
	}
	h := horizon
	if rtt, ok := f.rtt.get(now); ok && 2*time.Duration(rtt) > h {
		h = 2 * time.Duration(rtt)
	}
	return min(max(int64(rate*h.Seconds()), minWindow), maxWindow)
}

func (f *flow) close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	f.cond.Broadcast()
}

func (f *flow) inFlight() (int64, int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent - f.acked, f.window
}

// extreme is the smallest (or largest) value seen in the last span to two spans.
type extreme struct {
	span          time.Duration
	max           bool
	cur, prev     float64
	curOK, prevOK bool
	start         time.Time
}

func (e *extreme) roll(now time.Time) {
	switch d := now.Sub(e.start); {
	case e.start.IsZero() || d >= 2*e.span:
		e.curOK, e.prevOK, e.start = false, false, now
	case d >= e.span:
		e.prev, e.prevOK, e.curOK = e.cur, e.curOK, false
		e.start = e.start.Add(e.span)
	}
}

func (e *extreme) better(a, b float64) bool {
	if e.max {
		return a > b
	}
	return a < b
}

func (e *extreme) add(v float64, now time.Time) {
	e.roll(now)
	if !e.curOK || e.better(v, e.cur) {
		e.cur, e.curOK = v, true
	}
}

func (e *extreme) get(now time.Time) (float64, bool) {
	e.roll(now)
	switch {
	case e.curOK && e.prevOK:
		if e.better(e.prev, e.cur) {
			return e.prev, true
		}
		return e.cur, true
	case e.curOK:
		return e.cur, true
	case e.prevOK:
		return e.prev, true
	}
	return 0, false
}
