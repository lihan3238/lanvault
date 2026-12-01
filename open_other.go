//go:build !windows

package main

import "os"

func openRead(name string) (*os.File, error) { return os.Open(name) }
