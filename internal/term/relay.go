package term

import (
	"os"

	"skybuild/internal/osx"
	"skybuild/internal/relay"
)

// startRelay runs a pane through internal/relay: Args is an ssh command line whose remote
// command is `sky-agent pty …`. No pseudo-terminal here; the machine's agent has it.
func startRelay(s Spec) (proc, error) {
	env := append(os.Environ(), s.Env...)
	return relay.Start(osx.Which(s.Args[0]), s.Args[1:], env, s.Dir)
}
