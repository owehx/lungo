package engine

import (
	"context"
	"os"
	"strconv"
	"sync"
	"time"

	"skybuild/internal/sshx"
)

// RelayAttachArgs is AttachArgsIn for a pane that goes through internal/relay: ssh without a
// remote terminal (-T) to `sky-agent pty`, which runs the attach in a terminal of its own on
// the machine and never lets more output be on its way than the link carries in about a
// round trip. On a slow or congested line the pane then shows a slightly old screen instead
// of freezing behind a queue of old ones (see internal/relay).
//
// false: use AttachArgsIn. That is a plain shell pane (no session), SKY_RELAY=0, or the agent
// isn't on the machine yet: it is put there in the background, waiting a few seconds at most.
func (e *Engine) RelayAttachArgs(ctx context.Context, machine, session string, o AttachOptions, cols, rows int) ([]string, bool) {
	if session == "" || os.Getenv("SKY_RELAY") == "0" || IsLocal(machine) {
		return nil, false
	}
	rel, ok := e.relayAgent(ctx, machine)
	if !ok {
		return nil, false
	}
	m, err := e.Machine(machine)
	if err != nil {
		return nil, false
	}
	t := e.Target(m)
	args := []string{"ssh", "-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3"}
	if sock := termSocket(); sock != "" {
		args = append(args, "-o", "ControlPath="+sock)
	}
	args = append(args, t.TerminalOptions()...)
	// -T: no terminal on the machine for ssh (the agent makes one); -e none: the stream is
	// binary, so no ~ escapes.
	remote := sshx.RemotePath + `exec "$HOME/` + rel + `" pty --cols ` + strconv.Itoa(max(cols, 1)) + ` --rows ` + strconv.Itoa(max(rows, 1)) +
		` --term xterm-256color -- /bin/sh -c ` + sshx.Quote(sshx.RemotePath+attachScript(session, o))
	return append(args, "-T", "-e", "none", t.Dest(), "--", remote), true
}

var relayWarm = struct {
	sync.Mutex
	busy map[string]chan struct{}
	at   map[string]time.Time // the last failed try, so a machine without it isn't asked on every pane
}{busy: map[string]chan struct{}{}, at: map[string]time.Time{}}

// relayAgent is the agent's path on the machine, once it's there. The first pane on a machine
// puts it there (one check over the machine's connection; an upload the first time) and
// waits for that up to a few seconds; panes asking meanwhile wait for the same try.
func (e *Engine) relayAgent(ctx context.Context, machine string) (string, bool) {
	if v, ok := agentReady.Load(machine); ok {
		return v.(string), true
	}
	relayWarm.Lock()
	ch, busy := relayWarm.busy[machine]
	if !busy {
		if time.Since(relayWarm.at[machine]) < time.Minute {
			relayWarm.Unlock()
			return "", false
		}
		ch = make(chan struct{})
		relayWarm.busy[machine] = ch
		go func() {
			c, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			_, err := e.ensureAgent(c, machine)
			cancel()
			relayWarm.Lock()
			delete(relayWarm.busy, machine)
			if err != nil {
				relayWarm.at[machine] = time.Now()
			}
			relayWarm.Unlock()
			close(ch)
		}()
	}
	relayWarm.Unlock()
	select {
	case <-ch:
	case <-time.After(4 * time.Second):
	case <-ctx.Done():
	}
	if v, ok := agentReady.Load(machine); ok {
		return v.(string), true
	}
	return "", false
}
