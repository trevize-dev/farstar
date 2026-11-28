//go:build unix && !linux

package desktop

// listenerOwnedBy cannot check socket owners without /proc: it accepts any
// listener.
func listenerOwnedBy(int, string) (bool, error) { return true, nil }

// killMarked needs /proc to find processes; elsewhere only the process group
// is killed.
func killMarked(string) {}
