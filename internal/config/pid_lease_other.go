//go:build !unix

package config

import "errors"

func defaultProcessAlive(pid int) (alive bool, err error) {
	if pid <= 0 {
		return false, nil
	}
	return false, errors.New("config: process liveness probing is unsupported on this platform")
}
