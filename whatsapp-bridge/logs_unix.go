//go:build unix

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// redirectOutput replaces file descriptors 1 and 2 in place, so every writer
// -- fmt, whatsmeow's logger, a runtime panic -- lands in f, and a write racing
// with the switch goes to one file or the other, never to a closed one.
func redirectOutput(f *os.File) error {
	fd := int(f.Fd())
	if err := unix.Dup2(fd, 1); err != nil {
		return err
	}
	return unix.Dup2(fd, 2)
}
