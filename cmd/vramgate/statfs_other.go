//go:build !linux && !darwin

package main

import "errors"

// freeBytes is not implemented here: vramgate runs on Linux.
func freeBytes(string) (uint64, error) {
	return 0, errors.New("free space is only read on Linux and macOS")
}
