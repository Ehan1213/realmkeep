package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/store"
)

func openTestStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "realmkeep.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestMigrationsIdempotent(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	versions, err := st.AppliedMigrations(ctx)
	if err != nil {
		t.Fatalf("AppliedMigrations: %v", err)
	}
	if len(versions) != 1 || versions[0] != "0001_initial.sql" {
		t.Fatalf("expected [0001_initial.sql], got %v", versions)
	}

	// Re-running Migrate must be a no-op.
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}
}

func TestStoreCRUDAndConstraints(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	host := &core.Host{
		ID:          "host-local",
		Name:        "homelab-01",
		Hostname:    "homelab-01.lan",
		OSVersion:   "Ubuntu 24.04.1 LTS",
		CPUModel:    "AMD Ryzen 5 5600G",
		CPUCores:    12,
		RAMTotalMB:  32768,
		SwapTotalMB: 4096,
		DataPath:    "/srv/realmkeep/games",
		BackupPath:  "/mnt/hdd/realmkeep/backups",
		IsLocal:     true,
	}
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatalf("UpsertHost: %v", err)
	}

	gotHost, err := st.GetHost(ctx, host.ID)
	if err != nil {
		t.Fatalf("GetHost: %v", err)
	}
	if gotHost.RAMTotalMB != 32768 || gotHost.BackupPath != "/mnt/hdd/realmkeep/backups" {
		t.Fatalf("unexpected host: %+v", gotHost)
	}

	inst := &core.Instance{
		ID:               "inst-rsdw-1",
		HostID:           host.ID,
		Slug:             "dragonwilds-main",
		GameID:           "dragonwilds",
		DisplayName:      "Dragonwilds Main",
		Image:            "ghcr.io/runescape/rsdw-dedicated:latest",
		RAMReservationMB: 4096,
		RAMLimitMB:       6144,
		CPULimit:         4.0,
		IdleTimeoutMin:   30,
		DataDir:          "/srv/realmkeep/games/dragonwilds-main/data",
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	// Duplicate slug on same host must conflict.
	dup := *inst
	dup.ID = "inst-rsdw-2"
	if err := st.CreateInstance(ctx, &dup); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict on duplicate slug, got %v", err)
	}

	// Exact port match constraint: mismatched host/container port when exact_port_match=true must fail.
	badPort := &core.PortAllocation{
		HostID:         host.ID,
		InstanceID:     inst.ID,
		Purpose:        "game",
		Protocol:       "udp",
		HostPort:       7778,
		ContainerPort:  7777,
		BindAddr:       "0.0.0.0",
		ExactPortMatch: true,
	}
	if err := st.AllocatePort(ctx, badPort); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict on exact_port_match violation, got %v", err)
	}

	goodPort := &core.PortAllocation{
		HostID:         host.ID,
		InstanceID:     inst.ID,
		Purpose:        "game",
		Protocol:       "udp",
		HostPort:       7777,
		ContainerPort:  7777,
		BindAddr:       "0.0.0.0",
		ExactPortMatch: true,
	}
	if err := st.AllocatePort(ctx, goodPort); err != nil {
		t.Fatalf("AllocatePort: %v", err)
	}

	// Port collision on same host+protocol+host_port must conflict.
	if err := st.AllocatePort(ctx, goodPort); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict on duplicate port, got %v", err)
	}

	// Backups & checkpoints.
	bk := &core.Backup{
		ID:          "bk-1",
		HostID:      host.ID,
		InstanceID:  inst.ID,
		Kind:        core.BackupKindPreUpdate,
		Tag:         "pre-update",
		ArchivePath: "/mnt/hdd/realmkeep/backups/dragonwilds-main/bk-1.tar.zst",
		SizeBytes:   123456,
		SHA256:      "deadbeef",
		ImageDigest: "sha256:abc",
	}
	if err := st.CreateBackup(ctx, bk); err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	backups, err := st.ListBackups(ctx, inst.ID)
	if err != nil || len(backups) != 1 || backups[0].Kind != core.BackupKindPreUpdate {
		t.Fatalf("ListBackups: len=%d err=%v", len(backups), err)
	}

	// Settings.
	if err := st.SetSetting(ctx, core.Setting{Key: "discord.guild_id", Value: "12345"}); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	setting, err := st.GetSetting(ctx, "discord.guild_id")
	if err != nil || setting.Value != "12345" {
		t.Fatalf("GetSetting: %+v err=%v", setting, err)
	}

	// Service audit logging.
	svc, err := core.NewService(core.Dependencies{Store: st})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if err := svc.RegisterHost(ctx, core.Actor{Type: core.ActorCLI, ID: "admin"}, host); err != nil {
		t.Fatalf("RegisterHost: %v", err)
	}
	audits, err := svc.ListAudit(ctx, 10)
	if err != nil || len(audits) != 1 || audits[0].Action != "host.register" {
		t.Fatalf("ListAudit: %+v err=%v", audits, err)
	}

	// Deleting instance cascades ports and backups.
	if err := st.DeleteInstance(ctx, inst.ID); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}
	ports, err := st.ListInstancePorts(ctx, inst.ID)
	if err != nil || len(ports) != 0 {
		t.Fatalf("expected 0 ports after cascade delete, got %d (err=%v)", len(ports), err)
	}
	backups, err = st.ListBackups(ctx, inst.ID)
	if err != nil || len(backups) != 0 {
		t.Fatalf("expected 0 backups after cascade delete, got %d (err=%v)", len(backups), err)
	}
}

func TestStoreConcurrentOpenOnExistingFileDB(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")

	// Seed DB first so migrations already exist, then open concurrently as multiple CLI invocations would.
	seed, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("seed open: %v", err)
	}
	_ = seed.Close()

	const callers = 6
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := store.Open(ctx, dbPath)
			if s != nil {
				_ = s.Close()
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent store.Open failed: %v", err)
		}
	}
}

func TestStoreConcurrentOpenOnBrandNewFileDB(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "brandnew.db")

	const callers = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s, err := store.Open(ctx, dbPath)
			if s != nil {
				_ = s.Close()
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent brand-new store.Open failed: %v", err)
		}
	}

	// Verify DB is healthy and migrations were recorded cleanly.
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-open after concurrent init failed: %v", err)
	}
	defer s.Close()

	versions, err := s.AppliedMigrations(ctx)
	if err != nil {
		t.Fatalf("AppliedMigrations: %v", err)
	}
	if len(versions) != 1 || versions[0] != "0001_initial.sql" {
		t.Fatalf("expected [0001_initial.sql], got %v", versions)
	}
}
