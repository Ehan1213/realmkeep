package core

import "errors"

var (
	// ErrNotFound indicates a requested record does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict indicates a uniqueness constraint or state conflict (e.g. port collision).
	ErrConflict = errors.New("conflict")
	// ErrInvalidInput indicates caller-supplied arguments failed validation.
	ErrInvalidInput = errors.New("invalid input")
	// ErrInsufficientRAM indicates the host does not have enough free RAM to start an instance.
	ErrInsufficientRAM = errors.New("insufficient host RAM")
	// ErrInsufficientDisk indicates free disk headroom is below the required threshold.
	ErrInsufficientDisk = errors.New("insufficient disk space")
	// ErrPlayersOnline indicates an operation was refused because players are currently connected.
	ErrPlayersOnline = errors.New("players currently online")
	// ErrNotImplemented marks scaffolded Phase 1-5 methods not yet implemented.
	ErrNotImplemented = errors.New("not implemented")
)
