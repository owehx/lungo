package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"skybuild/internal/engine"
	"skybuild/internal/events"
	"skybuild/internal/model"
	"skybuild/internal/provider/gcp"
)

// machineCopier is the part of the engine `sky copy` uses.
type machineCopier interface {
	PlanCopy(ctx context.Context, o engine.CopyOptions) (*gcp.CopyPlan, error)
	Copy(ctx context.Context, p *gcp.CopyPlan, r events.Reporter) (*model.Machine, error)
}

func copyCmd() *cobra.Command {
	var o engine.CopyOptions
	var yes bool
	c := &cobra.Command{
		Use:   "copy <machine> <new-name>",
		Short: "Copy a machine (its disks, without its sessions) into a new one; shows the plan, --yes makes it",
		Long: `Copy a Google Cloud machine into a new one: same boot disk and /home volume, its own
ssh host keys and Tailscale node, and none of the source's tmux or Claude sessions.

Without --yes nothing is created: sky prints the plan (disks, method, time, cost) and stops.`,
		Example: `  sky copy heaven heaven-2                 # the plan only
  sky copy heaven heaven-2 --yes           # make it
  sky copy heaven west --zone us-west1-a --size e2-standard-8 --yes`,
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: completeMachines,
		RunE: func(cmd *cobra.Command, args []string) error {
			o.From, o.Name = args[0], args[1]
			m, err := runCopy(cmd.Context(), eng, o, yes, os.Stdout, progress)
			if err != nil {
				return err
			}
			if m != nil {
				if jsonOut {
					return printJSON(m)
				}
				printReady(m)
			}
			return nil
		},
	}
	f := c.Flags()
	f.StringVar(&o.Zone, "zone", "", "zone for the copy (default: the source's; another zone copies through snapshots)")
	f.StringVar(&o.Size, "size", "", "machine type for the copy (default: the source's), e.g. e2-standard-8")
	f.StringVar(&o.Size, "type", "", "alias for --size")
	f.BoolVarP(&yes, "yes", "y", false, "make the copy (without it, only the plan is shown)")
	_ = f.MarkHidden("type")
	return c
}

// runCopy prints the plan, and makes the copy only when yes.
func runCopy(ctx context.Context, eng machineCopier, o engine.CopyOptions, yes bool, w io.Writer, run func(func(events.Reporter) error) error) (*model.Machine, error) {
	p, err := eng.PlanCopy(ctx, o)
	if err != nil {
		return nil, err
	}
	if !yes {
		if jsonOut {
			enc := json.NewEncoder(w)
			enc.SetIndent("", "  ")
			return nil, enc.Encode(p)
		}
		fmt.Fprintln(w)
		for _, l := range strings.Split(strings.TrimRight(engine.CopyPlanText(p), "\n"), "\n") {
			fmt.Fprintln(w, "  "+l)
		}
		fmt.Fprintln(w)
		fmt.Fprintln(w, "  "+hint("gcloud steps:"))
		for _, l := range engine.CopyCommands(p) {
			fmt.Fprintln(w, "    "+hint(l))
		}
		fmt.Fprintln(w)
		if len(p.Problems) > 0 {
			return nil, fmt.Errorf("nothing was created; fix the above first")
		}
		fmt.Fprintf(w, "  Nothing was created. To make it: %s\n\n", sCode.Render(copyAgain(o)))
		return nil, nil
	}
	if len(p.Problems) > 0 {
		return nil, fmt.Errorf("can't copy %s: %s", o.From, strings.Join(p.Problems, "; "))
	}
	var m *model.Machine
	err = run(func(r events.Reporter) error {
		var err error
		m, err = eng.Copy(ctx, p, r)
		return err
	})
	return m, err
}

func copyAgain(o engine.CopyOptions) string {
	s := "sky copy " + o.From + " " + o.Name
	if o.Zone != "" {
		s += " --zone " + o.Zone
	}
	if o.Size != "" {
		s += " --size " + o.Size
	}
	return s + " --yes"
}
