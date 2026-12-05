package engine

// Copying a machine: a new cloud machine whose disks are copies of one you have, for parallel
// work. PlanCopy changes nothing; Copy does it, and only callers that asked first call it.
//
// A copy must not be a second instance of its source: same Tailscale node, same ssh host
// keys, or, worst, the same Claude sessions resumed on two machines, which corrupts their
// conversations. Its first boot throws those away while it is cut off from the internet
// (see gcp/copy.go), and sky waits for that before anything else.

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"skybuild/internal/bootstrap"
	"skybuild/internal/config"
	"skybuild/internal/events"
	"skybuild/internal/model"
	"skybuild/internal/paths"
	"skybuild/internal/provider/gcp"
	"skybuild/internal/sshx"
	"skybuild/internal/syncer"
)

// CopyOptions say which machine to copy and what the copy is called.
type CopyOptions struct {
	From string `json:"from"`
	Name string `json:"name"`
	Zone string `json:"zone,omitempty"` // "" keeps the source's zone
	Size string `json:"size,omitempty"` // "" keeps the source's machine type
}

// copySteps are the parts of a copy that reach outside: gcloud and the machines. Tests swap them.
type copySteps struct {
	copier   func(e *Engine) (*gcp.Copier, error)
	usedGB   func(ctx context.Context, e *Engine, m *model.Machine) map[string]int
	madeSafe func(ctx context.Context, e *Engine, m, src *model.Machine, r events.Reporter) error
	join     func(ctx context.Context, e *Engine, name string, r events.Reporter) error
	sync     func(ctx context.Context, e *Engine, m *model.Machine, r events.Reporter)
	now      func() time.Time
}

var copyDo = copySteps{
	copier: func(e *Engine) (*gcp.Copier, error) {
		p, err := e.Provider(model.ProviderGCP)
		if err != nil {
			return nil, err
		}
		g, ok := p.(*gcp.GCP)
		if !ok {
			return nil, fmt.Errorf("the Google Cloud adapter can't copy machines")
		}
		return g.Copier(), nil
	},
	usedGB:   diskUse,
	madeSafe: waitCopyMadeSafe,
	join: func(ctx context.Context, e *Engine, name string, r events.Reporter) error {
		return e.JoinTailscale(ctx, name, r)
	},
	sync: func(ctx context.Context, e *Engine, m *model.Machine, r events.Reporter) {
		res := e.SyncMachine(ctx, m, syncer.Options{Interactive: true}, r)
		if len(res.Errors) > 0 {
			events.Warnf(r, "Sync finished with %d problem(s); run `sky sync %s` to retry", len(res.Errors), m.Name)
		}
	},
	now: time.Now,
}

// PlanCopy works out what copying a machine would do, how long it takes and what it costs.
// It only reads: gcloud describe calls, and `df` on the source when it is running.
func (e *Engine) PlanCopy(ctx context.Context, o CopyOptions) (*gcp.CopyPlan, error) {
	if err := config.ValidName(o.Name); err != nil {
		return nil, err
	}
	src, err := e.Machine(o.From)
	if err != nil {
		return nil, err
	}
	if src.Provider != model.ProviderGCP {
		return nil, fmt.Errorf("copying works for Google Cloud machines; %s is %s", src.Name, map[bool]string{true: "on " + src.Provider, false: "a machine you added"}[src.IsCloud()])
	}
	c, err := copyDo.copier(e)
	if err != nil {
		return nil, err
	}
	var used map[string]int
	if src.Status == model.StatusRunning {
		used = copyDo.usedGB(ctx, e, src)
	}
	p, err := c.Plan(ctx, gcp.CopyRequest{Source: src, Name: o.Name, Zone: o.Zone, Size: o.Size, UsedGB: used, Now: copyDo.now()})
	if err != nil {
		return nil, err
	}
	if cfg, err := config.Load(); err == nil && cfg.Machine(o.Name) != nil {
		p.Problems = append([]string{"you already have a machine named " + o.Name}, p.Problems...)
	}
	return p, nil
}

// Copy makes the copy a plan describes and registers it like `sky new` does. Callers show
// the plan and get a yes first.
func (e *Engine) Copy(ctx context.Context, p *gcp.CopyPlan, r events.Reporter) (*model.Machine, error) {
	if p == nil {
		return nil, fmt.Errorf("no plan")
	}
	if cfg, err := config.Load(); err == nil && cfg.Machine(p.Name) != nil {
		return nil, fmt.Errorf("you already have a machine named %s", p.Name)
	}
	if len(p.Problems) > 0 {
		return nil, fmt.Errorf("can't copy %s: %s", p.From, strings.Join(p.Problems, "; "))
	}
	src, err := e.Machine(p.From)
	if err != nil {
		return nil, err
	}
	settings, _ := e.Settings()
	_, pub, err := sshx.EnsureKey()
	if err != nil {
		return nil, fmt.Errorf("creating sky's ssh key: %w", err)
	}
	script := bootstrap.RenderCopy(bootstrap.Options{
		Name: p.Name, User: p.User, PublicKey: pub, DataDevices: bootstrap.DevicesGCP, DataGB: p.DataGB(),
		Docker: settings.DockerOn(), Tailscale: src.TailscaleIP != "", AutoTmux: settings.AutoTmuxOn(),
	}, p.From)
	c, err := copyDo.copier(e)
	if err != nil {
		return nil, err
	}
	m, err := c.Copy(ctx, p, script, r)
	if err != nil {
		return nil, err
	}

	m.Sync = append([]string{}, src.Sync...)
	if src.Sync == nil {
		m.Sync = syncer.DefaultItems()
	}
	sshx.ForgetHost(m.Name) // a recycled IP or name must not trip host-key checks
	forgetSyncState(m.Name)
	dropSyncedFolders(m.Name) // a copy starts with no synced folders
	if err := e.save(m); err != nil {
		return m, err
	}
	stuck := func(err error) error {
		return fmt.Errorf("%w\n%s exists but stays cut off from the internet; remove it with `sky rm %s`", err, m.Name, m.Name)
	}
	if err := copyDo.madeSafe(ctx, e, m, src, r); err != nil {
		return m, stuck(err)
	}
	events.Stepf(r, "Letting %s onto the internet", m.Name)
	if err := c.Lift(ctx, p); err != nil {
		return m, stuck(err)
	}
	m.Status = model.StatusRunning
	if err := e.save(m); err != nil {
		return m, err
	}
	if src.TailscaleIP != "" {
		if err := copyDo.join(ctx, e, m.Name, r); err != nil {
			events.Warnf(r, "Tailscale: %v", err)
		}
		if fresh, err := e.Machine(m.Name); err == nil {
			*m = *fresh
		}
	}
	events.Stepf(r, "Syncing your Claude Code, GitHub and CLI logins")
	copyDo.sync(ctx, e, m, r)
	events.Donef(r, "%s is ready: a copy of %s with none of its sessions. Connect with: ssh %s", m.Name, p.From, m.Name)
	return m, nil
}

// dropSyncedFolders removes synced-folder pairs left under a name (from a machine that had it before).
func dropSyncedFolders(name string) {
	fs, _ := SyncedFolders()
	for _, f := range fs {
		if f.Machine == name {
			_ = RemoveSyncedFolder(f.ID)
		}
	}
}

// diskUse asks the source how full its disks are: a snapshot stores only what is used.
func diskUse(ctx context.Context, e *Engine, m *model.Machine) map[string]int {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := sshx.Run(ctx, e.Target(m), "df -B1G --output=target,used / /home 2>/dev/null")
	if err != nil {
		return nil
	}
	return parseDiskUse(out)
}

func parseDiskUse(out string) map[string]int {
	used := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(f[1], "%d", &n); err != nil {
			continue
		}
		switch f[0] {
		case "/":
			used["boot"] = n
		case "/home":
			used["data"] = n
		}
	}
	return used
}

// waitCopyMadeSafe waits for the copy's first boot to finish making it its own machine, then
// learns its new host key under its own name.
func waitCopyMadeSafe(ctx context.Context, e *Engine, m, src *model.Machine, r events.Reporter) error {
	t := sshx.For(m, m.PublicIP)
	events.Stepf(r, "Waiting for SSH on %s", m.PublicIP)
	wctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	err := sshx.WaitReady(wctx, t, func(n int, err error) {
		if hostKeyChanged(err) {
			sshx.ForgetHost(m.Name) // the copy made its own keys while we knocked
		}
		if n%6 == 0 {
			events.Infof(r, "Still booting (%ds)…", n*5)
		}
	})
	cancel()
	if err != nil {
		return err
	}
	events.Stepf(r, "Making %s its own machine: new ssh host keys, a fresh Tailscale node, none of %s's sessions", m.Name, src.Name)
	cmd := fmt.Sprintf("cat %s 2>/dev/null; echo; cat /var/lib/skybuild/step 2>/dev/null; true", bootstrap.CopiedPath)
	deadline := time.Now().Add(25 * time.Minute)
	last := ""
	for {
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		out, err := sshx.Run(c, t, cmd)
		cancel()
		if err == nil {
			lines := strings.SplitN(out, "\n", 2)
			if strings.TrimSpace(lines[0]) == m.Name {
				break
			}
			if len(lines) > 1 {
				if step := strings.TrimSpace(lines[1]); step != "" && step != last {
					last = step
					events.Infof(r, "%s", step)
				}
			}
		} else if hostKeyChanged(err) {
			sshx.ForgetHost(m.Name) // expected once: the copy replaced the host keys it booted with
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s's first boot didn't finish making it its own machine (log: ssh %s sudo cat %s)", m.Name, m.Name, bootstrap.LogPath)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	// Learn the new host key fresh, under the copy's own name.
	sshx.ForgetHost(m.Name)
	wctx, cancel = context.WithTimeout(ctx, 2*time.Minute)
	err = sshx.WaitReady(wctx, t, nil)
	cancel()
	if err != nil {
		return err
	}
	if sharedHostKey(m.Name, src.Name) {
		return fmt.Errorf("%s still presents %s's ssh host key", m.Name, src.Name)
	}
	events.Donef(r, "%s has its own host keys and no sessions", m.Name)
	return nil
}

func hostKeyChanged(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "HOST IDENTIFICATION HAS CHANGED") || strings.Contains(s, "Host key verification failed")
}

// sharedHostKey says whether two machines' saved host keys have a key in common.
func sharedHostKey(a, b string) bool {
	keys := func(name string) map[string]bool {
		out := map[string]bool{}
		f, err := os.Open(filepath.Join(paths.KnownHosts(), name))
		if err != nil {
			return out
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if fs := strings.Fields(sc.Text()); len(fs) >= 3 && !strings.HasPrefix(fs[0], "#") {
				out[fs[1]+" "+fs[2]] = true
			}
		}
		return out
	}
	theirs := keys(b)
	for k := range keys(a) {
		if theirs[k] {
			return true
		}
	}
	return false
}

// CopyPlanText is a plan in words, for the CLI and the app.
func CopyPlanText(p *gcp.CopyPlan) string {
	var b strings.Builder
	line := func(label, f string, a ...any) {
		fmt.Fprintf(&b, "%-10s%s\n", label, fmt.Sprintf(f, a...))
	}
	more := func(f string, a ...any) { line("", f, a...) }
	fmt.Fprintf(&b, "Copy %s → %s\n\n", p.From, p.Name)
	line("From", "%s · %s · %s · %s · %s", p.From, p.Project, p.FromZone, p.FromType, p.FromStatus)
	for i, d := range p.Disks {
		what := map[string]string{"boot": "boot disk", "data": "/home volume"}[d.Role]
		used := "used: unknown"
		if d.UsedGB > 0 {
			used = fmt.Sprintf("%d GB used", d.UsedGB)
		}
		label := ""
		if i == 0 {
			label = "Disks"
		}
		line(label, "%-14s %-13s %5d GB %s, %s → %s", d.Source, what, d.SizeGB, d.Type, used, d.Target)
	}
	for _, s := range p.Skipped {
		more("%s (not copied: only the boot disk and the /home volume are)", s)
	}
	switch p.Method {
	case gcp.CopyByClone:
		line("Method", "disk clones, same zone")
	default:
		line("Method", "snapshots (%s → %s)", p.FromZone, p.Zone)
	}
	for _, l := range wrap(p.Why, 78) {
		more("%s", l)
	}
	more("%s keeps running; the copy is as of that moment (like after a power cut).", p.From)
	line("New", "%s · %s · %s · %s, tags %s", p.Name, p.Project, p.Zone, p.Type, strings.Join(p.Tags, ", "))
	line("Time", "roughly %d–%d minutes", p.MinMinutes, p.MaxMinutes)
	if p.VMHourly > 0 {
		line("Cost", "~$%.2f/hour while running ($%.2f VM + $%.2f disks); ~$%.2f/hour stopped (disks, %d GB)",
			p.VMHourly+p.DiskHourly, p.VMHourly, p.DiskHourly, p.DiskHourly, p.TotalGB())
		more("(list prices for us-central1; other regions cost up to ~20%% more)")
	} else {
		line("Cost", "%s: price not known to sky; disks ~$%.2f/hour (%d GB), running or stopped", p.Type, p.DiskHourly, p.TotalGB())
	}
	if p.Method == gcp.CopyBySnapshot {
		keep := "deleted as soon as the new disks exist"
		if p.KeepSnapshots {
			keep = "kept"
		}
		more("temporary snapshots: ~%d GB at ~$0.065/GB-month ≈ $%.2f/hour while they exist; %s", p.SnapshotGB, p.SnapshotHourly, keep)
	} else {
		more("nothing temporary: no image or snapshot is made")
	}
	line("Safety", "starts cut off from the internet (firewall tag %s) until its first boot has:", gcp.QuarantineTag)
	more("- made new ssh host keys (sky learns them under the name %s)", p.Name)
	more("- wiped Tailscale's state, so it never runs as %s's node (it joins as a new one)", p.From)
	more("- stopped tmux and cleared session status: none of %s's Claude sessions start", p.From)
	more("  or resume there, and Lungo has nothing of them to open")
	more("no synced folders; Docker containers set to restart do come up, with copied data")
	if p.NeedRule {
		more("adds firewall rule %s to %s (outbound deny for that tag; kept for later copies)", "skybuild-quarantine", p.Project)
	}
	if len(p.Problems) > 0 {
		b.WriteString("\nCan't copy as planned:\n")
		for _, pr := range p.Problems {
			fmt.Fprintf(&b, "  - %s\n", pr)
		}
	}
	return b.String()
}

// CopyCommands are the plan's gcloud calls as shell lines.
func CopyCommands(p *gcp.CopyPlan) []string {
	var out []string
	for _, args := range p.Commands("<startup script>") {
		var q []string
		for _, a := range args {
			if strings.ContainsAny(a, " ,:<>") && !strings.HasPrefix(a, "--") {
				a = "'" + a + "'"
			}
			q = append(q, a)
		}
		out = append(out, "gcloud "+strings.Join(q, " "))
	}
	return out
}

func wrap(s string, width int) []string {
	var out []string
	cur := ""
	for _, w := range strings.Fields(s) {
		if cur != "" && len(cur)+1+len(w) > width {
			out = append(out, cur)
			cur = w
			continue
		}
		if cur != "" {
			cur += " "
		}
		cur += w
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
