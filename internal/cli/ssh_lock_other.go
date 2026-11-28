//go:build !unix

package cli

func lockSSH(string) (func(), error) { return func() {}, nil }
