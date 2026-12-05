// sky-agent is the small program sky runs on a machine to keep a folder the same as one on
// your computer (internal/wsync): it looks at, reads, writes and watches files there, and runs
// git, as asked over its standard input and output (an ssh connection). It also relays panes
// to Lungo (pty: internal/relay) and lungo-control to Claude Code there (mcp).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"skybuild/internal/control/bridge"
	"skybuild/internal/relay"
	"skybuild/internal/wsync"
)

func main() {
	if len(os.Args) < 2 || (os.Args[1] != "serve" && os.Args[1] != "mcp" && os.Args[1] != "pty") {
		fmt.Fprintln(os.Stderr, "usage: sky-agent serve   (sky starts it over ssh)\n       sky-agent mcp     (lungo-control for Claude Code here, through the Mac)\n       sky-agent pty --cols N --rows N -- program…   (a pane, relayed to Lungo)")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if os.Args[1] == "pty" {
		fs := flag.NewFlagSet("pty", flag.ExitOnError)
		cols := fs.Int("cols", 120, "columns")
		rows := fs.Int("rows", 32, "rows")
		term := fs.String("term", "xterm-256color", "TERM for the program")
		fs.Parse(os.Args[2:])
		code, err := relay.Serve(ctx, os.Stdin, os.Stdout, relay.Options{Cols: *cols, Rows: *rows, Env: []string{"TERM=" + *term}, Args: fs.Args()})
		if err != nil {
			fmt.Fprintln(os.Stderr, "sky-agent:", err)
		}
		stop()
		os.Exit(code)
	}
	run := wsync.Serve
	if os.Args[1] == "mcp" {
		run = bridge.Run
	}
	if err := run(ctx, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "sky-agent:", err)
		os.Exit(1)
	}
}
