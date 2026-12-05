//go:build !linux && !(darwin && cgo)

package wsync

import (
	"context"
	"time"
)

// Elsewhere nothing tells us what changed: every few seconds, everything is looked over.
func (Local) Watch(ctx context.Context, roots []string) (<-chan []string, error) {
	ch := make(chan []string, 1)
	go func() {
		defer close(ch)
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				select {
				case ch <- nil:
				default:
				}
			}
		}
	}()
	return ch, nil
}
