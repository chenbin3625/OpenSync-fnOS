//go:build !linux && !darwin

package main

import "os"

// Without a state directory lock, startup skips recovery of previous runs.
func lockStateDirectory(string) (*os.File, error) { return nil, nil }
