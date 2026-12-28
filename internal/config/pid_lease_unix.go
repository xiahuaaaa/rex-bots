//go:build unix

package config

import (
	"errors"
	"syscall"
)

func defaultProcessAlive(pid int) (alive bool, err error) {
	if pid <= 0 {
		return false, nil
	}
	sigErr := syscall.Kill(pid, 0)
	if sigErr == nil {
		return true, nil
	}
	if errors.Is(sigErr, syscall.ESRCH) {
		return false, nil
	}
	if errors.Is(sigErr, syscall.EPERM) {
		// Process exists but is owned by another user -> treat as alive.
		return true, nil
	}
	return false, sigErr
}
