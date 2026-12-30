package ansible

import (
	"context"
	"io"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// DisposableRunner runs embedded Ansible playbooks inside a digest-pinned container
// over ephemeral loopback SSH (127.0.0.1), cleaning up keys via defer and boot sweep.
// Full implementation lands in Phase 5.
type DisposableRunner struct {
	PinnedImageDigest string
}

// Compile-time check that DisposableRunner satisfies core.AnsibleRunner.
var _ core.AnsibleRunner = (*DisposableRunner)(nil)

func (r *DisposableRunner) Run(_ context.Context, _ core.ProvisionRequest, _ io.Writer) (*core.ProvisionResult, error) {
	return nil, core.ErrNotImplemented
}

func (r *DisposableRunner) CleanupKeys(_ context.Context) error {
	return nil
}
