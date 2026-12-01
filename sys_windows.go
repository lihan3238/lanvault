//go:build windows

package main

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// openRead opens a file for reading but still lets it be renamed, so a download
// in progress does not block someone else from saving a new version.
// (os.Open on Windows omits FILE_SHARE_DELETE.)
func openRead(name string) (*os.File, error) {
	long := name
	if len(long) >= 248 && !strings.HasPrefix(long, `\\`) {
		long = `\\?\` + long
	}
	p, err := syscall.UTF16PtrFromString(long)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(h), name), nil
}

// restartSelf starts the program file now on disk in this console and exits;
// the new process picks up the port this one just released.
func restartSelf() error {
	cmd := exec.Command(selfPath, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "LANVAULT_RESTARTED=1")
	if err := cmd.Start(); err != nil {
		return err
	}
	os.Exit(0)
	return nil
}
