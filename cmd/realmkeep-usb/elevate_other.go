//go:build !windows

package main

import "os"

func isElevated() bool {
	return os.Geteuid() == 0
}

func tryElevate() (bool, error) {
	return false, nil
}
