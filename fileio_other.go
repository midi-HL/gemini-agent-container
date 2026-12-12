//go:build !unix

package main

import "os"

func openRegularFile(path string) (*os.File, error) { return os.Open(path) }
