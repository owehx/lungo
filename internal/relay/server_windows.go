package relay

import (
	"context"
	"errors"
	"io"
)

// Options say what the machine's side runs, and at what size.
type Options struct {
	Cols, Rows int
	Env        []string
	Args       []string
	Dir        string
}

// Serve is the machine's side, which runs on Linux and macOS machines only.
func Serve(ctx context.Context, in io.Reader, out io.Writer, o Options) (int, error) {
	return 1, errors.New("panes aren't relayed from Windows")
}
