//go:build !windows

package main

import (
	"os"
	"syscall"
)

func openRead(name string) (*os.File, error) { return os.Open(name) }

// restartSelf replaces this process with the program file now on disk, keeping
// the process ID, so service managers see no restart. It returns only on failure.
func restartSelf() error {
	os.Setenv("LANVAULT_RESTARTED", "1")
	return syscall.Exec(selfPath, os.Args, os.Environ())
}
