//go:build !linux

package main

import "os"

// The caller removes the temporary name after publishing.
func publishPEM(temp, path string) error { return os.Link(temp, path) }
