//go:build windows

package main

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

func isElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

func tryElevate() (bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return false, fmt.Errorf("resolve executable path: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}

	verbPtr, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return false, err
	}
	exePtr, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return false, err
	}
	argsPtr, err := windows.UTF16PtrFromString(quoteWindowsArgs(os.Args[1:]))
	if err != nil {
		return false, err
	}
	var cwdPtr *uint16
	if cwd != "" {
		cwdPtr, err = windows.UTF16PtrFromString(cwd)
		if err != nil {
			return false, err
		}
	}

	if err := windows.ShellExecute(0, verbPtr, exePtr, argsPtr, cwdPtr, windows.SW_SHOWNORMAL); err != nil {
		return false, fmt.Errorf("UAC elevation failed: %w", err)
	}
	return true, nil
}

func quoteWindowsArgs(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, a := range args {
		quoted = append(quoted, windows.EscapeArg(a))
	}
	return strings.Join(quoted, " ")
}
