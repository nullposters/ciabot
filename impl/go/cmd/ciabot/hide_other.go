//go:build !linux

package main

// hideProcess has nothing to do without /proc.
func hideProcess() error { return nil }
