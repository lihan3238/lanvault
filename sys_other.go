//go:build !windows

package main

import (
	"errors"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

func openRead(name string) (*os.File, error) { return os.Open(name) }

// restartSelf replaces this process with the program file now on disk, keeping
// the process ID, so service managers see no restart. It returns only on failure.
func restartSelf() error {
	os.Setenv("LANVAULT_RESTARTED", "1")
	return syscall.Exec(selfPath, os.Args, os.Environ())
}

// detectSystemProxy reads the macOS network proxy settings. Elsewhere proxies
// come from HTTPS_PROXY / HTTP_PROXY, which Go already uses.
func detectSystemProxy() *url.URL {
	if runtime.GOOS != "darwin" {
		return nil
	}
	out, err := exec.Command("scutil", "--proxy").Output()
	if err != nil {
		return nil
	}
	return parseScutil(string(out))
}

// Running in the background is a Windows double-click convenience; elsewhere
// use the system's own tools (nohup, systemd, launchd).
func ownConsole() bool          { return false }
func setConsoleVisible(on bool) {}
func startBackground(log *os.File) (*exec.Cmd, error) {
	return nil, errors.New("only on Windows")
}
