//go:build unix && !darwin

package host

// recordSession is not needed where the environment marker can be read.
func recordSession(string, int) error { return nil }
