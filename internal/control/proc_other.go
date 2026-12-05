//go:build !unix

package control

import (
	"os"
	"os/exec"
)

func ownGroup(*exec.Cmd) {}

func localSocket() string {
	if s := os.Getenv("SKY_TMUX_SOCKET"); s != "" {
		return s
	}
	return "skybuild"
}
