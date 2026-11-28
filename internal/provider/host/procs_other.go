//go:build unix && !linux && !darwin

package host

import "errors"

func sandboxProcesses(string) ([]int, error) {
	return nil, errors.New("the host driver runs on Linux and macOS only")
}
