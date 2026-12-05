//go:build darwin || linux

package wsync

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Appends wait for another process appending to the same file (flock): the app and `sky ws
// run` may keep two pairs of the same folder.
func TestAppendWaitsForFileLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	write(t, p, "a\n")
	f, err := os.Open(p) // as another process would hold it
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := Local{}.Append(context.Background(), p, 2, []byte("b\n"))
		done <- err
	}()
	select {
	case <-done:
		t.Fatal("appended while another process held the file")
	case <-time.After(300 * time.Millisecond):
	}
	f.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting after the lock was let go")
	}
	if got := read(p); got != "a\nb\n" {
		t.Fatalf("file: %q", got)
	}
}
