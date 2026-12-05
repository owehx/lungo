//go:build !darwin && !linux

package wsync

import "os"

// lockFile: no lock between processes here (appends in this process are still one at a time).
func lockFile(*os.File) error { return nil }
