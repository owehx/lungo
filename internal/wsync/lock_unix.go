//go:build darwin || linux

package wsync

import (
	"os"
	"syscall"
)

// lockFile takes an exclusive lock on an open file (flock), for other processes doing the same;
// closing the file lets it go. Writers that don't ask (Claude itself) aren't held up.
func lockFile(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			return err
		}
	}
}
