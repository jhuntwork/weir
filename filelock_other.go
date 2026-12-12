//go:build !unix

package main

import "os"

// tryLockExclusive is not available on this platform, so every lock appears to
// be free. Weir then cannot tell a live owner from a dead one and behaves as it
// did before ownership existed.
func tryLockExclusive(*os.File) (bool, error) { return true, nil }
