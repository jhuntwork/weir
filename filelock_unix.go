//go:build unix

package main

import (
	"errors"
	"os"
	"syscall"
)

// tryLockExclusive takes an advisory lock on f without waiting. It returns false
// when another open file description holds it. The kernel drops the lock when the
// holder exits or crashes, so a stale owner is detected reliably and a reused
// process id cannot fool it.
func tryLockExclusive(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return false, err
}
