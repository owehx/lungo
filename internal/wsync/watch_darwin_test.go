//go:build darwin && cgo

package wsync

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// FSEvents news that comes while the sync is busy is kept, however much: past 256 batches it
// was dropped, and so was the call to look everything over.
func TestFSEventsNewsKeptWhileBusy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	ch, err := Local{}.Watch(ctx, []string{dir})
	if err != nil {
		t.Fatal(err)
	}
	fsWatchMu.Lock()
	id := fsWatchNext
	fsWatchMu.Unlock()
	const n = 2000
	for i := 0; i < n; i++ { // as many callbacks, nobody reading
		deliver(id, []string{filepath.Join(dir, fmt.Sprint("f", i))}, false)
	}
	if got, rescan := drain(t, ch, n); rescan || len(got) < n {
		t.Fatalf("news of %d of %d changes came (rescan %v)", len(got), n, rescan)
	}
	// Dropped events (MustScanSubDirs, UserDropped, KernelDropped): look everything over.
	for i := 0; i < 300; i++ {
		deliver(id, []string{filepath.Join(dir, "x")}, i == 299)
	}
	if !untilRescan(ch) {
		t.Fatal("no call to look everything over after dropped events")
	}
}
