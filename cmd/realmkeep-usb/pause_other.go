//go:build !windows

package main

import "io"

func pauseOnError(io.Writer) {}
