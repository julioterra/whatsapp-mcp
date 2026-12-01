//go:build !unix

package main

import "os"

// redirectOutput on platforms without dup2 (Windows) swaps the os.Stdout and
// os.Stderr variables. fmt and whatsmeow's logger read them on every write,
// so ordinary output follows; a runtime panic still goes to the original.
func redirectOutput(f *os.File) error {
	os.Stdout, os.Stderr = f, f
	return nil
}
