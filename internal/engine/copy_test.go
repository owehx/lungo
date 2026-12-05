package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"skybuild/internal/config"
	"skybuild/internal/events"
	"skybuild/internal/model"
	"skybuild/internal/paths"
	"skybuild/internal/provider/gcp"
)

// copyWorld is a sky home with heaven in it, and fakes for everything a copy reaches: gcloud
// answers from a table and every call (gcloud or a step on a machine) lands in one log.
type copyWorld struct {
	e       *Engine
	mu      sync.Mutex
	log     []string
	answers map[string]string
	script  string // the copy's startup script, read while its VM is created
}

func newCopyWorld(t *testing.T, src *model.Machine) *copyWorld {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SKYBUILD_HOME", filepath.Join(home, ".skybuild"))
	if err := config.Update(func(c *config.Config) error { c.Put(src); return nil }); err != nil {
		t.Fatal(err)
	}
	w := &copyWorld{e: New(), answers: map[string]string{
		"compute instances describe heaven": `{"name":"heaven","status":"RUNNING","machineType":"zones/us-east4-a/machineTypes/e2-standard-16",
			"tags":{"items":["skybuild","spawn-web"]},
			"disks":[{"deviceName":"persistent-disk-0","boot":true,"source":"zones/us-east4-a/disks/heaven"},
			         {"deviceName":"skydata","source":"zones/us-east4-a/disks/heaven-data"}]}`,
		"compute disks describe heaven":      `{"sizeGb":"30","type":"diskTypes/pd-balanced"}`,
		"compute disks describe heaven-data": `{"sizeGb":"1030","type":"diskTypes/pd-balanced"}`,
		"compute instances create heaven-2":  `[{"name":"heaven-2","status":"RUNNING","networkInterfaces":[{"accessConfigs":[{"natIP":"34.86.1.2"}]}]}]`,
	}}
	w.e.tsChecked = time.Now() // don't ask this computer's Tailscale
	saved := copyDo
	t.Cleanup(func() { copyDo = saved })
	copyDo = copySteps{
		copier: func(*Engine) (*gcp.Copier, error) { return &gcp.Copier{Run: w.gcloud}, nil },
		usedGB: func(context.Context, *Engine, *model.Machine) map[string]int {
			w.note("ssh heaven df")
			return map[string]int{"boot": 13, "data": 363}
		},
		madeSafe: func(_ context.Context, _ *Engine, m, src *model.Machine, _ events.Reporter) error {
			w.note("wait until " + m.Name + " is no longer a copy of " + src.Name)
			return nil
		},
		join: func(_ context.Context, _ *Engine, name string, _ events.Reporter) error {
			w.note("join tailnet " + name)
			return nil
		},
		sync: func(_ context.Context, _ *Engine, m *model.Machine, _ events.Reporter) { w.note("sync " + m.Name) },
		now:  func() time.Time { return time.Date(2026, 12, 3, 18, 30, 0, 0, time.UTC) },
	}
	return w
}

func (w *copyWorld) note(s string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, s)
}

func (w *copyWorld) gcloud(_ context.Context, args ...string) (string, error) {
	line := "gcloud " + strings.Join(args, " ")
	for _, a := range args {
		if path, ok := strings.CutPrefix(a, "startup-script="); ok {
			b, _ := os.ReadFile(path)
			w.mu.Lock()
			w.script = string(b)
			w.mu.Unlock()
			line = strings.ReplaceAll(line, path, "SCRIPT")
		}
	}
	w.note(line)
	key := strings.Join(args[:min(4, len(args))], " ")
	w.mu.Lock()
	out, ok := w.answers[key]
	w.mu.Unlock()
	if ok {
		return out, nil
	}
	if args[2] == "describe" {
		return "", errors.New("ERROR: The resource 'x' was not found")
	}
	return "", nil
}

func (w *copyWorld) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.log
	w.log = nil
	return out
}

func heavenMachine() *model.Machine {
	return &model.Machine{Name: "heaven", Provider: model.ProviderGCP, Account: "proj", Region: "us-east4", Zone: "us-east4-a",
		Size: "e2-standard-16", DiskGB: 1030, InstanceID: "heaven", VolumeID: "heaven-data", User: "teddy", OS: "linux",
		Status: model.StatusRunning, PublicIP: "203.0.113.10", TailscaleIP: "100.64.0.9",
		Sync: []string{"claude", "claude-login", "github"}}
}

// Planning a copy only reads; Copy does exactly the planned gcloud calls, makes the copy safe
// before it can reach the internet, and registers it the way `sky new` does.
func TestCopyMachine(t *testing.T) {
	w := newCopyWorld(t, heavenMachine())
	ctx := context.Background()
	// A pair left under the new name by an old machine of that name: a copy starts without.
	if err := editSynced(func(l []SyncedFolder) ([]SyncedFolder, error) {
		return append(l, SyncedFolder{ID: "heaven-2-old", Machine: "heaven-2", Local: "/x", Remote: "/y"}), nil
	}); err != nil {
		t.Fatal(err)
	}

	p, err := w.e.PlanCopy(ctx, CopyOptions{From: "heaven", Name: "heaven-2"})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range w.take() {
		if f := strings.Fields(l); f[0] == "gcloud" && f[3] != "describe" {
			t.Errorf("planning ran %s", l)
		}
	}
	if len(p.Problems) > 0 || p.Method != gcp.CopyByClone || p.DataGB() != 1030 {
		t.Fatalf("plan: %+v", p)
	}
	text := CopyPlanText(p)
	for _, want := range []string{"Copy heaven → heaven-2", "heaven-data    /home volume   1030 GB pd-balanced, 363 GB used → heaven-2-data",
		"disk clones, same zone", "roughly 7–20 minutes", "~$0.68/hour while running", "nothing temporary", "none of heaven's Claude sessions"} {
		if !strings.Contains(text, want) {
			t.Errorf("plan text lacks %q:\n%s", want, text)
		}
	}
	if m, _ := w.e.Machine("heaven-2"); m != nil {
		t.Fatal("planning registered the copy")
	}

	m, err := w.e.Copy(ctx, p, events.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"gcloud compute firewall-rules create skybuild-quarantine --network default --direction EGRESS --action DENY --rules all --destination-ranges 0.0.0.0/0 --target-tags skybuild-quarantine --priority 100 --description sky: no outbound traffic for a machine copy until its first boot made it its own machine --project proj",
		"gcloud compute disks create heaven-2 --zone us-east4-a --type pd-balanced --source-disk heaven --source-disk-zone us-east4-a --project proj",
		"gcloud compute disks create heaven-2-data --zone us-east4-a --type pd-balanced --source-disk heaven-data --source-disk-zone us-east4-a --project proj",
		"gcloud compute instances create heaven-2 --zone us-east4-a --machine-type e2-standard-16 --disk name=heaven-2,boot=yes,auto-delete=yes --disk name=heaven-2-data,device-name=skydata,auto-delete=no,mode=rw --metadata-from-file startup-script=SCRIPT --metadata enable-oslogin=FALSE,block-project-ssh-keys=TRUE --tags skybuild,spawn-web,skybuild-quarantine --labels skybuild=machine,sky-user=teddy,sky-copy-of=heaven --format=json --project proj",
		"wait until heaven-2 is no longer a copy of heaven",
		"gcloud compute instances remove-tags heaven-2 --tags skybuild-quarantine --zone us-east4-a --project proj",
		"join tailnet heaven-2",
		"sync heaven-2",
	}
	if got := w.take(); !reflect.DeepEqual(got, want) {
		t.Fatalf("copy ran:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Registered like a machine `sky new` made, with the source's sync items.
	saved, err := w.e.Machine("heaven-2")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Provider != model.ProviderGCP || saved.Zone != "us-east4-a" || saved.Size != "e2-standard-16" || saved.VolumeID != "heaven-2-data" ||
		saved.DiskGB != 1030 || saved.PublicIP != "34.86.1.2" || saved.Status != model.StatusRunning || saved.Extra["copyOf"] != "heaven" ||
		!reflect.DeepEqual(saved.Sync, []string{"claude", "claude-login", "github"}) || saved.TailscaleIP != "" {
		t.Errorf("saved %+v", saved)
	}
	if m.Name != "heaven-2" {
		t.Errorf("returned %+v", m)
	}
	cfg, _ := os.ReadFile(paths.SSHConfig())
	if !strings.Contains(string(cfg), "Host heaven-2\n  HostName 34.86.1.2\n") ||
		!strings.Contains(string(cfg), "UserKnownHostsFile ~/.skybuild/known_hosts/heaven-2\n") {
		t.Errorf("ssh config:\n%s", cfg)
	}
	if fs, _ := SyncedFolders(); len(fs) != 0 {
		t.Errorf("the copy has synced folders: %+v", fs)
	}

	// The copy's first boot: its own name, a fresh Tailscale node and host keys, no sessions.
	for _, want := range []string{"SKY_NAME='heaven-2'", "SKY_COPY_FROM='heaven'", "find /var/lib/tailscale -mindepth 1 -delete",
		"ssh-keygen -A", "tmux kill-server", ".skybuild/status/*.json", "> /var/lib/skybuild/copied"} {
		if !strings.Contains(w.script, want) {
			t.Errorf("startup script lacks %q", want)
		}
	}
	if out, err := exec.Command("bash", "-n", "-c", w.script).CombinedOutput(); err != nil {
		t.Errorf("startup script: %v %s", err, out)
	}
}

// Nothing is made for a plan that can't go ahead, or for a name already taken.
func TestCopyRefuses(t *testing.T) {
	w := newCopyWorld(t, heavenMachine())
	ctx := context.Background()
	w.answers["compute disks describe heaven-2-data"] = "heaven-2-data" // left behind by an old machine
	p, err := w.e.PlanCopy(ctx, CopyOptions{From: "heaven", Name: "heaven-2"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Problems) != 1 || !strings.Contains(p.Problems[0], "a disk named heaven-2-data already exists") {
		t.Fatalf("problems %q", p.Problems)
	}
	w.take()
	if _, err := w.e.Copy(ctx, p, events.Discard); err == nil {
		t.Fatal("copied despite a problem")
	}
	if got := w.take(); len(got) > 0 {
		t.Fatalf("ran %q", got)
	}

	other := heavenMachine()
	other.Name = "heaven-2"
	if err := config.Update(func(c *config.Config) error { c.Put(other); return nil }); err != nil {
		t.Fatal(err)
	}
	delete(w.answers, "compute disks describe heaven-2-data")
	p, err = w.e.PlanCopy(ctx, CopyOptions{From: "heaven", Name: "heaven-2"})
	if err != nil || len(p.Problems) == 0 || !strings.Contains(p.Problems[0], "already have a machine named heaven-2") {
		t.Fatalf("plan for a taken name: %v %q", err, p.Problems)
	}
	p.Problems = nil // even a plan that says nothing is wrong
	w.take()
	if _, err := w.e.Copy(ctx, p, events.Discard); err == nil || len(w.take()) > 0 {
		t.Fatalf("copied over an existing machine: %v", err)
	}

	if _, err := w.e.PlanCopy(ctx, CopyOptions{From: "heaven", Name: "Bad_Name"}); err == nil {
		t.Error("planned a copy with an invalid name")
	}
}

func TestParseDiskUse(t *testing.T) {
	got := parseDiskUse("Mounted on 1G-blocks  Used\n/                 13\n/home            363\n")
	if !reflect.DeepEqual(got, map[string]int{"boot": 13, "data": 363}) {
		t.Errorf("got %v", got)
	}
	got = parseDiskUse("Mounted on Used\n/ 13\n/home 363\n")
	if !reflect.DeepEqual(got, map[string]int{"boot": 13, "data": 363}) {
		t.Errorf("got %v", got)
	}
}

func TestSharedHostKey(t *testing.T) {
	t.Setenv("SKYBUILD_HOME", t.TempDir())
	if err := os.MkdirAll(paths.KnownHosts(), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(paths.KnownHosts(), name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("heaven", "203.0.113.10 ssh-ed25519 AAAAold\n")
	write("heaven-2", "34.86.1.2 ssh-ed25519 AAAAnew\n")
	if sharedHostKey("heaven-2", "heaven") {
		t.Error("different keys reported as shared")
	}
	write("heaven-2", "34.86.1.2 ssh-ed25519 AAAAold\n")
	if !sharedHostKey("heaven-2", "heaven") {
		t.Error("the source's key on the copy went unnoticed")
	}
}
