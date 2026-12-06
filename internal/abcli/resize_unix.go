//go:build !windows

package abcli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// watchResize calls resized when the terminal changes size, until ctx ends or the returned
// function is called.
func watchResize(ctx context.Context, resized func()) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
				resized()
			case <-ctx.Done():
				return
			case <-done:
				return
			}
		}
	}()
	return func() { signal.Stop(ch); close(done) }
}
