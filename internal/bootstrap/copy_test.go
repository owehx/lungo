package bootstrap

import (
	"os/exec"
	"strings"
	"testing"
)

func TestRenderCopy(t *testing.T) {
	s := RenderCopy(Options{Name: "heaven-2", User: "teddy", PublicKey: "ssh-ed25519 AAAA sky", DataDevices: DevicesGCP, DataGB: 1030, AutoTmux: true}, "heaven")

	if !strings.HasPrefix(s, "#!/bin/bash\n") {
		t.Fatalf("no shebang: %.40q", s)
	}
	if out, err := exec.Command("bash", "-n", "-c", s).CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v\n%s", err, out)
	}
	// In this order: its log, the identity reset, the usual setup for the new name, the
	// session cleanup, and last the mark sky waits for.
	order := []string{
		"exec > >(tee -a /var/log/skybuild-setup.log) 2>&1",
		"SKY_COPY_NAME='heaven-2'",
		`[ "$(cat /var/lib/skybuild/copied 2>/dev/null)" = "$SKY_COPY_NAME" ] || SKY_COPY_FIRST=1`,
		"find /var/lib/tailscale -mindepth 1 -delete",
		"rm -f /etc/ssh/ssh_host_*key /etc/ssh/ssh_host_*key.pub",
		"ssh-keygen -A",
		"SKY_NAME='heaven-2'",
		"# ---------- data volume -> /home ----------",
		`step "Ready"`,
		`sudo -u "$SKY_COPY_USER" tmux kill-server`,
		`"$CH"/.skybuild/status/*.json`,
		`echo "$SKY_COPY_NAME" > /var/lib/skybuild/copied`,
	}
	at := -1
	for _, want := range order {
		i := strings.Index(s, want)
		if i < 0 {
			t.Fatalf("missing %q", want)
		}
		if i < at {
			t.Fatalf("%q is out of order", want)
		}
		at = i
	}
	// Logging out would sign the source out too: both hold the same node key.
	if strings.Contains(s, "tailscale logout") {
		t.Error("a copy must never `tailscale logout`")
	}
	if strings.Contains(s, "SKY_NAME='heaven'") {
		t.Error("the copy's setup runs under the source's name")
	}
	if strings.Count(s, "SKY_COPY_FIRST=1") != 1 || strings.Count(s, `if [ "$SKY_COPY_FIRST" = 1 ]`) != 2 {
		t.Error("the copy steps should run once, on the first boot only")
	}
}
