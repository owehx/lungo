//go:build unix

package control

import (
	"os"
	"os/exec"
	"syscall"
)

// ownGroup puts a command in a process group of its own, stopped whole when it's cancelled
// (a command's own children with it).
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}

func localSocket() string {
	if s := os.Getenv("SKY_TMUX_SOCKET"); s != "" {
		return s
	}
	return "skybuild"
}
