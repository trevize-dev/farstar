//go:build !unix

package cli

import "os"

// watchResize is a no-op where the platform has no terminal resize signal;
// the remote terminal keeps the size it was opened with.
func watchResize(func()) (stop func()) { return func() {} }

// hangupSignals is empty on platforms without SIGHUP.
var hangupSignals []os.Signal
