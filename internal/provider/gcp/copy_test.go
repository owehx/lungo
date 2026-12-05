package gcp

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"skybuild/internal/events"
	"skybuild/internal/model"
)

const proj = "my-project-123456"

// fakeGcloud answers gcloud calls from a table keyed by the first words of the call
// ("compute disks describe heaven-2"), records every call, and never runs anything.
type fakeGcloud struct {
	mu      sync.Mutex
	calls   [][]string
	answers map[string]string
	fail    map[string]error
	scripts []string // startup scripts, read while the instance is created
}

var notFound = errors.New("ERROR: (gcloud.compute) Could not fetch resource:\n - The resource 'x' was not found")

func (f *fakeGcloud) key(args []string) string {
	n := min(4, len(args))
	return strings.Join(args[:n], " ")
}

func (f *fakeGcloud) run(_ context.Context, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{}, args...))
	k := f.key(args)
	for _, a := range args {
		if path, ok := strings.CutPrefix(a, "startup-script="); ok {
			b, _ := os.ReadFile(path)
			f.scripts = append(f.scripts, string(b))
		}
	}
	if err, ok := f.fail[k]; ok {
		return "", err
	}
	if out, ok := f.answers[k]; ok {
		return out, nil
	}
	if len(args) > 2 && args[2] == "describe" {
		return "", notFound
	}
	return "", nil
}

func (f *fakeGcloud) lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

func newFake() *fakeGcloud {
	return &fakeGcloud{
		fail: map[string]error{},
		answers: map[string]string{
			"compute instances describe heaven": `{"name":"heaven","status":"RUNNING",
				"machineType":"https://www.googleapis.com/compute/v1/projects/p/zones/us-east4-a/machineTypes/e2-standard-16",
				"tags":{"items":["skybuild","spawn-web"]},
				"disks":[{"deviceName":"persistent-disk-0","boot":true,"source":"https://www.googleapis.com/compute/v1/projects/p/zones/us-east4-a/disks/heaven"},
				         {"deviceName":"skydata","boot":false,"source":"https://www.googleapis.com/compute/v1/projects/p/zones/us-east4-a/disks/heaven-data"}]}`,
			"compute disks describe heaven":      `{"sizeGb":"30","type":"https://www.googleapis.com/compute/v1/projects/p/zones/us-east4-a/diskTypes/pd-balanced"}`,
			"compute disks describe heaven-data": `{"sizeGb":"1030","type":"https://www.googleapis.com/compute/v1/projects/p/zones/us-east4-a/diskTypes/pd-balanced"}`,
			"compute regions describe us-east4": `{"quotas":[{"metric":"CPUS","limit":3000,"usage":19},{"metric":"E2_CPUS","limit":600,"usage":0},
				{"metric":"SSD_TOTAL_GB","limit":40960,"usage":1080},{"metric":"IN_USE_ADDRESSES","limit":575,"usage":3}]}`,
			"compute regions describe us-west1": `{"quotas":[{"metric":"SSD_TOTAL_GB","limit":40960,"usage":0}]}`,
			"compute instances create heaven-2": `[{"name":"heaven-2","status":"RUNNING","networkInterfaces":[{"accessConfigs":[{"natIP":"34.86.1.2"}]}]}]`,
		},
	}
}

func heaven() *model.Machine {
	return &model.Machine{Name: "heaven", Provider: model.ProviderGCP, Account: proj, Region: "us-east4", Zone: "us-east4-a",
		Size: "e2-standard-16", DiskGB: 1030, InstanceID: "heaven", VolumeID: "heaven-data", User: "teddy", Status: model.StatusRunning}
}

var when = time.Date(2026, 12, 3, 18, 30, 0, 0, time.UTC)

func plan(t *testing.T, f *fakeGcloud, zone, size string) *CopyPlan {
	t.Helper()
	p, err := (&Copier{Run: f.run}).Plan(context.Background(), CopyRequest{Source: heaven(), Name: "heaven-2", Zone: zone, Size: size,
		UsedGB: map[string]int{"boot": 13, "data": 363}, Now: when})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The plan only reads, and these are the reads.
func TestCopyPlanOnlyReads(t *testing.T) {
	f := newFake()
	p := plan(t, f, "", "")
	got := f.lines()
	sort.Strings(got)
	want := []string{
		"compute disks describe heaven --zone us-east4-a --format=json(sizeGb,type) --project " + proj,
		"compute disks describe heaven-2 --format=value(name) --zone us-east4-a --project " + proj,
		"compute disks describe heaven-2-data --format=value(name) --zone us-east4-a --project " + proj,
		"compute disks describe heaven-data --zone us-east4-a --format=json(sizeGb,type) --project " + proj,
		"compute firewall-rules describe skybuild-quarantine --project " + proj + " --format=value(name)",
		"compute instances describe heaven --zone us-east4-a --format=json(name,status,machineType,tags,disks) --project " + proj,
		"compute instances describe heaven-2 --format=value(name) --zone us-east4-a --project " + proj,
		"compute regions describe us-east4 --project " + proj + " --format=json(quotas)",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("plan calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, c := range f.calls {
		if c[2] != "describe" && c[2] != "list" {
			t.Errorf("plan ran a call that isn't a read: %v", c)
		}
	}

	if p.Method != CopyByClone || p.Zone != "us-east4-a" || p.Type != "e2-standard-16" || p.Region != "us-east4" {
		t.Errorf("plan = %s %s %s %s", p.Method, p.Zone, p.Type, p.Region)
	}
	wantDisks := []CopyDisk{
		{Role: "boot", Source: "heaven", SizeGB: 30, Type: "pd-balanced", UsedGB: 13, Target: "heaven-2"},
		{Role: "data", Source: "heaven-data", SizeGB: 1030, Type: "pd-balanced", UsedGB: 363, Target: "heaven-2-data"},
	}
	if !reflect.DeepEqual(p.Disks, wantDisks) {
		t.Errorf("disks = %+v", p.Disks)
	}
	if !reflect.DeepEqual(p.Tags, []string{"skybuild", "spawn-web"}) || !p.NeedRule || len(p.Problems) > 0 {
		t.Errorf("tags %v needRule %v problems %v", p.Tags, p.NeedRule, p.Problems)
	}
	if math.Abs(p.VMHourly-391.34/730) > 0.001 || math.Abs(p.DiskHourly-1060*0.10/730) > 0.001 || p.SnapshotGB != 0 {
		t.Errorf("costs: vm %.3f disks %.3f snapshot %d GB", p.VMHourly, p.DiskHourly, p.SnapshotGB)
	}
	if p.MinMinutes < 5 || p.MaxMinutes <= p.MinMinutes || p.MaxMinutes > 30 {
		t.Errorf("a same-zone clone takes %d–%d min?", p.MinMinutes, p.MaxMinutes)
	}
}

func TestCopyPlanProblems(t *testing.T) {
	f := newFake()
	f.answers["compute instances describe heaven-2"] = "heaven-2"
	f.answers["compute regions describe us-east4"] = `{"quotas":[{"metric":"SSD_TOTAL_GB","limit":2000,"usage":1080},{"metric":"E2_CPUS","limit":24,"usage":16}]}`
	f.answers["compute firewall-rules describe skybuild-quarantine"] = "skybuild-quarantine"
	p := plan(t, f, "", "")
	all := strings.Join(p.Problems, "\n")
	for _, want := range []string{"a VM named heaven-2 already exists in us-east4-a", "not enough SSD_TOTAL_GB quota", "not enough E2_CPUS quota"} {
		if !strings.Contains(all, want) {
			t.Errorf("problems lack %q:\n%s", want, all)
		}
	}
	if p.NeedRule {
		t.Error("the rule exists; it shouldn't be created again")
	}
	// A plan with problems runs nothing.
	f.calls = nil
	if _, err := (&Copier{Run: f.run}).Copy(context.Background(), p, "#!/bin/bash\n", events.Discard); err == nil || len(f.calls) > 0 {
		t.Fatalf("copy with problems: err %v, calls %v", err, f.lines())
	}
}

func TestCopySameZoneCommands(t *testing.T) {
	f := newFake()
	p := plan(t, f, "", "")
	f.calls = nil
	c := &Copier{Run: f.run}
	m, err := c.Copy(context.Background(), p, "#!/bin/bash\necho copy\n", events.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Lift(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	got := f.lines()
	want := []string{
		"compute firewall-rules create skybuild-quarantine --network default --direction EGRESS --action DENY --rules all --destination-ranges 0.0.0.0/0 --target-tags skybuild-quarantine --priority 100 --description sky: no outbound traffic for a machine copy until its first boot made it its own machine --project " + proj,
		"compute disks create heaven-2 --zone us-east4-a --type pd-balanced --source-disk heaven --source-disk-zone us-east4-a --project " + proj,
		"compute disks create heaven-2-data --zone us-east4-a --type pd-balanced --source-disk heaven-data --source-disk-zone us-east4-a --project " + proj,
		"compute instances create heaven-2 --zone us-east4-a --machine-type e2-standard-16 --disk name=heaven-2,boot=yes,auto-delete=yes --disk name=heaven-2-data,device-name=skydata,auto-delete=no,mode=rw --metadata-from-file startup-script=SCRIPT --metadata enable-oslogin=FALSE,block-project-ssh-keys=TRUE --tags skybuild,spawn-web,skybuild-quarantine --labels skybuild=machine,sky-user=teddy,sky-copy-of=heaven --format=json --project " + proj,
		"compute instances remove-tags heaven-2 --tags skybuild-quarantine --zone us-east4-a --project " + proj,
	}
	if !reflect.DeepEqual(scrubScript(got), want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(scrubScript(got), "\n"), strings.Join(want, "\n"))
	}
	// What the plan shows is what runs.
	var shown []string
	for _, args := range p.Commands("SCRIPT") {
		shown = append(shown, strings.Join(args, " "))
	}
	if !reflect.DeepEqual(shown, want) {
		t.Errorf("plan shows:\n%s", strings.Join(shown, "\n"))
	}
	if len(f.scripts) != 1 || f.scripts[0] != "#!/bin/bash\necho copy\n" {
		t.Errorf("startup script = %q", f.scripts)
	}
	wantM := &model.Machine{Name: "heaven-2", Provider: model.ProviderGCP, Account: proj, Region: "us-east4", Zone: "us-east4-a",
		Size: "e2-standard-16", DiskGB: 1030, InstanceID: "heaven-2", VolumeID: "heaven-2-data", User: "teddy", OS: "linux",
		Status: model.StatusRunning, PublicIP: "34.86.1.2", Extra: map[string]string{"copyOf": "heaven"}}
	if !reflect.DeepEqual(m, wantM) {
		t.Errorf("machine = %+v", m)
	}
}

func TestCopyOtherZoneUsesSnapshotsAndDeletesThem(t *testing.T) {
	f := newFake()
	f.answers["compute firewall-rules describe skybuild-quarantine"] = "skybuild-quarantine"
	p := plan(t, f, "us-west1-a", "e2-standard-8")
	if p.Method != CopyBySnapshot || p.SnapshotGB != 13+363 || p.KeepSnapshots {
		t.Fatalf("plan %s, %d GB snapshots, keep %v", p.Method, p.SnapshotGB, p.KeepSnapshots)
	}
	if p.MinMinutes <= 20 {
		t.Errorf("snapshotting ~376 GB in %d min?", p.MinMinutes)
	}
	f.calls = nil
	if _, err := (&Copier{Run: f.run}).Copy(context.Background(), p, "#!/bin/bash\n", events.Discard); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"compute disks snapshot heaven heaven-data --snapshot-names heaven-2-boot-2612031830,heaven-2-data-2612031830 --zone us-east4-a --labels skybuild=copy --project " + proj,
		"compute disks create heaven-2 --zone us-west1-a --type pd-balanced --source-snapshot heaven-2-boot-2612031830 --project " + proj,
		"compute disks create heaven-2-data --zone us-west1-a --type pd-balanced --source-snapshot heaven-2-data-2612031830 --project " + proj,
		"compute snapshots delete heaven-2-boot-2612031830 heaven-2-data-2612031830 --project " + proj,
		"compute instances create heaven-2 --zone us-west1-a --machine-type e2-standard-8 --disk name=heaven-2,boot=yes,auto-delete=yes --disk name=heaven-2-data,device-name=skydata,auto-delete=no,mode=rw --metadata-from-file startup-script=SCRIPT --metadata enable-oslogin=FALSE,block-project-ssh-keys=TRUE --tags skybuild,spawn-web,skybuild-quarantine --labels skybuild=machine,sky-user=teddy,sky-copy-of=heaven --format=json --project " + proj,
	}
	if got := scrubScript(f.lines()); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A failed step deletes what this copy made, and only that.
func TestCopyFailureCleansUp(t *testing.T) {
	for _, c := range []struct {
		zone, fail string
		want       []string // the calls after the failing one
	}{
		{"", "compute instances create heaven-2",
			[]string{"compute disks delete heaven-2 heaven-2-data --zone us-east4-a --project " + proj}},
		{"", "compute disks create heaven-2-data",
			[]string{"compute disks delete heaven-2 --zone us-east4-a --project " + proj}},
		{"us-west1-a", "compute disks create heaven-2-data",
			[]string{"compute disks delete heaven-2 --zone us-west1-a --project " + proj,
				"compute snapshots delete heaven-2-boot-2612031830 heaven-2-data-2612031830 --project " + proj}},
		{"us-west1-a", "compute disks create heaven-2",
			[]string{"compute snapshots delete heaven-2-boot-2612031830 heaven-2-data-2612031830 --project " + proj}},
	} {
		t.Run(c.zone+" "+c.fail, func(t *testing.T) {
			f := newFake()
			f.answers["compute firewall-rules describe skybuild-quarantine"] = "skybuild-quarantine"
			p := plan(t, f, c.zone, "")
			f.calls = nil
			f.fail[c.fail] = fmt.Errorf("ERROR: (gcloud) boom")
			if _, err := (&Copier{Run: f.run}).Copy(context.Background(), p, "#!/bin/bash\n", events.Discard); err == nil {
				t.Fatal("no error")
			}
			got := f.lines()
			i := 0
			for i < len(got) && !strings.HasPrefix(got[i], c.fail+" ") {
				i++
			}
			if i == len(got) || !reflect.DeepEqual(got[i+1:], c.want) {
				t.Fatalf("calls:\n%s\nwant after %q:\n%s", strings.Join(got, "\n"), c.fail, strings.Join(c.want, "\n"))
			}
		})
	}
}

// scrubScript replaces the startup script's temp path, which changes every run.
func scrubScript(calls []string) []string {
	var out []string
	for _, c := range calls {
		if i := strings.Index(c, "startup-script="); i >= 0 {
			j := strings.Index(c[i:], " ")
			c = c[:i] + "startup-script=SCRIPT" + c[i+j:]
		}
		out = append(out, c)
	}
	return out
}
