package docker

import (
	"context"
	"io"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// Runner manages game containers via Docker Compose / Engine API (implemented in Phase 1).
type Runner struct {
	ComposeBinary string
}

// Compile-time check that Runner satisfies core.DockerRunner.
var _ core.DockerRunner = (*Runner)(nil)

func (r *Runner) Deploy(_ context.Context, _ core.DeployRequest) (*core.ContainerInfo, error) {
	return nil, core.ErrNotImplemented
}

func (r *Runner) Start(_ context.Context, _ string) error {
	return core.ErrNotImplemented
}

func (r *Runner) Stop(_ context.Context, _ string, _ time.Duration) error {
	return core.ErrNotImplemented
}

func (r *Runner) Restart(_ context.Context, _ string, _ time.Duration) error {
	return core.ErrNotImplemented
}

func (r *Runner) Remove(_ context.Context, _ string, _ bool) error {
	return core.ErrNotImplemented
}

func (r *Runner) Inspect(_ context.Context, _ string) (*core.ContainerInfo, error) {
	return nil, core.ErrNotImplemented
}

func (r *Runner) Stats(_ context.Context, _ string) (*core.ContainerStats, error) {
	return nil, core.ErrNotImplemented
}

func (r *Runner) Logs(_ context.Context, _ string, _ core.LogOptions) (io.ReadCloser, error) {
	return nil, core.ErrNotImplemented
}

func (r *Runner) Exec(_ context.Context, _ string, _ []string) (*core.ExecResult, error) {
	return nil, core.ErrNotImplemented
}

func (r *Runner) PullImage(_ context.Context, _ string) (string, error) {
	return "", core.ErrNotImplemented
}
