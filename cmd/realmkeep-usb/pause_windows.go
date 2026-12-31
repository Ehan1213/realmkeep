//go:build windows

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
)

func pauseOnError(stderr io.Writer) {
	if !isTerminal(os.Stdin) {
		return
	}
	fmt.Fprint(stderr, "\nPress Enter to exit...")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}
