package engine

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// SKY_LIVE_HISTORY=<machine>:<session> fetches a pane's history and says how big and how fast
// (nothing of what it says is printed).
func TestPaneHistoryLive(t *testing.T) {
	where := os.Getenv("SKY_LIVE_HISTORY")
	machine, session, ok := strings.Cut(where, ":")
	if !ok {
		t.Skip("SKY_LIVE_HISTORY=<machine>:<session> runs it")
	}
	e := New()
	for _, n := range []int{300, 3000} {
		start := time.Now()
		h, err := e.PaneHistory(context.Background(), machine, session, n)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%d lines asked: %d lines, %d KB, colours: %v, in %v", n, strings.Count(h, "\n"), len(h)>>10, strings.Contains(h, "\x1b["), time.Since(start))
	}
}
