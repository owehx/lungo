package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"skybuild/internal/logins"
)

func loginsCmd() *cobra.Command {
	var check bool
	c := &cobra.Command{
		Use:   "logins",
		Short: "Every CLI signed in on this computer (GitHub, Google Cloud, AWS, Vercel, Modal…) and its accounts",
		Long: `Lists the command-line tools signed in on this computer with every account each one has,
which is active and how to run one command as any of them. --check asks each service whether
the accounts still work. The same list is what agents get as the cli-logins skill.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			list := eng.Logins
			if check {
				list = eng.CheckLogins
			}
			tools, err := list(cmd.Context())
			if err != nil {
				return err
			}
			if jsonOut {
				return printJSON(tools)
			}
			var rows [][]string
			for _, t := range tools {
				for i, a := range t.Accounts {
					name := t.Label
					if i > 0 {
						name = ""
					}
					who := a.Name
					if a.Label != "" {
						who = a.Label + sDim.Render(" "+a.Name)
					}
					state := ""
					switch {
					case a.State == "expired":
						state = sAmber.Render("signed out")
					case a.State == "error":
						state = sRed.Render(a.Problem)
					case a.Active && len(t.Accounts) > 1:
						state = sGreen.Render("active")
					}
					rows = append(rows, []string{name, who, sDim.Render(a.Detail), state})
				}
			}
			if len(rows) == 0 {
				fmt.Println(hint("No CLI is signed in here yet."))
				return nil
			}
			table(os.Stdout, []string{"TOOL", "ACCOUNT", "", ""}, rows)
			if !check {
				fmt.Println(hint("\nsky logins --check asks each service whether these still work."))
			}
			return nil
		},
	}
	c.Flags().BoolVar(&check, "check", false, "ask each service whether every account still works")

	c.AddCommand(&cobra.Command{
		Use:   "use <tool> <account>",
		Short: "Make an account the one a tool uses (gh, gcloud, vercel, modal, kubectl…)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			tool, acct, err := findLogin(cmd, args[0], args[1])
			if err != nil {
				return err
			}
			if err := eng.UseLogin(cmd.Context(), tool.ID, acct.ID); err != nil {
				return err
			}
			fmt.Printf("%s now uses %s\n", tool.Label, acct.Name)
			return nil
		},
	})
	c.AddCommand(&cobra.Command{
		Use:   "context",
		Short: "Print what agents are told about the logins (the cli-logins skill)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := eng.LoginsContext(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Print(s)
			return nil
		},
	})
	return c
}

// findLogin finds a tool by id, label or command and an account by id, name or label.
func findLogin(cmd *cobra.Command, tool, account string) (logins.Tool, logins.Account, error) {
	tools, err := eng.Logins(cmd.Context())
	if err != nil {
		return logins.Tool{}, logins.Account{}, err
	}
	for _, t := range tools {
		if !strings.EqualFold(t.ID, tool) && !strings.EqualFold(t.Label, tool) && !strings.EqualFold(t.CLI, tool) {
			continue
		}
		for _, a := range t.Accounts {
			if a.ID == account || strings.EqualFold(a.Name, account) || a.Label != "" && strings.EqualFold(a.Label, account) {
				return t, a, nil
			}
		}
		return t, logins.Account{}, fmt.Errorf("%s has no account %q", t.Label, account)
	}
	return logins.Tool{}, logins.Account{}, fmt.Errorf("no signed-in tool %q (try sky logins)", tool)
}
