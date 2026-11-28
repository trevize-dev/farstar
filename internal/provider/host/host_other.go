//go:build !unix

package host

import "farstar.sh/farstar/internal/provider"

// Name is the registered driver name.
const Name = "host"

// Warning is shown once when a host connection is added.
const Warning = "warning: host sandboxes are NOT isolated: they run as this server's user, on its kernel and network, and can read each other's files. Only run code you trust."

func init() {
	provider.Register(Name, func(provider.Credentials) (provider.Driver, error) {
		return nil, provider.Errorf(Name, "new", provider.KindUnsupported, "the host driver runs on Linux and macOS only")
	})
}
