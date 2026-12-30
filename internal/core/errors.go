package core

import (
	"errors"
	"fmt"
	"strings"
)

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

// RAMInsufficientError wraps ErrInsufficientRAM with a structured breakdown of active instances.
type RAMInsufficientError struct {
	NeededMB    int64              `json:"needed_mb"`
	AvailableMB int64              `json:"available_mb"`
	Active      []RAMBreakdownItem `json:"active"`
}

// Error formats a human-readable summary including active RAM consumers.
func (e *RAMInsufficientError) Error() string {
	if e == nil {
		return ErrInsufficientRAM.Error()
	}
	base := fmt.Sprintf("%s: need %d MB, available %d MB", ErrInsufficientRAM.Error(), e.NeededMB, e.AvailableMB)
	if len(e.Active) == 0 {
		return base
	}
	parts := make([]string, 0, len(e.Active))
	for _, item := range e.Active {
		parts = append(parts, fmt.Sprintf("%s (%d MB, %d players)", item.Slug, item.RAMReservationMB, item.OnlinePlayers))
	}
	return base + "; active: " + strings.Join(parts, ", ")
}

// Unwrap allows errors.Is(err, ErrInsufficientRAM) to match.
func (e *RAMInsufficientError) Unwrap() error {
	return ErrInsufficientRAM
}
