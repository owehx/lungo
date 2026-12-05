package bootstrap

import (
	"strings"
)

// CopiedPath holds the name of the machine a copy became, written at the end of its first
// boot once it no longer carries anything of the source's identity or sessions.
const CopiedPath = "/var/lib/skybuild/copied"

// copyFirst runs before the usual setup, as early in the copy's first boot as sky can reach:
// identity that must never be shared with the source. Tailscale's state is the source's node
// key, so it is wiped and tailscaled starts as a new node. It is never `tailscale logout`:
// with the same node key that would sign the source out. The ssh host keys are made anew.
const copyFirst = `
# ---------- copy of {{FROM}}: its own machine, once ----------
SKY_COPY_NAME={{NAME}}
SKY_COPY_FROM={{FROM}}
SKY_COPY_USER={{USER}}
SKY_COPY_FIRST=0
[ "$(cat {{COPIED}} 2>/dev/null)" = "$SKY_COPY_NAME" ] || SKY_COPY_FIRST=1
if [ "$SKY_COPY_FIRST" = 1 ]; then
  mkdir -p /var/lib/skybuild
  rm -f {{COPIED}}
  echo "[sky] Making this copy of $SKY_COPY_FROM its own machine"
  if [ -e /var/lib/tailscale ] || command -v tailscaled >/dev/null; then
    systemctl stop tailscaled 2>/dev/null
    find /var/lib/tailscale -mindepth 1 -delete 2>/dev/null
    systemctl is-enabled --quiet tailscaled 2>/dev/null && systemctl start tailscaled 2>/dev/null
    echo "[sky] Tailscale reset: this copy joins as a new node"
  fi
  rm -f /etc/ssh/ssh_host_*key /etc/ssh/ssh_host_*key.pub
  ssh-keygen -A
  systemctl restart ssh 2>/dev/null || systemctl restart sshd 2>/dev/null
  echo "[sky] New ssh host keys"
fi
`

// copyLast runs after the usual setup, when /home is surely mounted: nothing of the source's
// sessions may come back here. Two machines resuming the same Claude conversations corrupt
// them, so no tmux server, no session status (Lungo lists sessions from it), and no links to
// the Mac's tunnels (Crema, the browser hub, lungo-control) that belong to the source.
const copyLast = `
# ---------- copy of {{FROM}}: none of its sessions ----------
if [ "$SKY_COPY_FIRST" = 1 ]; then
  step "Clearing $SKY_COPY_FROM's sessions from the copy"
  CH=$(getent passwd "$SKY_COPY_USER" | cut -d: -f6)
  sudo -u "$SKY_COPY_USER" tmux kill-server 2>/dev/null
  if [ -n "$CH" ]; then
    rm -f "$CH"/.skybuild/status/*.json "$CH"/.skybuild/crema/core.json "$CH"/.skybuild/browser/hub.json \
      "$CH"/.skybuild/control.sock "$CH"/.skybuild/control-tools.json
    find "$CH/.claude/sessions" -mindepth 1 -maxdepth 1 -type f -delete 2>/dev/null
  fi
  echo "$SKY_COPY_NAME" > {{COPIED}}
  step "Copy ready"
fi
`

// RenderCopy is the startup script of a copy of the machine from: the usual setup for its own
// name, wrapped in the steps that make it a machine of its own on its first boot. Later boots
// run only the usual setup.
func RenderCopy(o Options, from string) string {
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	fill := strings.NewReplacer("{{NAME}}", q(o.Name), "{{FROM}}", q(from), "{{USER}}", q(o.User), "{{COPIED}}", CopiedPath)
	setup := Render(o)
	shebang, rest, _ := strings.Cut(setup, "\n")
	// copyFirst goes after the setup's opening lines (set -u, its log), before any of its steps.
	head, body, ok := strings.Cut(rest, "\nSKY_NAME=")
	if !ok {
		head, body = "", rest
	} else {
		body = "SKY_NAME=" + body
	}
	return shebang + "\n" + head + "\n" + fill.Replace(copyFirst) + "\n" + body + fill.Replace(copyLast)
}
