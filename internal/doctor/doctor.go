package doctor

import (
	"context"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// Status indicates the outcome of a single diagnostic check.
type Status string

const (
	StatusPass Status = "pass"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
	StatusSkip Status = "skip"
)

// CheckResult represents the outcome of one doctor check (CGNAT, port reachability, UFW/DOCKER-USER, disk/SMART).
type CheckResult struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Status     Status `json:"status"`
	Summary    string `json:"summary"`
	Suggestion string `json:"suggestion,omitempty"`
}

// Report aggregates all checks from a `realmkeep doctor` run.
type Report struct {
	HostID      string        `json:"host_id"`
	Checks      []CheckResult `json:"checks"`
	GeneratedAt time.Time     `json:"generated_at"`
}

// Runner executes host networking, firewall, and storage health checks (implemented in Phase 1).
type Runner struct {
	Firewall core.Firewall
}

// Run executes all configured diagnostic checks.
func (r *Runner) Run(_ context.Context, hostID string) (*Report, error) {
	return &Report{
		HostID:      hostID,
		GeneratedAt: time.Now().UTC(),
	}, core.ErrNotImplemented
}
