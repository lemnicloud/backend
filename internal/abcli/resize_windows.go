//go:build windows

package abcli

import (
	"context"
	"time"
)

// watchResize polls the terminal size on Windows, which has no resize signal.
func watchResize(ctx context.Context, resized func()) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				resized()
			case <-ctx.Done():
				return
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}
