//go:build !unix

package local

import (
	"errors"
	"syscall"
)

var errLocked = errors.New("locked by another process")

var errUnsupported = errors.New("local mode runs on Linux and macOS only")

func lockFile(string, bool) (func(), error) { return nil, errUnsupported }

func processAlive(int) bool { return false }

func signal(int, syscall.Signal) error { return errUnsupported }

func detachAttr() *syscall.SysProcAttr { return nil }

func isRoot() bool { return false }
