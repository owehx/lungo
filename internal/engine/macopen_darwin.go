package engine

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// quarantine marks a file brought from a machine as downloaded, as a browser does: macOS checks
// it (Gatekeeper) before it runs as an app or script.
func quarantine(p string) {
	unix.Setxattr(p, "com.apple.quarantine", []byte(fmt.Sprintf("0081;%08x;Lungo;", time.Now().Unix())), 0)
}

const sourceAttr = "dev.skybuild.source"

// setSource and sourceOf keep, on a copy brought over, what it's a copy of.
func setSource(p, source string) { unix.Setxattr(p, sourceAttr, []byte(source), 0) }

func sourceOf(p string) string {
	b := make([]byte, 4096)
	n, err := unix.Getxattr(p, sourceAttr, b)
	if err != nil {
		return ""
	}
	return string(b[:n])
}

func quarantined(p string) bool {
	b := make([]byte, 256)
	_, err := unix.Getxattr(p, "com.apple.quarantine", b)
	return err == nil
}
