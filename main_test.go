package main

import (
	"os"
	"testing"
	"time"
)

// TestMain shortens the process-handling delays so tests that wait them out
// (a daemon holding a pipe, a group that must be killed) finish quickly. They
// are set once, before any test runs. Tests that change them restore them.
func TestMain(m *testing.M) {
	readerGraceAfterExit = 500 * time.Millisecond
	processKillGrace = time.Second
	processWaitSlack = 500 * time.Millisecond
	os.Exit(m.Run())
}
