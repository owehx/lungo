package engine

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"skybuild/internal/sshx"
)

// PaneHistory is the last lines of a session's pane, history and screen, with colours (tmux
// capture-pane -e), for the app to scroll through on this computer: a scroll then moves at
// once, instead of a round trip to the machine per step. It comes over gzipped (5–10 times
// smaller), which is what matters on a slow line.
func (e *Engine) PaneHistory(ctx context.Context, machine, session string, lines int) (string, error) {
	lines = min(max(lines, 50), 10000)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	capture := `tmux capture-pane -p -e -S -` + strconv.Itoa(lines) + ` -t "=$s:" 2>/dev/null`
	if IsLocal(machine) {
		return e.runOn(ctx, machine, "s="+sshx.Quote(session)+"; "+capture)
	}
	out, err := e.runOn(ctx, machine, "s="+sshx.Quote(session)+"; "+capture+" | gzip -1 -c | base64 | tr -d '\\n'")
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
	if err != nil {
		return "", errors.New("the machine's answer was garbled")
	}
	if len(raw) == 0 {
		return "", errors.New("there's no such session there")
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(zr, 16<<20))
	return string(b), err
}
