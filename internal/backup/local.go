package backup

import (
	"context"
	"io"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// LocalDestination stores .tar.zst backups and tagged checkpoints on the local filesystem.
// Full implementation lands in Phase 1; rclone offsite adapter lands in v1.1.
type LocalDestination struct {
	BaseDir string
}

// Compile-time check that LocalDestination satisfies core.BackupDestination.
var _ core.BackupDestination = (*LocalDestination)(nil)

func (d *LocalDestination) Name() string {
	return "local"
}

func (d *LocalDestination) Save(_ context.Context, _ core.BackupSaveRequest) (*core.BackupArtifact, error) {
	return nil, core.ErrNotImplemented
}

func (d *LocalDestination) Restore(_ context.Context, _ core.BackupRestoreRequest) error {
	return core.ErrNotImplemented
}

func (d *LocalDestination) List(_ context.Context, _, _ string) ([]core.BackupArtifact, error) {
	return nil, core.ErrNotImplemented
}

func (d *LocalDestination) Delete(_ context.Context, _ string) error {
	return core.ErrNotImplemented
}

func (d *LocalDestination) Open(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, core.ErrNotImplemented
}
