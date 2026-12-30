package profile_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Ehan1213/realmkeep/internal/profile"
)

func TestHardwareFixtures(t *testing.T) {
	t.Run("8gb-tight", func(t *testing.T) {
		p, err := profile.LoadFixture(filepath.Join("..", "..", "dev", "fixtures", "8gb-tight.json"))
		if err != nil {
			t.Fatalf("LoadFixture(8gb-tight): %v", err)
		}
		if p.RAMTotalMB != 8192 || p.CPUCores != 4 || len(p.BlockDevices) != 1 {
			t.Fatalf("unexpected 8gb-tight profile: %+v", p)
		}

		fp := &profile.FixtureProfiler{ProfileData: *p}
		got, err := fp.Profile(context.Background())
		if err != nil {
			t.Fatalf("Profile: %v", err)
		}
		rec, err := fp.Recommend(got)
		if err != nil {
			t.Fatalf("Recommend: %v", err)
		}
		if rec.OSReserveRAMMB != 1536 || rec.UsableGameRAMMB != 6656 {
			t.Fatalf("unexpected RAM recommendation: %+v", rec)
		}
		if rec.DataPath != "/srv/realmkeep/games" || rec.BackupPath != "/srv/realmkeep/backups" {
			t.Fatalf("unexpected paths: data=%s backup=%s", rec.DataPath, rec.BackupPath)
		}
	})

	t.Run("32gb-nvme-hdd", func(t *testing.T) {
		p, err := profile.LoadFixture(filepath.Join("..", "..", "dev", "fixtures", "32gb-nvme-hdd.json"))
		if err != nil {
			t.Fatalf("LoadFixture(32gb-nvme-hdd): %v", err)
		}
		if p.RAMTotalMB != 32768 || p.CPUCores != 12 || len(p.BlockDevices) != 2 {
			t.Fatalf("unexpected 32gb-nvme-hdd profile: %+v", p)
		}

		fp := &profile.FixtureProfiler{ProfileData: *p}
		rec, err := fp.Recommend(p)
		if err != nil {
			t.Fatalf("Recommend: %v", err)
		}
		if rec.OSReserveRAMMB != 2048 || rec.UsableGameRAMMB != 30720 {
			t.Fatalf("unexpected RAM recommendation: %+v", rec)
		}
		if rec.DataPath != "/srv/realmkeep/games" || rec.BackupPath != "/mnt/hdd/realmkeep/backups" {
			t.Fatalf("expected HDD backup path, got data=%s backup=%s", rec.DataPath, rec.BackupPath)
		}
	})
}
