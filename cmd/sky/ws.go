package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"skybuild/internal/control"
	"skybuild/internal/engine"
	"skybuild/internal/paths"
	"skybuild/internal/wsync"
)

// sky ws: synced folders (a folder here and on a machine, the same both ways, live).

func wsCmd() *cobra.Command {
	c := &cobra.Command{
		Use:     "ws",
		Aliases: []string{"workspace"},
		Short:   "Keep a folder the same here and on a machine, both ways: code, git and Claude conversations",
		Long: `A synced folder is a folder on this computer and its twin on a machine, kept the same both ways
as they change: the files, the git history and branches, and the Claude Code conversations that
ran in it, so ` + "`claude --resume`" + ` (or /resume) lists the same conversations on both and any can go
on in either place.

The first time, a git repository is fetched on the machine from its origin and the files git has
are written there from git, so only what the origin doesn't have goes from here. Dependency
folders (node_modules, .venv, .next…) are each side's own. A file changed on both sides keeps
the newer copy; the other goes to ~/.skybuild/conflicts.

Lungo keeps synced folders in sync while it runs; ` + "`sky ws run`" + ` does it from a terminal.`,
		Example: `  sky ws add dev ~/code/app     # pair ~/code/app with the same place on dev
  sky ws run                     # keep every pair in sync (Ctrl-C to stop)
  sky ws ls`,
	}
	c.AddCommand(wsAddCmd(), wsLsCmd(), wsRunCmd(), wsRmCmd())
	return c
}

func wsAddCmd() *cobra.Command {
	var remote string
	var now bool
	c := &cobra.Command{
		Use:   "add <machine> [folder]",
		Short: "Pair a folder (default: this one) with the same place on a machine",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 2 {
				dir = args[1]
			}
			f, err := eng.AddSyncedFolder(cmd.Context(), args[0], dir, remote)
			if err != nil {
				return err
			}
			if jsonOut {
				return printJSON(f)
			}
			fmt.Printf("%s %s ⇄ %s:%s  %s\n", sGreen.Render("✓"), paths.Tilde(f.Local), f.Machine, f.Remote, sDim.Render(f.ID))
			if !now {
				fmt.Println(sDim.Render("  Lungo keeps it in sync while it runs; or run `sky ws run`."))
				return nil
			}
			return runSynced(cmd.Context(), []engine.SyncedFolder{f})
		},
	}
	c.Flags().StringVar(&remote, "remote", "", "the folder's path on the machine (default: the same place under its home)")
	c.Flags().BoolVar(&now, "run", false, "start keeping it in sync now, in this terminal")
	return c
}

func wsLsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ls",
		Short: "List synced folders",
		RunE: func(cmd *cobra.Command, args []string) error {
			list := engine.SyncStatuses()
			if jsonOut {
				return printJSON(list)
			}
			if len(list) == 0 {
				fmt.Println(sDim.Render("No synced folders. Add one: sky ws add <machine> [folder]"))
				return nil
			}
			for _, s := range list {
				fmt.Printf("%s  %s ⇄ %s:%s\n", sBold.Render(s.ID), paths.Tilde(s.Local), s.Machine, s.Remote)
			}
			return nil
		},
	}
}

func wsRmCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rm <id>",
		Short: "Stop keeping a folder in sync (both copies stay as they are)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := engine.RemoveSyncedFolder(args[0]); err != nil {
				return err
			}
			fmt.Println(sGreen.Render("✓ ") + "no longer kept in sync; both copies stay")
			return nil
		},
	}
}

func wsRunCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "run [id…]",
		Short: "Keep synced folders in sync, here in this terminal, until Ctrl-C",
		RunE: func(cmd *cobra.Command, args []string) error {
			list, err := engine.SyncedFolders()
			if err != nil {
				return err
			}
			var pick []engine.SyncedFolder
			for _, f := range list {
				if len(args) == 0 || contains(args, f.ID) || contains(args, f.Machine) {
					pick = append(pick, f)
				}
			}
			if len(pick) == 0 {
				return fmt.Errorf("no synced folders to run (sky ws add <machine> [folder])")
			}
			return runSynced(cmd.Context(), pick)
		},
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// runSynced keeps pairs in sync, printing what happens, until ctx ends.
func runSynced(ctx context.Context, list []engine.SyncedFolder) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	errs := map[string]error{}
	for _, f := range list {
		f := f
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := paths.Tilde(f.Local)
			last := ""
			err := eng.KeepSynced(ctx, f, func(level, msg string) {
				line := fmt.Sprintf("%s %s %s", sDim.Render(time.Now().Format("15:04:05")), sBold.Render(name), msg)
				switch level {
				case "warn":
					line = fmt.Sprintf("%s %s %s", sDim.Render(time.Now().Format("15:04:05")), sBold.Render(name), sRed.Render(msg))
				case "step":
					if msg == last {
						return
					}
					last = msg
				}
				fmt.Fprintln(os.Stderr, line)
			})
			if err != nil {
				mu.Lock()
				errs[f.ID] = err
				mu.Unlock()
			}
		}()
	}
	// Images copied here paste into Claude on those machines (engine.ShareClipboard).
	var machines []string
	for _, f := range list {
		if !contains(machines, f.Machine) {
			machines = append(machines, f.Machine)
		}
	}
	clipLog := func(level, msg string) {
		if level != "info" {
			fmt.Fprintf(os.Stderr, "%s %s %s\n", sDim.Render(time.Now().Format("15:04:05")), sBold.Render("clipboard"), sRed.Render(msg))
			return
		}
		fmt.Fprintf(os.Stderr, "%s %s %s\n", sDim.Render(time.Now().Format("15:04:05")), sBold.Render("clipboard"), msg)
	}
	// The same link gives the agents there lungo-control (sky mcp), reaching every device from here.
	ctl := control.New(eng, version)
	go eng.ShareClipboard(ctx, machines, engine.ClipOptions{Log: clipLog, Link: func(ctx context.Context, r wsync.Endpoint, home, machine string) {
		if err := ctl.ServeMachine(ctx, r, home, machine, clipLog); err != nil && ctx.Err() == nil {
			clipLog("warn", fmt.Sprintf("lungo-control for %s: %v", machine, err))
		}
	}})
	// Texts to the person's phone when a session needs them and they're away (sky texts; off
	// unless they turned it on, and Lungo runs it instead when it got there first).
	go ctl.RunTexts(ctx, control.TextsOptions{By: "sky ws run", Log: func(level, msg string) {
		if level != "info" {
			msg = sRed.Render(msg)
		}
		fmt.Fprintf(os.Stderr, "%s %s %s\n", sDim.Render(time.Now().Format("15:04:05")), sBold.Render("texts"), msg)
	}})
	// Say when everything is in sync, once each time it gets there.
	go func() {
		said := map[string]string{}
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			for _, s := range engine.SyncStatuses() {
				if !s.Running {
					continue
				}
				st := s.Status.State
				if st == "watching" && said[s.ID] != "watching" {
					fmt.Fprintf(os.Stderr, "%s %s %s  %s\n", sDim.Render(time.Now().Format("15:04:05")), sBold.Render(paths.Tilde(s.Local)),
						sGreen.Render("in sync with "+s.Machine+", watching"), sDim.Render(fmt.Sprintf("%d files · ↑%s ↓%s", s.Status.Files, size(s.Status.Up), size(s.Status.Down))))
				}
				said[s.ID] = st
			}
		}
	}()
	wg.Wait()
	if len(errs) > 0 {
		var b strings.Builder
		for id, err := range errs {
			fmt.Fprintf(&b, "%s: %v; ", id, err)
		}
		return fmt.Errorf("%s", strings.TrimSuffix(b.String(), "; "))
	}
	return nil
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}
