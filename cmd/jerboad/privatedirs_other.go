//go:build !windows

package main

// restrictDataDirs has nothing to do where the stores check the owner and
// mode of their own files.
func restrictDataDirs(string, ...string) error { return nil }
