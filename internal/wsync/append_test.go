package wsync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// twoMachines is one folder here paired with two machines (each a folder of this computer with
// a home of its own, at a different path), with a conversation on all three.
type twoMachines struct {
	t        *testing.T
	convL    string    // the conversation here
	convR    [2]string // and on each machine
	pairs    [2]*Syncer
	key      string
	lws, rws [2]string
}

func newTwoMachines(t *testing.T) *twoMachines {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	hl := filepath.Join(base, "hl")
	lws := filepath.Join(hl, "code", "proj")
	os.MkdirAll(lws, 0o755)
	m := &twoMachines{t: t}
	name := ClaudeProjectName(lws)
	m.convL = filepath.Join(hl, ".claude", "projects", name, "s.jsonl")
	m.key = "c/" + name + "/s.jsonl"
	var lines strings.Builder
	for i := 1; i <= 3; i++ {
		fmt.Fprintf(&lines, `{"cwd":"%s","n":%d}`+"\n", lws, i)
	}
	write(t, m.convL, lines.String())
	for i := range m.pairs {
		hr := filepath.Join(base, fmt.Sprintf("m%d", i))
		rws := filepath.Join(hr, "work", fmt.Sprintf("proj%d", i)) // not the same path on both
		os.MkdirAll(rws, 0o755)
		m.convR[i] = filepath.Join(hr, ".claude", "projects", ClaudeProjectName(rws), "s.jsonl")
		write(t, m.convR[i], strings.ReplaceAll(lines.String(), lws, rws))
		s := NewSyncer(Pair{ID: fmt.Sprint(i), Local: lws, Remote: rws}, Local{Home: hl}, Local{Home: hr},
			Options{Log: func(level, msg string) { t.Logf("%s: %s", level, msg) }})
		if err := s.prepare(context.Background()); err != nil {
			t.Fatal(err)
		}
		m.pairs[i] = s
		m.lws[i], m.rws[i] = lws, rws
	}
	for i := range m.pairs { // both pairs in sync: the base says where each side's lines end
		m.reconcile(i, m.item(i))
	}
	return m
}

// item is the conversation as pair i sees it now.
func (m *twoMachines) item(i int) item {
	s := m.pairs[i]
	l, err := s.statKeys(context.Background(), sideL, []string{m.key})
	if err != nil {
		m.t.Fatal(err)
	}
	r, err := s.statKeys(context.Background(), sideR, []string{m.key})
	if err != nil {
		m.t.Fatal(err)
	}
	return item{key: m.key, l: l[0], r: r[0]}
}

func (m *twoMachines) reconcile(i int, it item) {
	if err := m.pairs[i].reconcile(context.Background(), []item{it}); err != nil {
		m.t.Fatal(err)
	}
}

// grow adds the same lines to the conversation on both machines (they reached both from
// somewhere else: one went on there, and the other got them from it).
func (m *twoMachines) grow(from, to int) {
	for i := range m.convR {
		f, err := os.OpenFile(m.convR[i], os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			m.t.Fatal(err)
		}
		for n := from; n < to; n++ {
			fmt.Fprintf(f, `{"cwd":"%s","n":%d}`+"\n", m.rws[i], n)
		}
		f.Close()
	}
}

// check says each line is in every copy once, in order.
func (m *twoMachines) check(upTo int) {
	m.t.Helper()
	for i, p := range []string{m.convL, m.convR[0], m.convR[1]} {
		got := strings.Split(strings.TrimSuffix(read(p), "\n"), "\n")
		if len(got) != upTo-1 {
			m.t.Fatalf("copy %d has %d lines, want %d", i, len(got), upTo-1)
		}
		for n, line := range got {
			if !strings.Contains(line, fmt.Sprintf(`"n":%d}`, n+1)) {
				m.t.Fatalf("copy %d, line %d: %s", i, n+1, line)
			}
		}
	}
}

// The same new lines of a conversation reached two machines paired with the same folder here:
// both pairs appended them here, and a 153-line block was there twice (2026-12-02).
func TestTwoPairsAppendOnce(t *testing.T) {
	m := newTwoMachines(t)
	next := 4

	// Both pairs look before either appends (the race, one after the other).
	m.grow(next, next+153)
	next += 153
	a, b := m.item(0), m.item(1)
	m.reconcile(0, a)
	m.reconcile(1, b)
	m.check(next)

	// One pair brought them here before the other looked: here and that machine both grew by the
	// same lines, which go nowhere.
	m.grow(next, next+20)
	next += 20
	m.reconcile(0, m.item(0))
	m.reconcile(1, m.item(1))
	m.check(next)
	for i := range m.pairs { // and looked at again, all stays the same
		m.reconcile(i, m.item(i))
	}
	m.check(next)

	// At the same time, many times over.
	for round := 0; round < 20; round++ {
		m.grow(next, next+5)
		next += 5
		items := []item{m.item(0), m.item(1)}
		var wg sync.WaitGroup
		for i := range m.pairs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				m.reconcile(i, items[i])
			}(i)
		}
		wg.Wait()
		m.check(next)
	}
	for i := range m.pairs {
		m.reconcile(i, m.item(i))
	}
	m.check(next)
}

// Appending lines the file already has where the caller saw it end, or at its end, adds only
// what isn't there.
func TestAppendAlreadyThere(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	for _, c := range []struct {
		file       string
		at         int64
		data, want string
		before     int64
	}{
		{"a\n", 2, "b\n", "a\nb\n", 2},
		{"a\nb\n", 2, "b\n", "a\nb\n", 2},       // another pair put it there first
		{"a\nb\n", 2, "b\nc\n", "a\nb\nc\n", 2}, // its start: the rest goes
		{"a\nb\nc\n", 2, "b\n", "a\nb\nc\n", 2}, // and more after it
		{"a\nx\nb\n", 2, "b\n", "a\nx\nb\n", 4}, // the file ends with it
		{"a\nxb\n", 2, "b\n", "a\nxb\nb\n", 5},  // not a whole line there
		{"a\nb\n", -1, "b\n", "a\nb\nb\n", 4},   // no check asked
		{"a\nb\n", 4, "b\n", "a\nb\nb\n", 4},    // seen to the end: a line again
		{"", 0, "a\n", "a\n", 0},                // a new file
	} {
		os.Remove(p)
		if c.file != "" {
			write(t, p, c.file)
		}
		before, after, err := Local{}.Append(context.Background(), p, c.at, []byte(c.data))
		if err != nil {
			t.Fatal(err)
		}
		if got := read(p); got != c.want || before != c.before || after.Size != int64(len(c.want)) {
			t.Errorf("%q + %q at %d: %q, before %d, size %d; want %q, before %d", c.file, c.data, c.at, got, before, after.Size, c.want, c.before)
		}
	}
}
