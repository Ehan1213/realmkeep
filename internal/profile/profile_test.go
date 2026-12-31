package profile_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ehan1213/realmkeep/internal/core"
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
		pal, ok := rec.GameCaps["palworld"]
		if !ok {
			t.Fatalf("expected FixtureProfiler.Recommend to populate GameCaps with palworld, got %+v", rec.GameCaps)
		}
		if pal.Warning == "" {
			t.Fatalf("expected Palworld RAM warning on 8GB fixture host, got empty")
		}
		if _, ok := rec.GameCaps["minecraft"]; !ok {
			t.Fatalf("expected FixtureProfiler.Recommend to populate GameCaps with minecraft, got %+v", rec.GameCaps)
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
		pal, ok := rec.GameCaps["palworld"]
		if !ok {
			t.Fatalf("expected FixtureProfiler.Recommend to populate GameCaps with palworld, got %+v", rec.GameCaps)
		}
		if pal.Warning != "" {
			t.Fatalf("expected no Palworld warning on 32GB fixture host, got %q", pal.Warning)
		}
		if pal.RAMReservationMB != 6144 || pal.RAMLimitMB != 12288 {
			t.Fatalf("unexpected palworld cap on 32GB fixture host: %+v", pal)
		}
	})
}

func TestRecommendSkipsBootEFIAndVFAT(t *testing.T) {
	p := &core.HostProfile{
		RAMTotalMB: 16384,
		CPUCores:   4,
		BlockDevices: []core.BlockDevice{
			{Name: "nvme0n1p1", Path: "/dev/nvme0n1p1", Rotational: false, Transport: "nvme", MountPoint: "/boot/efi", FSType: "vfat", SizeBytes: 1 << 30},
			{Name: "nvme0n1p2", Path: "/dev/nvme0n1p2", Rotational: false, Transport: "nvme", MountPoint: "/", FSType: "ext4", SizeBytes: 24 << 30},
			{Name: "sda", Path: "/dev/sda", Rotational: true, Transport: "sata", MountPoint: "/mnt/hdd", FSType: "ext4", SizeBytes: 40 << 30},
		},
	}
	rec, err := profile.RecommendBaseline(p)
	if err != nil {
		t.Fatalf("RecommendBaseline: %v", err)
	}
	if rec.DataPath != "/srv/realmkeep/games" {
		t.Fatalf("expected DataPath /srv/realmkeep/games (skipping /boot/efi), got %q", rec.DataPath)
	}
	if rec.BackupPath != "/mnt/hdd/realmkeep/backups" {
		t.Fatalf("expected BackupPath /mnt/hdd/realmkeep/backups, got %q", rec.BackupPath)
	}
}

func TestLinuxProfilerProfile(t *testing.T) {
	files := map[string]string{
		"/proc/meminfo": `MemTotal:       33554432 kB
MemFree:         4194304 kB
MemAvailable:   30924800 kB
Buffers:          262144 kB
SwapTotal:       4194304 kB
`,
		"/proc/cpuinfo": `processor	: 0
model name	: AMD Ryzen 5 5600G with Radeon Graphics
cpu cores	: 6

processor	: 1
model name	: AMD Ryzen 5 5600G with Radeon Graphics
cpu cores	: 6

processor	: 2
model name	: AMD Ryzen 5 5600G with Radeon Graphics
cpu cores	: 6

processor	: 3
model name	: AMD Ryzen 5 5600G with Radeon Graphics
cpu cores	: 6
`,
		"/etc/os-release": `NAME="Ubuntu"
VERSION="24.04.1 LTS (Noble Numbat)"
ID=ubuntu
PRETTY_NAME="Ubuntu 24.04.1 LTS"
`,
		"/proc/version": `Linux version 6.8.0-49-generic (buildd@lcy02-amd64-099) (x86_64-linux-gnu-gcc-13) #49-Ubuntu SMP`,
	}

	lsblkJSON := `{
  "blockdevices": [
    {
      "name": "nvme0n1",
      "path": "/dev/nvme0n1",
      "model": "WD Black SN850X 1TB   ",
      "size": 1000204886016,
      "rota": false,
      "tran": "nvme",
      "mountpoint": null,
      "fstype": null,
      "children": [
        {
          "name": "nvme0n1p1",
          "path": "/dev/nvme0n1p1",
          "model": null,
          "size": 999000000000,
          "rota": false,
          "tran": null,
          "mountpoint": "/",
          "fstype": "ext4"
        }
      ]
    },
    {
      "name": "sda",
      "path": "/dev/sda",
      "model": "WDC WD40EFZX-68AWUN0",
      "size": "4000787030016",
      "rota": 1,
      "tran": "sata",
      "mountpoint": "/mnt/hdd",
      "fstype": "ext4"
    }
  ]
}`

	var gotCmd string
	var gotArgs []string
	lp := &profile.LinuxProfiler{
		ReadFileFunc: func(path string) ([]byte, error) {
			content, ok := files[path]
			if !ok {
				return nil, os.ErrNotExist
			}
			return []byte(content), nil
		},
		ExecFunc: func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotCmd = name
			gotArgs = args
			return []byte(lsblkJSON), nil
		},
		StatfsFunc: func(path string) (uint64, uint64, error) {
			switch path {
			case "/":
				return 999000000000, 820000000000, nil
			case "/mnt/hdd":
				return 4000787030016, 3650000000000, nil
			default:
				return 0, 0, os.ErrNotExist
			}
		},
		NetIfacesFunc: func() ([]core.NetworkInterface, error) {
			return []core.NetworkInterface{
				{
					Name:      "enp3s0",
					MAC:       "02:42:ac:11:00:32",
					Addresses: []string{"192.168.1.60/24"},
					IsUp:      true,
				},
			}, nil
		},
		HostnameFunc: func() (string, error) {
			return "homelab-tower", nil
		},
	}

	got, err := lp.Profile(context.Background())
	if err != nil {
		t.Fatalf("Profile() error: %v", err)
	}

	if gotCmd != "lsblk" {
		t.Fatalf("expected lsblk command, got %q", gotCmd)
	}
	wantArgs := []string{"-J", "-b", "-o", "NAME,PATH,MODEL,SIZE,ROTA,TRAN,MOUNTPOINT,FSTYPE"}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("lsblk args = %v, want %v", gotArgs, wantArgs)
	}

	if got.Hostname != "homelab-tower" {
		t.Errorf("Hostname = %q, want homelab-tower", got.Hostname)
	}
	if got.OSVersion != "Ubuntu 24.04.1 LTS" {
		t.Errorf("OSVersion = %q, want Ubuntu 24.04.1 LTS", got.OSVersion)
	}
	if got.KernelVersion != "6.8.0-49-generic" {
		t.Errorf("KernelVersion = %q, want 6.8.0-49-generic", got.KernelVersion)
	}
	if got.CPUModel != "AMD Ryzen 5 5600G with Radeon Graphics" {
		t.Errorf("CPUModel = %q", got.CPUModel)
	}
	if got.CPUCores != 4 {
		t.Errorf("CPUCores = %d, want 4", got.CPUCores)
	}
	if got.RAMTotalMB != 32768 || got.RAMAvailMB != 30200 || got.SwapTotalMB != 4096 {
		t.Errorf("RAM = total:%d avail:%d swap:%d", got.RAMTotalMB, got.RAMAvailMB, got.SwapTotalMB)
	}
	if len(got.BlockDevices) != 3 {
		t.Fatalf("len(BlockDevices) = %d, want 3: %+v", len(got.BlockDevices), got.BlockDevices)
	}
	if got.BlockDevices[1].MountPoint != "/" || got.BlockDevices[1].FreeBytes != 820000000000 {
		t.Errorf("unexpected root partition device: %+v", got.BlockDevices[1])
	}
	if got.BlockDevices[2].MountPoint != "/mnt/hdd" || !got.BlockDevices[2].Rotational || got.BlockDevices[2].FreeBytes != 3650000000000 {
		t.Errorf("unexpected HDD device: %+v", got.BlockDevices[2])
	}
	if len(got.Interfaces) != 1 || got.Interfaces[0].Name != "enp3s0" {
		t.Errorf("unexpected Interfaces: %+v", got.Interfaces)
	}
	if got.CollectedAt.IsZero() {
		t.Errorf("expected non-zero CollectedAt")
	}

	rec, err := lp.Recommend(got)
	if err != nil {
		t.Fatalf("Recommend() error: %v", err)
	}
	if rec.DataPath != "/srv/realmkeep/games" || rec.BackupPath != "/mnt/hdd/realmkeep/backups" {
		t.Errorf("unexpected paths from LinuxProfiler: data=%s backup=%s", rec.DataPath, rec.BackupPath)
	}
}

func TestLinuxProfilerParsingFallbacksAndErrors(t *testing.T) {
	t.Run("memfree_arm_cpu_osrelease_fallback", func(t *testing.T) {
		lp := &profile.LinuxProfiler{
			ReadFileFunc: func(path string) ([]byte, error) {
				switch path {
				case "/proc/meminfo":
					return []byte("MemTotal: 8388608 kB\nMemFree: 2097152 kB\n"), nil
				case "/proc/cpuinfo":
					return []byte("processor\t: 0\nHardware\t: BCM2835\nModel\t\t: Raspberry Pi 4 Model B\n"), nil
				case "/etc/os-release":
					return []byte("NAME=\"Debian GNU/Linux\"\nVERSION=\"12 (bookworm)\"\n"), nil
				case "/proc/version":
					return nil, os.ErrNotExist
				default:
					return nil, os.ErrNotExist
				}
			},
			ExecFunc: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte(`{"blockdevices": []}`), nil
			},
			StatfsFunc:    func(string) (uint64, uint64, error) { return 0, 0, nil },
			NetIfacesFunc: func() ([]core.NetworkInterface, error) { return nil, nil },
			HostnameFunc:  func() (string, error) { return "pi-node", nil },
		}

		got, err := lp.Profile(context.Background())
		if err != nil {
			t.Fatalf("Profile() error: %v", err)
		}
		if got.RAMTotalMB != 8192 || got.RAMAvailMB != 2048 || got.SwapTotalMB != 0 {
			t.Errorf("unexpected mem fallback: %+v", got)
		}
		if got.CPUModel != "Raspberry Pi 4 Model B" || got.CPUCores != 1 {
			t.Errorf("unexpected cpu fallback: model=%q cores=%d", got.CPUModel, got.CPUCores)
		}
		if got.OSVersion != "Debian GNU/Linux 12 (bookworm)" {
			t.Errorf("OSVersion = %q", got.OSVersion)
		}
		if got.KernelVersion != "" {
			t.Errorf("KernelVersion = %q, want empty", got.KernelVersion)
		}
	})

	t.Run("error_on_meminfo_and_lsblk", func(t *testing.T) {
		lp := &profile.LinuxProfiler{
			ReadFileFunc: func(path string) ([]byte, error) {
				return nil, errors.New("read boom")
			},
			HostnameFunc: func() (string, error) { return "h", nil },
		}
		if _, err := lp.Profile(context.Background()); err == nil {
			t.Fatal("expected error when /proc/meminfo fails")
		}

		lp2 := &profile.LinuxProfiler{
			ReadFileFunc: func(path string) ([]byte, error) {
				switch path {
				case "/proc/meminfo":
					return []byte("MemTotal: 1048576 kB\n"), nil
				case "/proc/cpuinfo":
					return []byte("processor : 0\n"), nil
				default:
					return nil, os.ErrNotExist
				}
			},
			ExecFunc: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return nil, errors.New("lsblk failed")
			},
			HostnameFunc: func() (string, error) { return "h", nil },
		}
		if _, err := lp2.Profile(context.Background()); err == nil || !strings.Contains(err.Error(), "lsblk") {
			t.Fatalf("expected lsblk error, got %v", err)
		}
	})
}

func TestParseLSBLKJSON(t *testing.T) {
	t.Run("bool_and_int_and_string_variants_with_children", func(t *testing.T) {
		raw := `{
  "blockdevices": [
    {
      "name": "nvme0n1",
      "model": "Samsung SSD 980 500GB  ",
      "size": 500107862016,
      "rota": false,
      "tran": "nvme",
      "children": [
        {
          "name": "nvme0n1p1",
          "size": "498000000000",
          "mountpoint": "/",
          "fstype": "ext4"
        },
        {
          "name": "nvme0n1p2",
          "size": 2107862016,
          "mountpoint": "[SWAP]",
          "fstype": "swap"
        }
      ]
    },
    {
      "name": "sda",
      "path": "/dev/sda",
      "model": "Seagate IronWolf 4TB",
      "size": "4000787030016",
      "rota": 1,
      "tran": "sata",
      "children": [
        {
          "name": "sda1",
          "path": "/dev/sda1",
          "size": 4000785000000,
          "rota": "1",
          "mountpoints": ["/mnt/hdd"],
          "fstype": "ext4"
        }
      ]
    },
    {
      "name": "sdb",
      "path": "/dev/sdb",
      "size": 256060514304,
      "rota": "0",
      "tran": "sata",
      "mountpoint": "/mnt/ssd",
      "fstype": "xfs"
    }
  ]
}`
		devs, err := profile.ParseLSBLKJSON([]byte(raw))
		if err != nil {
			t.Fatalf("ParseLSBLKJSON error: %v", err)
		}
		if len(devs) != 6 {
			t.Fatalf("len(devs) = %d, want 6: %+v", len(devs), devs)
		}

		// nvme0n1
		if devs[0].Path != "/dev/nvme0n1" || devs[0].Model != "Samsung SSD 980 500GB" || devs[0].Rotational {
			t.Errorf("unexpected nvme0n1: %+v", devs[0])
		}
		// nvme0n1p1 inherits rota=false, tran=nvme, model from parent; size parsed from string
		if devs[1].Path != "/dev/nvme0n1p1" || devs[1].SizeBytes != 498000000000 || devs[1].Rotational || devs[1].Transport != "nvme" || devs[1].MountPoint != "/" {
			t.Errorf("unexpected nvme0n1p1: %+v", devs[1])
		}
		// nvme0n1p2 normalizes [SWAP] to empty mount point
		if devs[2].MountPoint != "" {
			t.Errorf("expected swap mountpoint normalized to empty, got %q", devs[2].MountPoint)
		}
		// sda + sda1 (rota=1 and rota="1", mountpoints array)
		if !devs[3].Rotational || devs[3].SizeBytes != 4000787030016 {
			t.Errorf("unexpected sda: %+v", devs[3])
		}
		if !devs[4].Rotational || devs[4].MountPoint != "/mnt/hdd" || devs[4].Transport != "sata" {
			t.Errorf("unexpected sda1: %+v", devs[4])
		}
		// sdb (rota="0")
		if devs[5].Rotational || devs[5].MountPoint != "/mnt/ssd" {
			t.Errorf("unexpected sdb: %+v", devs[5])
		}

		// Verify RecommendBaseline routes backups to HDD (/mnt/hdd) while keeping games on NVMe/root
		rec, err := profile.RecommendBaseline(&core.HostProfile{
			RAMTotalMB:   32768,
			BlockDevices: devs,
		})
		if err != nil {
			t.Fatalf("RecommendBaseline error: %v", err)
		}
		if rec.DataPath != "/srv/realmkeep/games" || rec.BackupPath != "/mnt/hdd/realmkeep/backups" {
			t.Errorf("unexpected routing: data=%s backup=%s", rec.DataPath, rec.BackupPath)
		}
	})

	t.Run("invalid_inputs", func(t *testing.T) {
		if _, err := profile.ParseLSBLKJSON([]byte("")); err == nil {
			t.Fatal("expected error for empty input")
		}
		if _, err := profile.ParseLSBLKJSON([]byte("{invalid")); err == nil {
			t.Fatal("expected error for malformed JSON")
		}
		if _, err := profile.ParseLSBLKJSON([]byte(`{"blockdevices":[{"name":"sda","rota":"maybe"}]}`)); err == nil {
			t.Fatal("expected error for invalid rota value")
		}
	})
}

func TestRecommendWithCatalogAndLinuxProfiler(t *testing.T) {
	lp := profile.NewLinuxProfiler()

	t.Run("8gb-tight", func(t *testing.T) {
		p, err := profile.LoadFixture(filepath.Join("..", "..", "dev", "fixtures", "8gb-tight.json"))
		if err != nil {
			t.Fatalf("LoadFixture: %v", err)
		}
		rec, err := lp.Recommend(p)
		if err != nil {
			t.Fatalf("Recommend: %v", err)
		}
		if rec.OSReserveRAMMB != 1536 || rec.UsableGameRAMMB != 6656 {
			t.Fatalf("unexpected RAM values: %+v", rec)
		}
		if rec.DataPath != "/srv/realmkeep/games" || rec.BackupPath != "/srv/realmkeep/backups" {
			t.Fatalf("unexpected paths: data=%s backup=%s", rec.DataPath, rec.BackupPath)
		}

		pal, ok := rec.GameCaps["palworld"]
		if !ok {
			t.Fatalf("missing palworld cap: %+v", rec.GameCaps)
		}
		if pal.Warning == "" {
			t.Fatalf("expected Palworld RAM warning on 8GB host, got empty")
		}
		if pal.RAMReservationMB != 6144 || pal.RAMLimitMB != 6656 {
			t.Fatalf("expected palworld reserve=6144 limit=6656 (clamped to usable), got %+v", pal)
		}
		if pal.CPULimit != 3.0 {
			t.Fatalf("expected CPULimit=3.0 on 4-core host, got %v", pal.CPULimit)
		}

		mc, ok := rec.GameCaps["minecraft"]
		if !ok {
			t.Fatalf("missing minecraft cap")
		}
		if mc.Warning != "" || mc.RAMReservationMB != 2048 || mc.RAMLimitMB != 4096 {
			t.Fatalf("unexpected minecraft cap on 8GB host: %+v", mc)
		}

		dw, ok := rec.GameCaps["dragonwilds"]
		if !ok {
			t.Fatalf("missing dragonwilds cap")
		}
		if dw.Warning != "" || dw.RAMReservationMB != 2048 || dw.RAMLimitMB != 6144 {
			t.Fatalf("unexpected dragonwilds cap on 8GB host: %+v", dw)
		}

		if _, ok := rec.GameCaps["dummy"]; !ok {
			t.Fatalf("missing dummy cap")
		}
	})

	t.Run("32gb-nvme-hdd", func(t *testing.T) {
		p, err := profile.LoadFixture(filepath.Join("..", "..", "dev", "fixtures", "32gb-nvme-hdd.json"))
		if err != nil {
			t.Fatalf("LoadFixture: %v", err)
		}
		rec, err := lp.Recommend(p)
		if err != nil {
			t.Fatalf("Recommend: %v", err)
		}
		if rec.OSReserveRAMMB != 2048 || rec.UsableGameRAMMB != 30720 {
			t.Fatalf("unexpected RAM values: %+v", rec)
		}
		if rec.DataPath != "/srv/realmkeep/games" || rec.BackupPath != "/mnt/hdd/realmkeep/backups" {
			t.Fatalf("expected HDD backup routing, got data=%s backup=%s", rec.DataPath, rec.BackupPath)
		}

		pal := rec.GameCaps["palworld"]
		if pal.Warning != "" {
			t.Fatalf("expected no Palworld warning on 32GB host, got %q", pal.Warning)
		}
		if pal.RAMReservationMB != 6144 || pal.RAMLimitMB != 12288 {
			t.Fatalf("unexpected palworld cap on 32GB host: %+v", pal)
		}
		if pal.CPULimit != 6.0 {
			t.Fatalf("expected CPULimit=6.0 on 12-core host, got %v", pal.CPULimit)
		}
	})

	t.Run("nvme_non_root_game_path_and_tight_clamping", func(t *testing.T) {
		p := &core.HostProfile{
			CPUCores:   2,
			RAMTotalMB: 4096,
			BlockDevices: []core.BlockDevice{
				{Name: "nvme0n1p1", Rotational: false, MountPoint: "/mnt/nvme"},
				{Name: "sda1", Rotational: true, MountPoint: "/mnt/hdd"},
			},
		}
		games := []core.GameManifest{
			{
				ID: "heavy",
				RAMFormula: core.RAMFormula{
					BaseMB:        4096,
					RecommendedMB: 8192,
					WarningBelow:  2048,
				},
			},
		}
		rec, err := profile.RecommendWithCatalog(p, games)
		if err != nil {
			t.Fatalf("RecommendWithCatalog: %v", err)
		}
		if rec.DataPath != "/mnt/nvme/realmkeep/games" || rec.BackupPath != "/mnt/hdd/realmkeep/backups" {
			t.Fatalf("unexpected paths: data=%s backup=%s", rec.DataPath, rec.BackupPath)
		}
		// 4096 - 1536 = 2560 usable; >= WarningBelow(2048) but < RecommendedMB(8192) => warning & clamped
		cap := rec.GameCaps["heavy"]
		if cap.Warning == "" {
			t.Fatalf("expected warning when usable (%d) < RecommendedMB (8192)", rec.UsableGameRAMMB)
		}
		if cap.RAMReservationMB != 2560 || cap.RAMLimitMB != 2560 {
			t.Fatalf("expected clamped reserve/limit 2560, got %+v", cap)
		}
	})

	t.Run("nil_profile", func(t *testing.T) {
		if _, err := profile.RecommendWithCatalog(nil, nil); !errors.Is(err, core.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput, got %v", err)
		}
	})
}
