package wsync

import (
	"context"
	"sync"
	"time"
)

// watchQueueMax is how many changed paths a watch keeps for a reader that is away; past it, the
// reader is told to look everything over instead.
const watchQueueMax = 100_000

// watchQueue holds a watcher's news until its reader takes it: each changed path once, or "look
// everything over" (nil) when the watcher lost some or too many piled up. The watcher never
// waits and nothing is lost while the reader is busy (a first copy that takes many minutes):
// what changed meanwhile is all there when it comes back, gathered in one batch.
//
// (A channel of batches did this before, and when it was full even the call to look everything
// over didn't fit: news was dropped without a word.)
type watchQueue struct {
	out   chan []string // what the reader reads; closed when the watch ends
	kick  chan struct{}
	done  chan struct{}
	once  sync.Once
	delay time.Duration // news is gathered this long before it goes

	mu     sync.Mutex
	seen   map[string]bool
	list   []string
	rescan bool
}

func newWatchQueue(ctx context.Context, delay time.Duration) *watchQueue {
	q := &watchQueue{out: make(chan []string), kick: make(chan struct{}, 1), done: make(chan struct{}),
		delay: delay, seen: map[string]bool{}}
	go q.pump(ctx)
	return q
}

// add takes news: paths that changed, or (rescan) that the watcher lost some.
func (q *watchQueue) add(paths []string, rescan bool) {
	q.mu.Lock()
	switch {
	case rescan || q.rescan:
		q.rescan = true
		q.seen, q.list = map[string]bool{}, nil
	default:
		for _, p := range paths {
			if !q.seen[p] {
				q.seen[p] = true
				q.list = append(q.list, p)
			}
		}
		if len(q.list) > watchQueueMax {
			q.rescan = true
			q.seen, q.list = map[string]bool{}, nil
		}
	}
	q.mu.Unlock()
	select {
	case q.kick <- struct{}{}:
	default:
	}
}

// take is all the news so far (nil: look everything over), and whether there was any.
func (q *watchQueue) take() ([]string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.rescan {
		q.rescan = false
		return nil, true
	}
	if len(q.list) == 0 {
		return nil, false
	}
	b := q.list
	q.seen, q.list = map[string]bool{}, nil
	return b, true
}

func (q *watchQueue) pump(ctx context.Context) {
	defer close(q.out)
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.done:
			return
		case <-q.kick:
		}
		if q.delay > 0 {
			select {
			case <-ctx.Done():
				return
			case <-q.done:
				return
			case <-time.After(q.delay):
			}
		}
		b, ok := q.take()
		if !ok {
			continue
		}
		select {
		case q.out <- b:
		case <-ctx.Done():
			return
		case <-q.done:
			return
		}
	}
}

// close ends the watch: its reader sees out closed.
func (q *watchQueue) close() { q.once.Do(func() { close(q.done) }) }
