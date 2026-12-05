package main

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"skybuild/internal/control"
	"skybuild/internal/paths"
)

// sky texts: a text to the person's phone when a session needs them and they're away from the
// Mac; what they text back goes into that session (control/texts.go).

func textsCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "texts",
		Short: "Text your phone when a session needs you and you're away; your reply answers it",
		Long: `When a Claude session on any device has waited for you a while and this Mac is locked or
untouched, a text goes to your own iMessage address. Text back "<n> <answer>" (or just the answer,
for the latest one) and it's typed into that session, with Enter; a short text says where it went.

Texts the bridge sends start with ` + control.TextMark + `. It reads only the thread with your own
address, and acts on a reply only while something it texted about is recent: other notes to
yourself are left alone. Off until you turn it on; Lungo or ` + "`sky ws run`" + ` sends them while
either runs (one of them, never both).`,
		Example: `  sky texts on --to +15551234567    # your own number (or Apple ID email)
  sky texts on --after 5m           # text after 5 minutes of waiting
  sky texts status
  sky texts off`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return textsStatus() },
	}
	c.AddCommand(textsOnCmd(), textsOffCmd(), &cobra.Command{
		Use:   "status",
		Short: "Whether texts are on, where they go, and what's waiting",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, args []string) error { return textsStatus() },
	})
	return c
}

func textsOnCmd() *cobra.Command {
	var to string
	var after, idle time.Duration
	var perHour int
	c := &cobra.Command{
		Use:   "on",
		Short: "Turn texts on (to your own iMessage address)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := control.LoadTexts()
			if err != nil {
				return err
			}
			if to == "" {
				to = cfg.To
			}
			if to == "" {
				return fmt.Errorf("say where texts go: --to <your own iMessage address, a phone number or email>")
			}
			addr, own, err := control.TextsHandle(cmd.Context(), to)
			if err != nil {
				return err
			}
			cfg.On, cfg.To = true, addr
			if cmd.Flags().Changed("after") {
				cfg.WaitSecs = int(after.Seconds())
			}
			if cmd.Flags().Changed("idle") {
				cfg.IdleSecs = int(idle.Seconds())
			}
			if cmd.Flags().Changed("per-hour") {
				cfg.PerHour = perHour
			}
			if err := control.SaveTexts(cfg); err != nil {
				return err
			}
			if jsonOut {
				return printJSON(cfg)
			}
			fmt.Printf("%s texts on, to %s\n", sGreen.Render("✓"), sBold.Render(addr))
			if !own {
				fmt.Println(sAmber.Render("  " + addr + " isn't an address your own messages go out from on this Mac. Texts go to it, and what comes back from it is read as your answer."))
			}
			fmt.Printf("  A session that has waited %s while this Mac is locked or untouched for %s gets one text (at most %d an hour), like:\n",
				cfg.Wait(), cfg.Idle(), cfg.Cap())
			fmt.Println("    " + control.TextPrompt("heaven/claude-api", 2, "Claude needs your permission to use Bash", "claude"))
			fmt.Println(sDim.Render(`  Text back "2 <answer>" for that session, or just the answer for the latest one.`))
			fmt.Println(sDim.Render("  Lungo or `sky ws run` sends them while either runs; `sky texts off` stops them."))
			return nil
		},
	}
	c.Flags().StringVar(&to, "to", "", "your own iMessage address: phone number or Apple ID email (default: the one set before)")
	c.Flags().DurationVar(&after, "after", 2*time.Minute, "text when a session has waited this long")
	c.Flags().DurationVar(&idle, "idle", 2*time.Minute, "away: this Mac untouched this long (or its screen locked)")
	c.Flags().IntVar(&perHour, "per-hour", 6, "at most this many texts about sessions an hour")
	return c
}

func textsOffCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "off",
		Short: "Turn texts off",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := control.LoadTexts()
			if err != nil {
				return err
			}
			cfg.On = false
			if err := control.SaveTexts(cfg); err != nil {
				return err
			}
			fmt.Println(sGreen.Render("✓ ") + "texts off")
			return nil
		},
	}
}

func textsStatus() error {
	st, err := control.TextsNow()
	if err != nil {
		return err
	}
	if jsonOut {
		return printJSON(st)
	}
	if !st.On {
		fmt.Println("Texts: " + sBold.Render("off"))
		fmt.Println(sDim.Render("  sky texts on --to <your own iMessage address> texts your phone when a session needs you and you're away."))
		return nil
	}
	fmt.Printf("Texts: %s, to %s\n", sGreen.Render("on"), sBold.Render(st.To))
	fmt.Printf("  after a session waits %s while this Mac is locked or untouched for %s; at most %d an hour (%d in the last one)\n",
		st.Wait(), st.Idle(), st.Cap(), st.LastHour)
	if st.Running {
		fmt.Printf("  sent by %s (pid %d) since %s\n", st.By, st.PID, st.Since.Local().Format("Jan 2 15:04"))
	} else {
		fmt.Println(sAmber.Render("  nothing sends them now: start Lungo or `sky ws run`"))
	}
	for _, s := range st.Sessions {
		what := "texted " + ago(s.Texted)
		if s.Waiting {
			what = "waiting " + time.Since(s.Since).Round(time.Second).String()
			if !s.Texted.IsZero() {
				what += " · texted " + ago(s.Texted)
			}
		}
		fmt.Printf("  %3d  %s  %s\n", s.Number, s.Session, sDim.Render(what))
	}
	fmt.Println(sDim.Render("  log: " + paths.Tilde(paths.Logs()) + "/texts.log"))
	return nil
}
