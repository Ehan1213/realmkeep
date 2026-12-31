package catalog

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Ehan1213/realmkeep/internal/core"
	"gopkg.in/yaml.v3"
)

type composeDoc struct {
	Services map[string]struct {
		Image          string            `yaml:"image"`
		ContainerName  string            `yaml:"container_name"`
		Restart        string            `yaml:"restart"`
		Command        string            `yaml:"command"`
		Ports          []string          `yaml:"ports"`
		Environment    map[string]string `yaml:"environment"`
		Volumes        []string          `yaml:"volumes"`
		MemLimit       string            `yaml:"mem_limit"`
		MemReservation string            `yaml:"mem_reservation"`
		CPUs           float64           `yaml:"cpus"`
	} `yaml:"services"`
}

func TestNewRegistryAndListGames(t *testing.T) {
	reg, err := NewRegistry()
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}

	games, err := reg.ListGames()
	if err != nil {
		t.Fatalf("ListGames() error = %v", err)
	}

	wantIDs := []string{"custom", "dragonwilds", "dummy", "minecraft", "palworld"}
	if len(games) != len(wantIDs) {
		t.Fatalf("got %d games, want %d", len(games), len(wantIDs))
	}
	for i, want := range wantIDs {
		if games[i].ID != want {
			t.Errorf("games[%d].ID = %q, want %q", i, games[i].ID, want)
		}
	}

	// Verify GetGame returns a defensive copy.
	mc, err := reg.GetGame("minecraft")
	if err != nil {
		t.Fatalf("GetGame(minecraft) error = %v", err)
	}
	mc.Ports[0].ContainerPort = 9999
	mc2, err := reg.GetGame("minecraft")
	if err != nil {
		t.Fatalf("GetGame(minecraft) second call error = %v", err)
	}
	if mc2.Ports[0].ContainerPort != 25565 {
		t.Fatalf("GetGame mutated internal state: got %d, want 25565", mc2.Ports[0].ContainerPort)
	}

	if _, err := reg.GetGame("nonexistent"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("GetGame(nonexistent) error = %v, want ErrNotFound", err)
	}
}

func TestNewRegistryFromFSValidationErrors(t *testing.T) {
	badFS := fstest.MapFS{
		"broken/manifest.yaml":    {Data: []byte("id: broken\nname: Broken\nimage: img:latest\n")},
		"broken/compose.yml.tmpl": {Data: []byte("services: {}\n")},
	}
	if _, err := NewRegistryFromFS(badFS); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for portless manifest, got %v", err)
	}
}

func TestValidateConfig(t *testing.T) {
	reg, err := NewRegistry()
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}

	// Dragonwilds requires OWNER_ID.
	if err := reg.ValidateConfig("dragonwilds", map[string]string{}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("dragonwilds missing OWNER_ID: got %v, want ErrInvalidInput", err)
	}
	if err := reg.ValidateConfig("dragonwilds", map[string]string{"OWNER_ID": "   "}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("dragonwilds blank OWNER_ID: got %v, want ErrInvalidInput", err)
	}
	if err := reg.ValidateConfig("dragonwilds", map[string]string{"OWNER_ID": "76561198000000001"}); err != nil {
		t.Fatalf("dragonwilds valid OWNER_ID: unexpected error = %v", err)
	}

	// Minecraft enum, int, and bool checks.
	if err := reg.ValidateConfig("minecraft", map[string]string{"TYPE": "PAPER", "MAX_PLAYERS": "20", "EULA": "TRUE"}); err != nil {
		t.Fatalf("minecraft valid config: unexpected error = %v", err)
	}
	if err := reg.ValidateConfig("minecraft", map[string]string{"EULA": "true"}); err != nil {
		t.Fatalf("minecraft lowercase true EULA: unexpected error = %v", err)
	}
	if err := reg.ValidateConfig("minecraft", map[string]string{"EULA": "false"}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("minecraft EULA=false: got %v, want ErrInvalidInput", err)
	}
	if err := reg.ValidateConfig("minecraft", map[string]string{"EULA": "FALSE"}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("minecraft EULA=FALSE: got %v, want ErrInvalidInput", err)
	}
	if err := reg.ValidateConfig("minecraft", map[string]string{"EULA": "0"}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("minecraft EULA=0: got %v, want ErrInvalidInput", err)
	}
	if err := reg.ValidateConfig("minecraft", map[string]string{"TYPE": "SPIGOT"}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("minecraft invalid enum: got %v, want ErrInvalidInput", err)
	}
	if err := reg.ValidateConfig("minecraft", map[string]string{"MAX_PLAYERS": "notanint"}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("minecraft invalid int: got %v, want ErrInvalidInput", err)
	}
	if err := reg.ValidateConfig("minecraft", map[string]string{"ENABLE_AUTOPAUSE": "maybe"}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("minecraft invalid bool: got %v, want ErrInvalidInput", err)
	}
}

func TestRenderComposeSecurityAndResourceInvariants(t *testing.T) {
	reg, err := NewRegistry()
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}

	games := []struct {
		id         string
		wantVolume string
		ports      []core.PortAllocation
		env        map[string]string
		cfg        map[string]string
	}{
		{
			id:         "minecraft",
			wantVolume: "/srv/realmkeep/games/mc-1/data:/data",
			ports: []core.PortAllocation{
				{Purpose: "game", Protocol: "tcp", HostPort: 25565, ContainerPort: 25565, BindAddr: "0.0.0.0"},
				{Purpose: "rcon", Protocol: "tcp", HostPort: 25575, ContainerPort: 25575, BindAddr: "127.0.0.1"},
			},
			cfg: map[string]string{"EULA": "TRUE", "TYPE": "PAPER", "MOTD": `Hello: "Realmkeep" #1`},
		},
		{
			id:         "palworld",
			wantVolume: "/srv/realmkeep/games/pal-1/data:/palworld",
			ports: []core.PortAllocation{
				{Purpose: "game", Protocol: "udp", HostPort: 8211, ContainerPort: 8211, BindAddr: "0.0.0.0"},
				{Purpose: "query", Protocol: "udp", HostPort: 27015, ContainerPort: 27015, BindAddr: "0.0.0.0"},
				{Purpose: "rest", Protocol: "tcp", HostPort: 8212, ContainerPort: 8212, BindAddr: "127.0.0.1"},
			},
			cfg: map[string]string{"SERVER_NAME": "Pal Realm"},
		},
		{
			id:         "dragonwilds",
			wantVolume: "/srv/realmkeep/games/dw-1/data:/home/steam/rsdw-dedicated",
			ports: []core.PortAllocation{
				{Purpose: "game", Protocol: "udp", HostPort: 7777, ContainerPort: 7777, BindAddr: "0.0.0.0", ExactPortMatch: true},
				{Purpose: "query", Protocol: "udp", HostPort: 8888, ContainerPort: 8888, BindAddr: "0.0.0.0", ExactPortMatch: true},
			},
			cfg: map[string]string{
				"OWNER_ID":            "0002a1b2c3d4e5f6a7b8c9d0e1f2a3b4",
				"SERVER_NAME":         "Ashenfall",
				"SERVER_PASSWORD":     "dw-pass",
				"RSDW_ADMIN_PASSWORD": "dw-admin",
				"DefaultWorldName":    "Gielinor",
				"MAX_PLAYERS":         "8",
			},
		},
		{
			id:         "dummy",
			wantVolume: "/srv/realmkeep/games/dum-1/data:/data",
			ports: []core.PortAllocation{
				{Purpose: "rest", Protocol: "tcp", HostPort: 18212, ContainerPort: 8212, BindAddr: "127.0.0.1"},
			},
			cfg: map[string]string{
				"SIM_CRASH_ON_START":   "true",
				"SIM_CRASH_EXIT_CODE":  "137",
				"SIM_CRASH_REASON":     "oom",
				"SIM_STARTUP_DELAY_MS": "250",
				"SIM_REQUIRE_OWNER_ID": "true",
				"OWNER_ID":             "owner-123",
				"ADMIN_PASSWORD":       "s3cr3t",
			},
		},
	}

	slugs := map[string]string{
		"minecraft":   "mc-1",
		"palworld":    "pal-1",
		"dragonwilds": "dw-1",
		"dummy":       "dum-1",
	}

	for _, tc := range games {
		t.Run(tc.id, func(t *testing.T) {
			slug := slugs[tc.id]
			rendered, err := reg.RenderCompose(tc.id, core.ComposeRenderParams{
				Instance: core.Instance{
					Slug:             slug,
					DataDir:          "/srv/realmkeep/games/" + slug + "/data",
					RAMReservationMB: 2048,
					RAMLimitMB:       4096,
					CPULimit:         2.5,
				},
				Ports:  tc.ports,
				Config: tc.cfg,
				Env:    tc.env,
				PUID:   1000,
				PGID:   1000,
			})
			if err != nil {
				t.Fatalf("RenderCompose(%s) error = %v", tc.id, err)
			}

			var doc composeDoc
			if err := yaml.Unmarshal(rendered, &doc); err != nil {
				t.Fatalf("rendered compose YAML invalid: %v\n%s", err, string(rendered))
			}

			svc, ok := doc.Services[slug]
			if !ok {
				t.Fatalf("service %q missing from rendered compose:\n%s", slug, string(rendered))
			}
			if svc.Restart != "no" {
				t.Errorf("restart = %q, want \"no\"", svc.Restart)
			}
			if svc.Environment["PUID"] != "1000" || svc.Environment["PGID"] != "1000" {
				t.Errorf("PUID/PGID = %q/%q, want 1000/1000", svc.Environment["PUID"], svc.Environment["PGID"])
			}
			if svc.MemLimit != "4096m" || svc.MemReservation != "2048m" || svc.CPUs != 2.5 {
				t.Errorf("resource limits = (%q, %q, %v), want (4096m, 2048m, 2.5)", svc.MemLimit, svc.MemReservation, svc.CPUs)
			}
			if !containsString(svc.Volumes, tc.wantVolume) {
				t.Errorf("volumes = %v, want %q", svc.Volumes, tc.wantVolume)
			}

			if tc.id == "minecraft" {
				if !containsString(svc.Ports, "127.0.0.1:25575:25575/tcp") {
					t.Errorf("expected loopback RCON port in %v", svc.Ports)
				}
				if svc.Environment["MEMORY"] != "3G" {
					t.Errorf("minecraft default MEMORY = %q, want 3G", svc.Environment["MEMORY"])
				}
			}
			if tc.id == "palworld" {
				if !containsString(svc.Ports, "127.0.0.1:8212:8212/tcp") {
					t.Errorf("expected loopback REST port in %v", svc.Ports)
				}
				if svc.Environment["PLAYERS"] != "16" {
					t.Errorf("palworld PLAYERS = %q, want 16", svc.Environment["PLAYERS"])
				}
				if _, exists := svc.Environment["MAX_PLAYERS"]; exists {
					t.Errorf("palworld should map MAX_PLAYERS to PLAYERS, not emit MAX_PLAYERS")
				}
				if svc.Environment["AUTO_REBOOT_ENABLED"] != "false" {
					t.Errorf("palworld AUTO_REBOOT_ENABLED = %q, want false", svc.Environment["AUTO_REBOOT_ENABLED"])
				}
				if _, exists := svc.Environment["PERIODIC_RESTART_ENABLED"]; exists {
					t.Errorf("palworld should map PERIODIC_RESTART_ENABLED to AUTO_REBOOT_ENABLED")
				}
				if svc.Environment["BACKUP_ENABLED"] != "false" {
					t.Errorf("palworld BACKUP_ENABLED = %q, want false", svc.Environment["BACKUP_ENABLED"])
				}
				if svc.Environment["PORT"] != "8211" || svc.Environment["QUERY_PORT"] != "27015" {
					t.Errorf("palworld PORT/QUERY_PORT = %q/%q, want 8211/27015", svc.Environment["PORT"], svc.Environment["QUERY_PORT"])
				}
				if svc.Environment["REST_API_ENABLED"] != "true" || svc.Environment["REST_API_PORT"] != "8212" {
					t.Errorf("palworld REST_API_ENABLED/REST_API_PORT = %q/%q, want true/8212", svc.Environment["REST_API_ENABLED"], svc.Environment["REST_API_PORT"])
				}
			}
			if tc.id == "dragonwilds" {
				wantEnv := map[string]string{
					"RSDW_OWNER_ID":       "0002a1b2c3d4e5f6a7b8c9d0e1f2a3b4",
					"RSDW_SERVER_NAME":    "Ashenfall",
					"RSDW_PASSWORD":       "dw-pass",
					"RSDW_ADMIN_PASSWORD": "dw-admin",
					"RSDW_WORLD_NAME":     "Gielinor",
					"RSDW_PORT":           "7777",
					"RSDW_BEACON_PORT":    "8888",
				}
				for k, want := range wantEnv {
					if svc.Environment[k] != want {
						t.Errorf("dragonwilds env %s = %q, want %q", k, svc.Environment[k], want)
					}
				}
				for _, forbidden := range []string{"OWNER_ID", "SERVER_NAME", "SERVER_PASSWORD", "DefaultWorldName", "MAX_PLAYERS"} {
					if _, exists := svc.Environment[forbidden]; exists {
						t.Errorf("dragonwilds should not emit unrecognized env var %q", forbidden)
					}
				}
			}
			if tc.id == "dummy" {
				for k, want := range tc.cfg {
					if svc.Environment[k] != want {
						t.Errorf("dummy env %s = %q, want %q", k, svc.Environment[k], want)
					}
				}
			}
		})
	}
}

func TestRenderComposeRejectsInternalPublicBindAndExactPortMismatch(t *testing.T) {
	reg, err := NewRegistry()
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}

	// Minecraft RCON bound to 0.0.0.0 must be rejected.
	_, err = reg.RenderCompose("minecraft", core.ComposeRenderParams{
		Instance: core.Instance{Slug: "mc-bad", DataDir: "/srv/realmkeep/games/mc-bad/data"},
		Ports: []core.PortAllocation{
			{Purpose: "rcon", Protocol: "tcp", HostPort: 25575, ContainerPort: 25575, BindAddr: "0.0.0.0"},
		},
	})
	if !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for non-loopback RCON port, got %v", err)
	}

	// Palworld REST bound to 0.0.0.0 must be rejected.
	_, err = reg.RenderCompose("palworld", core.ComposeRenderParams{
		Instance: core.Instance{Slug: "pal-bad", DataDir: "/srv/realmkeep/games/pal-bad/data"},
		Ports: []core.PortAllocation{
			{Purpose: "rest", Protocol: "tcp", HostPort: 8212, ContainerPort: 8212, BindAddr: "0.0.0.0"},
		},
	})
	if !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for non-loopback REST port, got %v", err)
	}

	// Dragonwilds mismatched host/container ports must be rejected.
	_, err = reg.RenderCompose("dragonwilds", core.ComposeRenderParams{
		Instance: core.Instance{Slug: "dw-bad", DataDir: "/srv/realmkeep/games/dw-bad/data"},
		Ports: []core.PortAllocation{
			{Purpose: "game", Protocol: "udp", HostPort: 7778, ContainerPort: 7777, BindAddr: "0.0.0.0", ExactPortMatch: true},
			{Purpose: "query", Protocol: "udp", HostPort: 8888, ContainerPort: 8888, BindAddr: "0.0.0.0", ExactPortMatch: true},
		},
	})
	if !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for Dragonwilds exact_port_match mismatch on 7777, got %v", err)
	}

	_, err = reg.RenderCompose("dragonwilds", core.ComposeRenderParams{
		Instance: core.Instance{Slug: "dw-bad2", DataDir: "/srv/realmkeep/games/dw-bad2/data"},
		Ports: []core.PortAllocation{
			{Purpose: "game", Protocol: "udp", HostPort: 7777, ContainerPort: 7777, BindAddr: "0.0.0.0"},
			{Purpose: "query", Protocol: "udp", HostPort: 8889, ContainerPort: 8888, BindAddr: "0.0.0.0"},
		},
	})
	if !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for Dragonwilds exact_port_match mismatch on 8888, got %v", err)
	}
}

func TestValidateSaveFiles(t *testing.T) {
	reg, err := NewRegistry()
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}

	// Minecraft: level.dat
	res, err := reg.ValidateSaveFiles("minecraft", []string{"MyWorld/", "MyWorld/level.dat", "MyWorld/region/r.0.0.mca"})
	if err != nil {
		t.Fatalf("minecraft ValidateSaveFiles error = %v", err)
	}
	if !res.Valid || res.MatchedFile != "MyWorld/level.dat" || res.DetectedWorld != "MyWorld" {
		t.Fatalf("unexpected minecraft save result: %+v", res)
	}

	res, err = reg.ValidateSaveFiles("minecraft", []string{"MyWorld/readme.txt"})
	if err != nil {
		t.Fatalf("minecraft invalid save error = %v", err)
	}
	if res.Valid {
		t.Fatalf("expected invalid result when level.dat is missing")
	}

	// Palworld: Level.sav
	res, err = reg.ValidateSaveFiles("palworld", []string{"SaveGames/0/PalWorld/Level.sav", "SaveGames/0/PalWorld/Players/0001.sav"})
	if err != nil {
		t.Fatalf("palworld ValidateSaveFiles error = %v", err)
	}
	if !res.Valid || res.MatchedFile != "SaveGames/0/PalWorld/Level.sav" || res.DetectedWorld != "PalWorld" {
		t.Fatalf("unexpected palworld save result: %+v", res)
	}

	res, err = reg.ValidateSaveFiles("palworld", []string{"world/level.dat"})
	if err != nil {
		t.Fatalf("palworld wrong game save error = %v", err)
	}
	if res.Valid {
		t.Fatalf("expected invalid result for Minecraft save uploaded to Palworld")
	}

	// Dragonwilds: .sav
	res, err = reg.ValidateSaveFiles("dragonwilds", []string{"RSDragonwilds/Saved/SaveGames/MyRealm.sav"})
	if err != nil {
		t.Fatalf("dragonwilds ValidateSaveFiles error = %v", err)
	}
	if !res.Valid || res.MatchedFile != "RSDragonwilds/Saved/SaveGames/MyRealm.sav" || res.DetectedWorld != "MyRealm" {
		t.Fatalf("unexpected dragonwilds save result: %+v", res)
	}

	// Path traversal rejected.
	res, err = reg.ValidateSaveFiles("minecraft", []string{"../../etc/passwd", "world/level.dat"})
	if err != nil {
		t.Fatalf("traversal ValidateSaveFiles error = %v", err)
	}
	if res.Valid {
		t.Fatalf("expected invalid result for path traversal")
	}

	// Unknown game returns ErrNotFound.
	if _, err := reg.ValidateSaveFiles("unknown", []string{"level.dat"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown game, got %v", err)
	}
}

func TestRAMInsufficientErrorContract(t *testing.T) {
	err := &core.RAMInsufficientError{
		NeededMB:    6144,
		AvailableMB: 2048,
		Active: []core.RAMBreakdownItem{
			{InstanceID: "inst-1", Slug: "mc-main", RAMReservationMB: 4096, OnlinePlayers: 3},
		},
	}
	if !errors.Is(err, core.ErrInsufficientRAM) {
		t.Fatalf("errors.Is(err, ErrInsufficientRAM) = false")
	}
	msg := err.Error()
	if !strings.Contains(msg, "mc-main") || !strings.Contains(msg, "6144") {
		t.Fatalf("unexpected Error() message: %q", msg)
	}
}

func TestRenderComposePinnedDigestAndMinecraftFixes(t *testing.T) {
	reg, err := NewRegistry()
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}

	mc, err := reg.GetGame("minecraft")
	if err != nil {
		t.Fatalf("GetGame(minecraft) error = %v", err)
	}
	if !containsString(mc.PreBackupHooks, "rcon-cli save-all flush") {
		t.Fatalf("expected minecraft pre_backup_hooks to contain 'rcon-cli save-all flush', got %v", mc.PreBackupHooks)
	}

	pinned := "itzg/minecraft-server@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	rendered, err := reg.RenderCompose("minecraft", core.ComposeRenderParams{
		Instance: core.Instance{
			Slug:        "mc-pin",
			DataDir:     "/srv/realmkeep/games/mc-pin/data",
			Image:       "itzg/minecraft-server:latest",
			ImageDigest: pinned,
		},
		Config: map[string]string{"EULA": "true"},
	})
	if err != nil {
		t.Fatalf("RenderCompose(pinned) error = %v", err)
	}
	var doc composeDoc
	if err := yaml.Unmarshal(rendered, &doc); err != nil {
		t.Fatalf("unmarshal compose: %v", err)
	}
	svc := doc.Services["mc-pin"]
	if svc.Image != pinned {
		t.Fatalf("rendered image = %q, want pinned digest %q", svc.Image, pinned)
	}
	if svc.Environment["EULA"] != "TRUE" {
		t.Fatalf("normalized EULA = %q, want TRUE", svc.Environment["EULA"])
	}

	// Local bare sha256:... image IDs must NOT replace the configured image tag.
	renderedBare, err := reg.RenderCompose("minecraft", core.ComposeRenderParams{
		Instance: core.Instance{
			Slug:        "mc-bare",
			DataDir:     "/srv/realmkeep/games/mc-bare/data",
			Image:       "itzg/minecraft-server:latest",
			ImageDigest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
		Config: map[string]string{"EULA": "TRUE"},
	})
	if err != nil {
		t.Fatalf("RenderCompose(bare digest) error = %v", err)
	}
	var docBare composeDoc
	if err := yaml.Unmarshal(renderedBare, &docBare); err != nil {
		t.Fatalf("unmarshal bare compose: %v", err)
	}
	if docBare.Services["mc-bare"].Image != "itzg/minecraft-server:latest" {
		t.Fatalf("bare sha256 should not override image; got %q", docBare.Services["mc-bare"].Image)
	}
}

func TestCustomAdapterAndMinecraftAutoMemory(t *testing.T) {
	reg, err := NewRegistry()
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}

	// Custom adapter requires IMAGE.
	if err := reg.ValidateConfig("custom", map[string]string{}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for custom missing IMAGE, got %v", err)
	}
	if err := reg.ValidateConfig("custom", map[string]string{"IMAGE": "cm2network/valheim:latest"}); err != nil {
		t.Fatalf("expected valid custom config, got %v", err)
	}

	renderedCustom, err := reg.RenderCompose("custom", core.ComposeRenderParams{
		Instance: core.Instance{
			Slug:             "valheim-1",
			Image:            "cm2network/valheim:latest",
			DataDir:          "/srv/realmkeep/games/valheim-1/data",
			RAMReservationMB: 2048,
			RAMLimitMB:       4096,
			CPULimit:         2.0,
		},
		Ports: []core.PortAllocation{
			{Purpose: "custom-2456-udp", Protocol: "udp", HostPort: 2456, ContainerPort: 2456, BindAddr: "0.0.0.0"},
			{Purpose: "internal-9000-tcp", Protocol: "tcp", HostPort: 9000, ContainerPort: 9000, BindAddr: "127.0.0.1"},
		},
		Config: map[string]string{
			"IMAGE":     "cm2network/valheim:latest",
			"DATA_PATH": "/config",
			"COMMAND":   "./start_server.sh",
		},
		Env: map[string]string{
			"SERVER_NAME": "Valheim Realm",
		},
		PUID: 1000,
		PGID: 1000,
	})
	if err != nil {
		t.Fatalf("RenderCompose(custom) error = %v", err)
	}
	var customDoc composeDoc
	if err := yaml.Unmarshal(renderedCustom, &customDoc); err != nil {
		t.Fatalf("unmarshal custom compose: %v\n%s", err, string(renderedCustom))
	}
	csvc := customDoc.Services["valheim-1"]
	if csvc.Image != "cm2network/valheim:latest" {
		t.Errorf("custom image = %q, want cm2network/valheim:latest", csvc.Image)
	}
	if csvc.Restart != "no" {
		t.Errorf("custom restart = %q, want \"no\"", csvc.Restart)
	}
	if csvc.Command != "./start_server.sh" {
		t.Errorf("custom command = %q, want ./start_server.sh", csvc.Command)
	}
	if !containsString(csvc.Volumes, "/srv/realmkeep/games/valheim-1/data:/config") {
		t.Errorf("custom volumes = %v, want /srv/realmkeep/games/valheim-1/data:/config", csvc.Volumes)
	}
	if !containsString(csvc.Ports, "0.0.0.0:2456:2456/udp") || !containsString(csvc.Ports, "127.0.0.1:9000:9000/tcp") {
		t.Errorf("custom ports = %v", csvc.Ports)
	}
	if _, leaked := csvc.Environment["IMAGE"]; leaked {
		t.Errorf("custom IMAGE config leaked into container environment")
	}
	if _, leaked := csvc.Environment["PORTS"]; leaked {
		t.Errorf("custom PORTS config leaked into container environment")
	}
	if csvc.Environment["SERVER_NAME"] != "Valheim Realm" {
		t.Errorf("custom env SERVER_NAME = %q, want Valheim Realm", csvc.Environment["SERVER_NAME"])
	}

	// Minecraft MEMORY: auto derivation cases.
	memCases := []struct {
		ramLimitMB int64
		wantMem    string
	}{
		{4096, "3G"},
		{3584, "2560M"},
		{2048, "1G"},
		{1536, "1G"},
		{1024, "512M"},
		{512, "512M"},
	}
	for _, tc := range memCases {
		renderedMC, err := reg.RenderCompose("minecraft", core.ComposeRenderParams{
			Instance: core.Instance{
				Slug:             "mc-auto",
				DataDir:          "/srv/realmkeep/games/mc-auto/data",
				RAMReservationMB: tc.ramLimitMB,
				RAMLimitMB:       tc.ramLimitMB,
				CPULimit:         2.0,
			},
			Config: map[string]string{"EULA": "TRUE", "MEMORY": "auto"},
		})
		if err != nil {
			t.Fatalf("RenderCompose(mc %dMB) error = %v", tc.ramLimitMB, err)
		}
		var mcDoc composeDoc
		if err := yaml.Unmarshal(renderedMC, &mcDoc); err != nil {
			t.Fatalf("unmarshal mc compose: %v", err)
		}
		if got := mcDoc.Services["mc-auto"].Environment["MEMORY"]; got != tc.wantMem {
			t.Errorf("RAMLimitMB=%d: MEMORY=%q, want %q", tc.ramLimitMB, got, tc.wantMem)
		}
	}
}
