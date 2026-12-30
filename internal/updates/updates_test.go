package updates

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Ehan1213/realmkeep/internal/core"
)

func TestMinecraftChecker_MojangPaperFabric(t *testing.T) {
	var failFabric bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/mojang":
			_, _ = w.Write([]byte(`{"latest":{"release":"1.21.4","snapshot":"25w02a"}}`))
		case "/paper":
			_, _ = w.Write([]byte(`{"project_id":"paper","versions":["1.20.4","1.21.1","1.21.4"]}`))
		case "/fabric":
			if failFabric {
				http.Error(w, "upstream down", http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(`[{"version":"1.21.5-rc1","stable":false},{"version":"1.21.4","stable":true}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mc := &MinecraftChecker{
		MojangURL:  srv.URL + "/mojang",
		PaperURL:   srv.URL + "/paper",
		FabricURL:  srv.URL + "/fabric",
		HTTPClient: srv.Client(),
	}
	ctx := context.Background()

	// VANILLA outdated -> update available.
	st, err := mc.CheckUpdate(ctx, core.UpdateTarget{
		GameID:         "minecraft",
		Channel:        "VANILLA",
		CurrentVersion: "1.20.6",
	})
	if err != nil {
		t.Fatalf("VANILLA CheckUpdate: %v", err)
	}
	if !st.UpdateAvailable || st.LatestVersion != "1.21.4" || st.CurrentVersion != "1.20.6" {
		t.Fatalf("unexpected VANILLA status: %+v", st)
	}

	// PAPER up-to-date -> no update.
	st, err = mc.CheckUpdate(ctx, core.UpdateTarget{
		GameID:         "minecraft",
		Channel:        "PAPER",
		CurrentVersion: "1.21.4",
	})
	if err != nil {
		t.Fatalf("PAPER CheckUpdate: %v", err)
	}
	if st.UpdateAvailable || st.LatestVersion != "1.21.4" {
		t.Fatalf("expected up-to-date PAPER status, got %+v", st)
	}

	// PAPER outdated -> update available.
	st, err = mc.CheckUpdate(ctx, core.UpdateTarget{
		GameID:         "minecraft",
		Channel:        "PAPER",
		CurrentVersion: "1.21.1",
	})
	if err != nil {
		t.Fatalf("PAPER outdated CheckUpdate: %v", err)
	}
	if !st.UpdateAvailable || st.LatestVersion != "1.21.4" {
		t.Fatalf("expected PAPER update available, got %+v", st)
	}

	// FABRIC picks latest stable.
	st, err = mc.CheckUpdate(ctx, core.UpdateTarget{
		GameID:         "minecraft",
		Channel:        "FABRIC",
		CurrentVersion: "1.21.1",
	})
	if err != nil {
		t.Fatalf("FABRIC CheckUpdate: %v", err)
	}
	if !st.UpdateAvailable || st.LatestVersion != "1.21.4" {
		t.Fatalf("expected FABRIC stable 1.21.4 update, got %+v", st)
	}

	// FABRIC falls back gracefully to Mojang when Fabric API errors.
	failFabric = true
	st, err = mc.CheckUpdate(ctx, core.UpdateTarget{
		GameID:         "minecraft",
		Channel:        "FABRIC",
		CurrentVersion: "1.21.1",
	})
	if err != nil {
		t.Fatalf("FABRIC fallback CheckUpdate: %v", err)
	}
	if !st.UpdateAvailable || st.LatestVersion != "1.21.4" {
		t.Fatalf("expected FABRIC fallback to Mojang 1.21.4, got %+v", st)
	}

	// LATEST floating tag does not falsely trigger update_available.
	st, err = mc.CheckUpdate(ctx, core.UpdateTarget{
		GameID:         "minecraft",
		Channel:        "VANILLA",
		CurrentVersion: "LATEST",
	})
	if err != nil {
		t.Fatalf("LATEST CheckUpdate: %v", err)
	}
	if st.UpdateAvailable {
		t.Fatalf("expected LATEST not to report update_available, got %+v", st)
	}
}

func TestSteamACFChecker_ACFParsingAndSteamCMD(t *testing.T) {
	remoteBuild := "1000001"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/info/2394010" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {
				"2394010": {
					"depots": {
						"branches": {
							"public": { "buildid": "` + remoteBuild + `" },
							"beta":   { "buildid": 2000002 }
						}
					}
				}
			},
			"status": "success"
		}`))
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	steamAppsDir := filepath.Join(dataDir, "steamapps")
	if err := os.MkdirAll(steamAppsDir, 0o755); err != nil {
		t.Fatalf("mkdir steamapps: %v", err)
	}
	acfContent := `// Valve ACF test fixture
"AppState"
{
	"appid"		"2394010"
	"Universe"		"1"
	"name"		"Palworld Dedicated Server"
	"StateFlags"		"4"
	"UserConfig"
	{
		"buildid"		"ignored-nested"
	}
	"buildid"		"1000001"
}
`
	acfPath := filepath.Join(steamAppsDir, "appmanifest_2394010.acf")
	if err := os.WriteFile(acfPath, []byte(acfContent), 0o644); err != nil {
		t.Fatalf("write acf: %v", err)
	}

	checker := &SteamACFChecker{
		SteamCMDURL: srv.URL + "/v1/info",
		HTTPClient:  srv.Client(),
	}
	ctx := context.Background()

	// Equal buildid -> no update.
	st, err := checker.CheckUpdate(ctx, core.UpdateTarget{
		InstanceID: "pal-1",
		GameID:     "palworld",
		DataDir:    dataDir,
		SteamAppID: "2394010",
	})
	if err != nil {
		t.Fatalf("CheckUpdate equal: %v", err)
	}
	if st.UpdateAvailable || st.CurrentVersion != "1000001" || st.LatestVersion != "1000001" {
		t.Fatalf("expected no update at buildid 1000001, got %+v", st)
	}

	// Newer remote buildid -> update available.
	remoteBuild = "1000099"
	st, err = checker.CheckUpdate(ctx, core.UpdateTarget{
		InstanceID: "pal-1",
		GameID:     "palworld",
		DataDir:    dataDir,
		SteamAppID: "2394010",
	})
	if err != nil {
		t.Fatalf("CheckUpdate newer: %v", err)
	}
	if !st.UpdateAvailable || st.CurrentVersion != "1000001" || st.LatestVersion != "1000099" {
		t.Fatalf("expected update 1000001 -> 1000099, got %+v", st)
	}

	// Custom branch with numeric buildid and missing ACF falls back to CurrentVersion.
	st, err = checker.CheckUpdate(ctx, core.UpdateTarget{
		InstanceID:     "pal-2",
		GameID:         "palworld",
		DataDir:        t.TempDir(),
		SteamAppID:     "2394010",
		Channel:        "beta",
		CurrentVersion: "1500000",
	})
	if err != nil {
		t.Fatalf("CheckUpdate fallback beta: %v", err)
	}
	if !st.UpdateAvailable || st.CurrentVersion != "1500000" || st.LatestVersion != "2000002" {
		t.Fatalf("expected beta update 1500000 -> 2000002, got %+v", st)
	}
}

func TestChecker_Routing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/mojang":
			_, _ = w.Write([]byte(`{"latest":{"release":"1.21.4"}}`))
		case "/steam/4019830":
			_, _ = w.Write([]byte(`{"data":{"4019830":{"depots":{"branches":{"public":{"buildid":"9000"}}}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewChecker()
	for _, game := range []string{"minecraft", "palworld", "dragonwilds", "dummy"} {
		if _, ok := c.Adapters[game]; !ok {
			t.Fatalf("expected adapter pre-wired for %q", game)
		}
	}

	c.Adapters["minecraft"] = &MinecraftChecker{MojangURL: srv.URL + "/mojang", HTTPClient: srv.Client()}
	steam := &SteamACFChecker{SteamCMDURL: srv.URL + "/steam", HTTPClient: srv.Client()}
	c.Adapters["dragonwilds"] = steam
	c.Adapters["dummy"] = steam

	stMC, err := c.CheckUpdate(context.Background(), core.UpdateTarget{
		GameID:         "minecraft",
		Channel:        "VANILLA",
		CurrentVersion: "1.21.0",
	})
	if err != nil || !stMC.UpdateAvailable {
		t.Fatalf("minecraft routing failed: st=%+v err=%v", stMC, err)
	}

	stDW, err := c.CheckUpdate(context.Background(), core.UpdateTarget{
		GameID:         "dragonwilds",
		SteamAppID:     "4019830",
		CurrentVersion: "8000",
	})
	if err != nil || !stDW.UpdateAvailable || stDW.LatestVersion != "9000" {
		t.Fatalf("dragonwilds routing failed: st=%+v err=%v", stDW, err)
	}

	_, err = c.CheckUpdate(context.Background(), core.UpdateTarget{GameID: "unknown"})
	if !errors.Is(err, core.ErrNotImplemented) {
		t.Fatalf("expected ErrNotImplemented, got %v", err)
	}
}
