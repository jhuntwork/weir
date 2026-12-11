//go:build !unix

package main

import "errors"

// freeDiskBytes is unavailable on this platform, so the log store falls back
// to its minimum budget.
func freeDiskBytes(string) (uint64, error) {
	return 0, errors.New("free disk space is not available on this platform")
}
