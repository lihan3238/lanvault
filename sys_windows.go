//go:build windows

package main

import (
	"net/url"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"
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

// detectSystemProxy reads the proxy set in Windows' Internet settings, if enabled.
func detectSystemProxy() *url.URL {
	path, _ := syscall.UTF16PtrFromString(`Software\Microsoft\Windows\CurrentVersion\Internet Settings`)
	var k syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, path, 0, syscall.KEY_READ, &k) != nil {
		return nil
	}
	defer syscall.RegCloseKey(k)
	var typ, enable uint32
	n := uint32(4)
	name, _ := syscall.UTF16PtrFromString("ProxyEnable")
	if syscall.RegQueryValueEx(k, name, nil, &typ, (*byte)(unsafe.Pointer(&enable)), &n) != nil || enable == 0 {
		return nil
	}
	buf := make([]uint16, 1024)
	n = uint32(len(buf) * 2)
	name, _ = syscall.UTF16PtrFromString("ProxyServer")
	if syscall.RegQueryValueEx(k, name, nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &n) != nil {
		return nil
	}
	return parseProxyServer(syscall.UTF16ToString(buf))
}
