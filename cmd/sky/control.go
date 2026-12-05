package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/spf13/cobra"

	"skybuild/internal/control"
	"skybuild/internal/control/bridge"
	"skybuild/internal/engine"
)

// mcpCmd is lungo-control on the Mac: Claude Code here starts `sky mcp`. On machines the
// agent's bridge (sky-agent mcp) reaches the same tools through the link sky ws run (or Lungo)
// keeps to each machine.
func mcpCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "mcp",
		Short: "Give Claude Code your computers as one (lungo-control MCP server, over stdio)",
		Long: "Serves the lungo-control MCP server on standard input and output: an agent can run commands, read, write and copy files, and start, read, steer and stop sessions on your Mac and on every machine.\n\n" +
			"`sky mcp register` adds it to Claude Code on this Mac. Machines get it on their own while `sky ws run` (or Lungo) links to them.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctl := control.New(eng, version)
			who := control.Caller{Machine: engine.LocalMachine, Session: bridge.TmuxSession()}
			return control.Serve(cmd.Context(), os.Stdin, os.Stdout, version, control.Instructions, ctl.For(who))
		},
	}
	c.AddCommand(&cobra.Command{
		Use:   "register",
		Short: "Add lungo-control to Claude Code on this Mac (user scope)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			self, err := os.Executable()
			if err != nil {
				return err
			}
			if p, err := filepath.EvalSymlinks(self); err == nil {
				self = p
			}
			cfg, _ := json.Marshal(map[string]any{"type": "stdio", "command": self, "args": []string{"mcp"}})
			exec.CommandContext(cmd.Context(), "claude", "mcp", "remove", "-s", "user", control.ServerName).Run()
			out, err := exec.CommandContext(cmd.Context(), "claude", "mcp", "add-json", "-s", "user", control.ServerName, string(cfg)).CombinedOutput()
			if err != nil {
				return fmt.Errorf("claude mcp add-json: %v: %s", err, out)
			}
			fmt.Printf("%s %s runs %s mcp (new Claude sessions get it)\n", sGreen.Render("✓"), control.ServerName, self)
			return nil
		},
	})
	return c
}
