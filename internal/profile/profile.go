package profile

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// FixtureProfiler implements core.Profiler by returning a pre-recorded hardware fixture JSON.
// Used in unit tests and local dev harness before native Linux profiling is added in Phase 1.
type FixtureProfiler struct {
	ProfileData core.HostProfile
}

// Compile-time check that FixtureProfiler satisfies core.Profiler.
var _ core.Profiler = (*FixtureProfiler)(nil)

// LoadFixture reads a hardware fixture JSON file into a core.HostProfile.
func LoadFixture(path string) (*core.HostProfile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read profile fixture %q: %w", path, err)
	}
	var p core.HostProfile
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("decode profile fixture %q: %w", path, err)
	}
	return &p, nil
}

// Profile returns a copy of the loaded fixture profile.
func (f *FixtureProfiler) Profile(_ context.Context) (*core.HostProfile, error) {
	cp := f.ProfileData
	return &cp, nil
}

// Recommend derives storage paths, OS RAM reserve, and per-game resource caps using
// the embedded game catalog manifests.
func (f *FixtureProfiler) Recommend(p *core.HostProfile) (*core.ProfileRecommendation, error) {
	return recommendWithEmbeddedCatalog(p)
}

// RecommendBaseline computes initial storage and RAM reserve recommendations from a HostProfile.
func RecommendBaseline(p *core.HostProfile) (*core.ProfileRecommendation, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: host profile is nil", core.ErrInvalidInput)
	}

	osReserve := int64(2048)
	if p.RAMTotalMB <= 8192 {
		osReserve = 1536
	}
	usable := p.RAMTotalMB - osReserve
	if usable < 0 {
		usable = 0
	}

	dataPath := "/srv/realmkeep/games"
	backupPath := "/srv/realmkeep/backups"
	var notes []string

	var fastMount, slowMount string
	var fastSize, slowSize int64
	for _, dev := range p.BlockDevices {
		if !isUsableStorageMount(dev) {
			continue
		}
		if !dev.Rotational {
			if fastMount == "" || dev.SizeBytes > fastSize {
				fastMount = dev.MountPoint
				fastSize = dev.SizeBytes
			}
		} else {
			if slowMount == "" || dev.SizeBytes > slowSize {
				slowMount = dev.MountPoint
				slowSize = dev.SizeBytes
			}
		}
	}
	if fastMount != "" && fastMount != "/" {
		dataPath = fastMount + "/realmkeep/games"
	}
	if slowMount != "" {
		backupPath = slowMount + "/realmkeep/backups"
		notes = append(notes, "Separate rotational HDD detected; routing backup archives to HDD while keeping active worlds on SSD/NVMe.")
	} else {
		notes = append(notes, "Single storage tier detected; worlds and backups share the primary disk.")
	}

	return &core.ProfileRecommendation{
		DataPath:        dataPath,
		BackupPath:      backupPath,
		OSReserveRAMMB:  osReserve,
		UsableGameRAMMB: usable,
		GameCaps:        map[string]core.GameResourceCap{},
		Notes:           notes,
	}, nil
}

func isUsableStorageMount(dev core.BlockDevice) bool {
	mp := strings.TrimSpace(dev.MountPoint)
	if mp == "" {
		return false
	}
	if mp == "/boot" || strings.HasPrefix(mp, "/boot/") ||
		strings.HasPrefix(mp, "/snap/") ||
		strings.HasPrefix(mp, "/run/") ||
		strings.HasPrefix(mp, "/sys/") ||
		strings.HasPrefix(mp, "/proc/") ||
		strings.HasPrefix(mp, "/dev/") ||
		strings.HasPrefix(mp, "/cdrom") {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(dev.FSType)) {
	case "vfat", "fat", "fat32", "msdos", "swap", "squashfs", "iso9660", "udf", "tmpfs", "devtmpfs":
		return false
	}
	return true
}
