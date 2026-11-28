//go:build unix

package cli

import (
	"os"
	"os/signal"
	"syscall"
)

// watchResize calls fn every time the local terminal changes size, until
// the returned stop function is called.
func watchResize(fn func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
				fn()
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}

// hangupSignals are the signals besides interrupt that must restore the
// terminal before the process ends.
var hangupSignals = []os.Signal{syscall.SIGHUP, syscall.SIGQUIT}
