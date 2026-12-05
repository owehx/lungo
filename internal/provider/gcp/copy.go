package gcp

// Copying a machine: a new VM whose disks are copies of another sky machine's boot disk and
// /home volume, made with gcloud only.
//
// In the same zone each disk is cloned straight from the source disk (`disks create
// --source-disk`): Google Cloud's quickest copy, with nothing temporary to store or delete.
// A disk can only be cloned inside its own zone, so a copy to another zone goes through one
// snapshot per disk, deleted as soon as the new disks exist. A machine image is not used: it
// would carry the source's metadata too (its startup script names the source) and is billed
// as storage like snapshots.
//
// The copy starts quarantined: the network tag skybuild-quarantine, which a firewall rule
// denies every outbound connection. SSH still comes in (return traffic of an allowed
// connection always flows) and the metadata server stays reachable, so its first boot can
// throw away the source's identity (Tailscale node key, ssh host keys) and sessions before
// any of it can reach the internet. The engine lifts the tag once that is done.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"skybuild/internal/events"
	"skybuild/internal/model"
	"skybuild/internal/provider"
)

// How a copy is made.
const (
	CopyByClone    = "disk-clone"
	CopyBySnapshot = "snapshot"
)

const (
	// QuarantineTag is on a copy until its first boot has made it its own machine.
	QuarantineTag  = "skybuild-quarantine"
	quarantineRule = "skybuild-quarantine"

	hoursPerMonth = 730.0
	// Standard snapshots in the default (multi-region) location, per GB-month of stored data.
	snapshotPerGBMonth = 0.065
)

// CopyRequest says which machine to copy, and where.
type CopyRequest struct {
	Source *model.Machine
	Name   string
	Zone   string         // "" keeps the source's zone
	Size   string         // "" keeps the source's machine type
	UsedGB map[string]int // what each source disk holds ("boot", "data"), when known
	Now    time.Time      // names the snapshots; zero means now
}

// CopyDisk is one disk of the source and the disk it becomes.
type CopyDisk struct {
	Role     string `json:"role"`   // boot | data
	Source   string `json:"source"` // the source machine's disk
	SizeGB   int    `json:"sizeGB"`
	Type     string `json:"type"`             // pd-balanced …
	UsedGB   int    `json:"usedGB,omitempty"` // 0 = unknown
	Target   string `json:"target"`           // the copy's disk
	Snapshot string `json:"snapshot,omitempty"`
}

// CopyPlan is everything a copy will do, worked out without changing anything.
type CopyPlan struct {
	From       string `json:"from"`
	Project    string `json:"project"`
	FromZone   string `json:"fromZone"`
	FromType   string `json:"fromType"`
	FromStatus string `json:"fromStatus"`

	Name   string   `json:"name"`
	Zone   string   `json:"zone"`
	Region string   `json:"region"`
	Type   string   `json:"type"`
	User   string   `json:"user"`
	Tags   []string `json:"tags"` // the source's network tags (always with skybuild)

	Disks   []CopyDisk `json:"disks"`
	Skipped []string   `json:"skipped,omitempty"` // other disks of the source, not copied

	Method        string `json:"method"`
	Why           string `json:"why"`
	KeepSnapshots bool   `json:"keepSnapshots"` // false: deleted as soon as the new disks exist
	NeedRule      bool   `json:"needRule"`      // the quarantine firewall rule is created first

	VMHourly       float64 `json:"vmHourly"`   // 0 when the type's price isn't known
	DiskHourly     float64 `json:"diskHourly"` // billed while running and while stopped
	SnapshotGB     int     `json:"snapshotGB,omitempty"`
	SnapshotHourly float64 `json:"snapshotHourly,omitempty"`
	MinMinutes     int     `json:"minMinutes"`
	MaxMinutes     int     `json:"maxMinutes"`

	Problems []string `json:"problems,omitempty"` // why it can't go ahead as planned
}

// Copier runs a copy's gcloud commands. Run is gcloud (args without "gcloud"); tests give a fake.
type Copier struct {
	Run func(ctx context.Context, args ...string) (string, error)
}

// Copier returns one that runs the real gcloud.
func (g *GCP) Copier() *Copier { return &Copier{Run: g.cli.Run} }

func (c *Copier) json(ctx context.Context, v any, args ...string) error {
	out, err := c.Run(ctx, args...)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return fmt.Errorf("gcloud returned unexpected output: %w", err)
	}
	return nil
}

type copySource struct {
	Name        string
	Status      string
	MachineType string
	Tags        struct{ Items []string }
	Disks       []struct {
		DeviceName string
		Source     string
		Boot       bool
	}
}

// Plan works out a copy with read-only gcloud calls (describe), and says what stands in the way.
func (c *Copier) Plan(ctx context.Context, q CopyRequest) (*CopyPlan, error) {
	src := q.Source
	if src == nil || src.Provider != model.ProviderGCP {
		return nil, fmt.Errorf("only Google Cloud machines can be copied")
	}
	proj := []string{"--project", src.Account}
	var in copySource
	if err := c.json(ctx, &in, append([]string{"compute", "instances", "describe", src.InstanceID, "--zone", src.Zone,
		"--format=json(name,status,machineType,tags,disks)"}, proj...)...); err != nil {
		return nil, fmt.Errorf("reading %s from Google Cloud: %w", src.Name, err)
	}
	p := &CopyPlan{
		From: src.Name, Project: src.Account, FromZone: src.Zone, FromType: last(in.MachineType), FromStatus: mapStatus(in.Status),
		Name: q.Name, Zone: q.Zone, Type: q.Size, User: src.User,
	}
	if p.Zone == "" {
		p.Zone = src.Zone
	}
	if p.Type == "" {
		p.Type = p.FromType
	}
	if i := strings.LastIndex(p.Zone, "-"); i > 0 {
		p.Region = p.Zone[:i]
	}
	p.Tags = []string{"skybuild"}
	for _, t := range in.Tags.Items {
		if t != "skybuild" && t != QuarantineTag {
			p.Tags = append(p.Tags, t)
		}
	}
	p.Method = CopyByClone
	if p.Zone != src.Zone {
		p.Method = CopyBySnapshot
	}
	now := q.Now
	if now.IsZero() {
		now = time.Now()
	}
	stamp := now.UTC().Format("0601021504")

	for _, d := range in.Disks {
		role := ""
		switch {
		case d.Boot:
			role = "boot"
		case d.DeviceName == "skydata":
			role = "data"
		default:
			p.Skipped = append(p.Skipped, last(d.Source))
			continue
		}
		cd := CopyDisk{Role: role, Source: last(d.Source), UsedGB: q.UsedGB[role], Target: q.Name}
		if role == "data" {
			cd.Target = q.Name + "-data"
		}
		if p.Method == CopyBySnapshot {
			cd.Snapshot = fmt.Sprintf("%s-%s-%s", q.Name, role, stamp)
		}
		p.Disks = append(p.Disks, cd)
	}
	if p.disk("boot") == nil {
		p.Problems = append(p.Problems, src.Name+" has no boot disk to copy")
	}
	if p.disk("data") == nil {
		p.Problems = append(p.Problems, src.Name+" has no sky volume (device skydata) to copy")
	}

	// The rest are independent reads; gcloud takes seconds for each, so they run together.
	var (
		wg       sync.WaitGroup
		diskErr  = make([]error, len(p.Disks))
		found    = make([]string, 1+len(p.Disks)) // a problem per name the copy needs, or ""
		ruleErr  error
		quotas   []quota
		quotaErr error
	)
	exists := func(slot int, what string, args ...string) {
		defer wg.Done()
		_, err := c.Run(ctx, append(append(args, "--zone", p.Zone), proj...)...)
		switch {
		case err == nil:
			found[slot] = fmt.Sprintf("%s already exists in %s", what, p.Zone)
		case !provider.IsNotFound(err):
			found[slot] = fmt.Sprintf("couldn't check for %s: %v", what, short(err))
		}
	}
	wg.Add(3 + 2*len(p.Disks))
	for i := range p.Disks {
		go func() {
			defer wg.Done()
			d := &p.Disks[i]
			var info struct{ SizeGb, Type string }
			diskErr[i] = c.json(ctx, &info, append([]string{"compute", "disks", "describe", d.Source, "--zone", src.Zone,
				"--format=json(sizeGb,type)"}, proj...)...)
			d.SizeGB, _ = strconv.Atoi(info.SizeGb)
			d.Type = last(info.Type)
		}()
		go exists(1+i, "a disk named "+p.Disks[i].Target, "compute", "disks", "describe", p.Disks[i].Target, "--format=value(name)")
	}
	go exists(0, "a VM named "+q.Name, "compute", "instances", "describe", q.Name, "--format=value(name)")
	go func() {
		defer wg.Done()
		_, ruleErr = c.Run(ctx, "compute", "firewall-rules", "describe", quarantineRule, "--project", src.Account, "--format=value(name)")
	}()
	go func() {
		defer wg.Done()
		quotas, quotaErr = c.regionQuotas(ctx, p)
	}()
	wg.Wait()
	for i, err := range diskErr {
		if err != nil {
			return nil, fmt.Errorf("reading disk %s: %w", p.Disks[i].Source, short(err))
		}
	}
	for _, f := range found {
		if f != "" {
			p.Problems = append(p.Problems, f)
		}
	}
	p.NeedRule = ruleErr != nil
	if quotaErr == nil {
		p.Problems = append(p.Problems, p.quotaProblems(quotas)...)
	}
	p.estimate()
	p.Why = p.why()
	return p, nil
}

func (p *CopyPlan) disk(role string) *CopyDisk {
	for i := range p.Disks {
		if p.Disks[i].Role == role {
			return &p.Disks[i]
		}
	}
	return nil
}

// DataGB is the size of the copy's /home volume.
func (p *CopyPlan) DataGB() int {
	if d := p.disk("data"); d != nil {
		return d.SizeGB
	}
	return 0
}

// TotalGB is every disk the copy gets.
func (p *CopyPlan) TotalGB() int {
	n := 0
	for _, d := range p.Disks {
		n += d.SizeGB
	}
	return n
}

func (p *CopyPlan) why() string {
	if p.Method == CopyByClone {
		return fmt.Sprintf("Same zone, so each disk is cloned straight from %s's disk: the quickest copy Google Cloud makes, "+
			"with no image or snapshot to store, pay for or delete. A machine image would also carry %s's own settings "+
			"(its startup script names it) and is billed as storage until deleted.", p.From, p.From)
	}
	return fmt.Sprintf("A disk can only be cloned inside its own zone (%s), so each disk is snapshotted, the new disks in %s "+
		"are made from the snapshots, and the snapshots are deleted right after. A machine image costs the same storage "+
		"and would also carry %s's own settings (its startup script names it).", p.FromZone, p.Zone, p.From)
}

// estimate fills in rough costs and durations.
func (p *CopyPlan) estimate() {
	if z, ok := provider.SizeByID((&GCP{}).Sizes(), p.Type); ok {
		p.VMHourly = z.Monthly / hoursPerMonth
	}
	p.DiskHourly = 0
	stored := 0
	for _, d := range p.Disks {
		p.DiskHourly += float64(d.SizeGB) * diskPerGBMonth(d.Type) / hoursPerMonth
		if d.UsedGB > 0 {
			stored += d.UsedGB
		} else {
			stored += d.SizeGB
		}
	}
	// Boot, making the copy its own machine, and the first sync.
	p.MinMinutes, p.MaxMinutes = 5, 10
	if p.Method == CopyByClone {
		p.MinMinutes += 2
		p.MaxMinutes += 10
		return
	}
	p.SnapshotGB = stored
	p.SnapshotHourly = float64(stored) * snapshotPerGBMonth / hoursPerMonth
	// A first snapshot moves roughly 7–15 GB a minute; disks from it take a few minutes more.
	p.MinMinutes += 2 + stored/15
	p.MaxMinutes += 8 + stored/7
}

func diskPerGBMonth(t string) float64 {
	switch t {
	case "pd-ssd":
		return 0.17
	case "pd-standard":
		return 0.04
	case "pd-extreme":
		return 0.125
	}
	return 0.10 // pd-balanced
}

type quota struct {
	Metric       string
	Limit, Usage float64
}

func (c *Copier) regionQuotas(ctx context.Context, p *CopyPlan) ([]quota, error) {
	var reg struct{ Quotas []quota }
	if p.Region == "" {
		return nil, nil
	}
	err := c.json(ctx, &reg, "compute", "regions", "describe", p.Region, "--project", p.Project, "--format=json(quotas)")
	return reg.Quotas, err
}

// quotaProblems checks the region has room for the copy's CPUs, disks and address.
func (p *CopyPlan) quotaProblems(quotas []quota) []string {
	cpus := 0
	if z, ok := provider.SizeByID((&GCP{}).Sizes(), p.Type); ok {
		cpus = z.CPUs
	} else if i := strings.LastIndex(p.Type, "-"); i > 0 {
		cpus, _ = strconv.Atoi(p.Type[i+1:])
	}
	need := map[string]float64{"CPUS": float64(cpus), "IN_USE_ADDRESSES": 1}
	if fam, _, ok := strings.Cut(p.Type, "-"); ok {
		need[strings.ToUpper(fam)+"_CPUS"] = float64(cpus)
	}
	for _, d := range p.Disks {
		if d.Type == "pd-standard" {
			need["DISKS_TOTAL_GB"] += float64(d.SizeGB)
		} else {
			need["SSD_TOTAL_GB"] += float64(d.SizeGB)
		}
	}
	var out []string
	for _, q := range quotas {
		n, ok := need[q.Metric]
		if !ok || n == 0 || q.Usage+n <= q.Limit {
			continue
		}
		out = append(out, fmt.Sprintf("not enough %s quota in %s: %.0f of %.0f used, the copy needs %.0f more (pick another zone, or raise it at https://console.cloud.google.com/iam-admin/quotas?project=%s)",
			q.Metric, p.Region, q.Usage, q.Limit, n, p.Project))
	}
	return out
}

// ---------- the commands ----------

func (p *CopyPlan) proj() []string { return []string{"--project", p.Project} }

func (p *CopyPlan) ruleArgs() []string {
	return append([]string{"compute", "firewall-rules", "create", quarantineRule,
		"--network", "default", "--direction", "EGRESS", "--action", "DENY", "--rules", "all",
		"--destination-ranges", "0.0.0.0/0", "--target-tags", QuarantineTag, "--priority", "100",
		"--description", "sky: no outbound traffic for a machine copy until its first boot made it its own machine"}, p.proj()...)
}

func (p *CopyPlan) snapshotArgs() []string {
	var disks, names []string
	for _, d := range p.Disks {
		disks = append(disks, d.Source)
		names = append(names, d.Snapshot)
	}
	args := append([]string{"compute", "disks", "snapshot"}, disks...)
	return append(append(args, "--snapshot-names", strings.Join(names, ","), "--zone", p.FromZone,
		"--labels", "skybuild=copy"), p.proj()...)
}

func (p *CopyPlan) snapshots() []string {
	var out []string
	for _, d := range p.Disks {
		if d.Snapshot != "" {
			out = append(out, d.Snapshot)
		}
	}
	return out
}

func (p *CopyPlan) deleteSnapshotsArgs() []string {
	return append(append([]string{"compute", "snapshots", "delete"}, p.snapshots()...), p.proj()...)
}

func (p *CopyPlan) diskArgs(d CopyDisk) []string {
	args := []string{"compute", "disks", "create", d.Target, "--zone", p.Zone, "--type", d.Type}
	if p.Method == CopyByClone {
		args = append(args, "--source-disk", d.Source, "--source-disk-zone", p.FromZone)
	} else {
		args = append(args, "--source-snapshot", d.Snapshot)
	}
	return append(args, p.proj()...)
}

func (p *CopyPlan) deleteDisksArgs(names []string) []string {
	return append(append(append([]string{"compute", "disks", "delete"}, names...), "--zone", p.Zone), p.proj()...)
}

func (p *CopyPlan) instanceArgs(script string) []string {
	return append([]string{"compute", "instances", "create", p.Name,
		"--zone", p.Zone,
		"--machine-type", p.Type,
		"--disk", fmt.Sprintf("name=%s,boot=yes,auto-delete=yes", p.Name),
		"--disk", fmt.Sprintf("name=%s-data,device-name=skydata,auto-delete=no,mode=rw", p.Name),
		"--metadata-from-file", "startup-script=" + script,
		"--metadata", "enable-oslogin=FALSE,block-project-ssh-keys=TRUE",
		"--tags", strings.Join(append(append([]string{}, p.Tags...), QuarantineTag), ","),
		"--labels", fmt.Sprintf("%s=%s,%s=%s,sky-copy-of=%s", provider.LabelKey, provider.LabelValue, provider.LabelUser, labelSafe(p.User), labelSafe(p.From)),
		"--format=json"}, p.proj()...)
}

func (p *CopyPlan) liftArgs() []string {
	return append([]string{"compute", "instances", "remove-tags", p.Name, "--tags", QuarantineTag, "--zone", p.Zone}, p.proj()...)
}

// Commands are the gcloud calls a copy makes, in order (the startup script's path shown as
// given). The engine runs ssh steps between the last two.
func (p *CopyPlan) Commands(script string) [][]string {
	var out [][]string
	if p.NeedRule {
		out = append(out, p.ruleArgs())
	}
	if p.Method == CopyBySnapshot {
		out = append(out, p.snapshotArgs())
	}
	for _, d := range p.Disks {
		out = append(out, p.diskArgs(d))
	}
	if p.Method == CopyBySnapshot && !p.KeepSnapshots {
		out = append(out, p.deleteSnapshotsArgs())
	}
	return append(out, p.instanceArgs(script), p.liftArgs())
}

// Copy creates the disks and the VM, quarantined. Whatever it made is deleted again if a
// later step fails. The VM's first boot runs script.
func (c *Copier) Copy(ctx context.Context, p *CopyPlan, script string, r events.Reporter) (*model.Machine, error) {
	if len(p.Problems) > 0 {
		return nil, fmt.Errorf("can't copy %s: %s", p.From, strings.Join(p.Problems, "; "))
	}
	if p.disk("boot") == nil || p.disk("data") == nil {
		return nil, fmt.Errorf("can't copy %s: it needs a boot disk and a sky volume", p.From)
	}
	if p.NeedRule {
		events.Infof(r, "Adding firewall rule %s: a copy gets no outbound traffic until it's made safe", quarantineRule)
		if _, err := c.Run(ctx, p.ruleArgs()...); err != nil && !strings.Contains(err.Error(), "already exists") {
			return nil, fmt.Errorf("creating firewall rule %s: %w", quarantineRule, short(err))
		}
	}

	snaps := false // snapshots exist that this run made
	var made []string
	undo := func() {
		if len(made) > 0 {
			events.Infof(r, "Deleting the disks this copy made: %s", strings.Join(made, ", "))
			if _, err := c.Run(context.WithoutCancel(ctx), p.deleteDisksArgs(made)...); err != nil {
				events.Warnf(r, "Couldn't delete %s: %v", strings.Join(made, ", "), short(err))
			}
		}
		if snaps {
			c.dropSnapshots(ctx, p, r)
		}
	}

	if p.Method == CopyBySnapshot {
		var src []string
		for _, d := range p.Disks {
			src = append(src, d.Source)
		}
		events.Stepf(r, "Snapshotting %s (%s); %s keeps running", strings.Join(src, ", "), gbText(p.SnapshotGB), p.From)
		if _, err := c.Run(ctx, p.snapshotArgs()...); err != nil {
			snaps = true // some may exist
			undo()
			return nil, fmt.Errorf("snapshotting %s: %w", p.From, short(err))
		}
		snaps = true
	}
	for _, d := range p.Disks {
		how := "cloning " + d.Source
		if d.Snapshot != "" {
			how = "from snapshot " + d.Snapshot
		}
		events.Stepf(r, "Creating disk %s (%d GB, %s)", d.Target, d.SizeGB, how)
		if _, err := c.Run(ctx, p.diskArgs(d)...); err != nil {
			undo()
			return nil, fmt.Errorf("creating disk %s: %w", d.Target, short(err))
		}
		made = append(made, d.Target)
	}
	if snaps && !p.KeepSnapshots {
		c.dropSnapshots(ctx, p, r)
		snaps = false
	}

	file, cleanup, err := provider.TempFile("sky-copy-*.sh", script)
	if err != nil {
		undo()
		return nil, err
	}
	defer cleanup()
	events.Stepf(r, "Creating %s (%s, %s), cut off from the internet until it's made safe", p.Name, p.Type, p.Zone)
	var created []instance
	if err := c.json(ctx, &created, p.instanceArgs(file)...); err != nil {
		undo()
		return nil, friendly(err, model.Spec{Name: p.Name, Account: p.Project, Region: p.Region, Zone: p.Zone, Size: p.Type})
	}
	m := &model.Machine{
		Name: p.Name, Provider: model.ProviderGCP, Account: p.Project, Region: p.Region, Zone: p.Zone,
		Size: p.Type, DiskGB: p.DataGB(), InstanceID: p.Name, VolumeID: p.Name + "-data", User: p.User, OS: "linux",
		Status: model.StatusStarting, Extra: map[string]string{"copyOf": p.From},
	}
	if len(created) > 0 {
		m.PublicIP = created[0].natIP()
		m.Status = mapStatus(created[0].Status)
	}
	events.Donef(r, "VM created at %s", m.PublicIP)
	return m, nil
}

func (c *Copier) dropSnapshots(ctx context.Context, p *CopyPlan, r events.Reporter) {
	events.Stepf(r, "Deleting the temporary snapshots")
	if _, err := c.Run(context.WithoutCancel(ctx), p.deleteSnapshotsArgs()...); err != nil && !provider.IsNotFound(err) {
		events.Warnf(r, "Couldn't delete snapshots %s (%v). Delete them with: gcloud compute snapshots delete %s --project %s",
			strings.Join(p.snapshots(), " "), short(err), strings.Join(p.snapshots(), " "), p.Project)
	}
}

// Lift takes the quarantine tag off: the copy may reach the internet.
func (c *Copier) Lift(ctx context.Context, p *CopyPlan) error {
	if _, err := c.Run(ctx, p.liftArgs()...); err != nil {
		return fmt.Errorf("letting %s onto the internet: %w", p.Name, short(err))
	}
	return nil
}

func gbText(gb int) string {
	if gb <= 0 {
		return "size unknown"
	}
	return fmt.Sprintf("~%d GB", gb)
}

// short trims gcloud's warnings off an error.
func short(err error) error {
	msg := err.Error()
	if i := strings.Index(msg, "ERROR: ("); i >= 0 {
		msg = msg[i:]
	}
	return fmt.Errorf("%s", strings.TrimSpace(msg))
}
