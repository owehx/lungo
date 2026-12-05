package wsync

import (
	"bufio"
	"context"
	"encoding/gob"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// drain reads a watch's news until n paths came, or a call to look everything over.
func drain(t *testing.T, ch <-chan []string, n int) (map[string]bool, bool) {
	t.Helper()
	got := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for len(got) < n {
		select {
		case b, ok := <-ch:
			if !ok {
				t.Fatal("the watch ended")
			}
			if b == nil {
				return got, true
			}
			for _, p := range b {
				got[p] = true
			}
		case <-deadline:
			return got, false
		}
	}
	return got, false
}

// untilRescan reads a watch's news until a call to look everything over (a batch taken before
// it may come first), and says whether one came.
func untilRescan(ch <-chan []string) bool {
	deadline := time.After(5 * time.Second)
	for {
		select {
		case b, ok := <-ch:
			if !ok {
				return false
			}
			if b == nil {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// A machine's news that came while the sync was busy (a long first copy reads none of it) is
// all there when it looks again: it was dropped once the queue held 256 batches, with no call
// to look everything over either (35 changed files were missed on 2026-12-03).
func TestRemoteWatchKeepsNewsWhileBusy(t *testing.T) {
	toAgentR, toAgentW := io.Pipe()
	fromAgentR, fromAgentW := io.Pipe()
	defer toAgentW.Close()
	defer fromAgentW.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := NewRemote("box", fromAgentR, toAgentW, nil)
	const n = 2000
	sent := make(chan struct{})
	go func() { // the agent: says yes to the watch, then reports n changes one by one
		defer close(sent)
		dec := gob.NewDecoder(&frameReader{r: bufio.NewReader(toAgentR)})
		out := newFrameWriter(fromAgentW)
		var q rpcReq
		if dec.Decode(&q) != nil {
			return
		}
		out.send(rpcResp{ID: q.ID})
		for i := 0; i < n; i++ {
			out.send(rpcResp{ID: q.ID, Event: true, Strs: []string{fmt.Sprintf("/w/f%d", i)}})
		}
	}()
	ch, err := c.Watch(ctx, []string{"/w"})
	if err != nil {
		t.Fatal(err)
	}
	<-sent // nobody read while it all came
	time.Sleep(200 * time.Millisecond)
	got, rescan := drain(t, ch, n)
	if !rescan && len(got) < n {
		t.Fatalf("news of %d of %d changes came, and no call to look everything over", len(got), n)
	}
}

// The queue between a watcher and its reader: every path once, in order, however long the
// reader is away; past its limit, or when the watcher lost news, "look everything over".
func TestWatchQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := newWatchQueue(ctx, 0)
	for i := 0; i < 5000; i++ {
		q.add([]string{fmt.Sprintf("p%d", i%3000)}, false)
	}
	got, rescan := drain(t, q.out, 3000)
	if rescan || len(got) != 3000 {
		t.Fatalf("got %d paths (rescan %v), want 3000", len(got), rescan)
	}
	q.add([]string{"a"}, false)
	q.add(nil, true)
	q.add([]string{"b"}, false)
	if !untilRescan(q.out) {
		t.Fatal("no call to look everything over after lost news")
	}
	for i := 0; i < 3*watchQueueMax; i++ {
		q.add([]string{fmt.Sprint(i)}, false)
	}
	if !untilRescan(q.out) {
		t.Fatal("no call to look everything over past the limit")
	}
	q.add([]string{"c"}, false)
	if b := <-q.out; len(b) != 1 || b[0] != "c" {
		t.Fatalf("then: %v", b)
	}
	q.close()
	if _, ok := <-q.out; ok {
		t.Fatal("still open after close")
	}
}

// muffled is a side whose news is lost (as it was behind a busy sync) while mute is set, and
// whose first copy of files there can be held up (a long first pass).
type muffled struct {
	Endpoint
	mute    atomic.Bool
	once    sync.Once
	holding chan struct{} // closed when the first copy there is held
	release chan struct{} // closed to let it go on
}

func newMuffled(e Endpoint, hold bool) *muffled {
	m := &muffled{Endpoint: e, holding: make(chan struct{}), release: make(chan struct{})}
	m.mute.Store(true)
	if !hold {
		close(m.release)
	}
	return m
}

func (m *muffled) PutMany(ctx context.Context, files []FileData) error {
	m.once.Do(func() {
		close(m.holding)
		<-m.release
	})
	return m.Endpoint.PutMany(ctx, files)
}

func (m *muffled) Watch(ctx context.Context, roots []string) (<-chan []string, error) {
	in, err := m.Endpoint.Watch(ctx, roots)
	if err != nil {
		return nil, err
	}
	q := newWatchQueue(ctx, 0)
	go func() {
		defer q.close()
		for b := range in {
			if !m.mute.Load() {
				q.add(b, b == nil)
			}
		}
	}()
	return q.out, nil
}

// A first pass that takes long is followed at once by a look at everything: a change made
// meanwhile whose news was lost comes over in seconds, not at the next look in 20 minutes.
func TestLongFirstPassLooksAgain(t *testing.T) {
	r := newRig(t)
	ready := make(chan *muffled, 1)
	r.wrapL = func(e Endpoint) Endpoint { return newMuffled(e, false) }
	r.wrapR = func(e Endpoint) Endpoint { m := newMuffled(e, true); ready <- m; return m }
	r.tune = func(s *Syncer) { s.longPass, s.convEvery = 300*time.Millisecond, time.Hour }
	go func() {
		m := <-ready
		<-m.holding
		write(t, filepath.Join(r.rws, "late.txt"), "made during the first copy\n")
		time.Sleep(500 * time.Millisecond)
		close(m.release)
	}()
	r.start()
	defer r.cancel()
	waitFor(t, "late.txt here", func() bool {
		return read(filepath.Join(r.lws, "late.txt")) == "made during the first copy\n"
	})
}

// Between looks at everything, the conversations are looked over often (a cheap look): a line
// whose news was lost comes over in seconds.
func TestConversationsLookedOver(t *testing.T) {
	r := newRig(t)
	r.wrapL = func(e Endpoint) Endpoint { return newMuffled(e, false) }
	r.wrapR = func(e Endpoint) Endpoint { return newMuffled(e, false) }
	r.tune = func(s *Syncer) { s.convEvery = 300 * time.Millisecond }
	r.start()
	defer r.cancel()
	convR := filepath.Join(r.hr, ".claude", "projects", ClaudeProjectName(r.rws))
	convL := filepath.Join(r.hl, ".claude", "projects", ClaudeProjectName(r.lws))
	f, _ := os.OpenFile(filepath.Join(convR, "s1.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"cwd":"` + r.rws + `","n":3}` + "\n")
	f.Close()
	waitFor(t, "the new line here", func() bool {
		return strings.Contains(read(filepath.Join(convL, "s1.jsonl")), `{"cwd":"`+r.lws+`","n":3}`)
	})
	if n := strings.Count(read(filepath.Join(convL, "s1.jsonl")), "\n"); n != 3 {
		t.Errorf("conversation here has %d lines, want 3", n)
	}
}
