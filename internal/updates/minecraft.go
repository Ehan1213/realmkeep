package updates

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

const (
	defaultMojangURL      = "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json"
	defaultPaperURL       = "https://api.papermc.io/v2/projects/paper"
	defaultFabricURL      = "https://meta.fabricmc.net/v2/versions/game"
	defaultUpdatesTimeout = 10 * time.Second
)

// MinecraftChecker checks Mojang, PaperMC, or Fabric metadata APIs for newer
// Minecraft Java server releases.
type MinecraftChecker struct {
	MojangURL  string
	PaperURL   string
	FabricURL  string
	HTTPClient *http.Client
}

var _ core.UpdateChecker = (*MinecraftChecker)(nil)

func (c *MinecraftChecker) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: defaultUpdatesTimeout}
}

func (c *MinecraftChecker) mojangURL() string {
	if c != nil && strings.TrimSpace(c.MojangURL) != "" {
		return strings.TrimSpace(c.MojangURL)
	}
	return defaultMojangURL
}

func (c *MinecraftChecker) paperURL() string {
	if c != nil && strings.TrimSpace(c.PaperURL) != "" {
		return strings.TrimSpace(c.PaperURL)
	}
	return defaultPaperURL
}

func (c *MinecraftChecker) fabricURL() string {
	if c != nil && strings.TrimSpace(c.FabricURL) != "" {
		return strings.TrimSpace(c.FabricURL)
	}
	return defaultFabricURL
}

// CheckUpdate checks the upstream release feed corresponding to target.Channel
// ("VANILLA", "PAPER", or "FABRIC") against target.CurrentVersion.
func (c *MinecraftChecker) CheckUpdate(ctx context.Context, target core.UpdateTarget) (*core.UpdateStatus, error) {
	channel := strings.ToUpper(strings.TrimSpace(target.Channel))
	var (
		latest     string
		releaseURL string
		err        error
	)

	switch channel {
	case "", "VANILLA":
		latest, releaseURL, err = c.latestMojang(ctx)
	case "PAPER":
		latest, releaseURL, err = c.latestPaper(ctx)
	case "FABRIC":
		latest, releaseURL, err = c.latestFabric(ctx)
		if err != nil || latest == "" {
			// Graceful fallback to Mojang vanilla manifest if Fabric meta is unavailable.
			if mLatest, mURL, mErr := c.latestMojang(ctx); mErr == nil && mLatest != "" {
				latest, releaseURL, err = mLatest, mURL, nil
			}
		}
	default:
		return nil, fmt.Errorf("%w: unsupported minecraft channel %q", core.ErrInvalidInput, target.Channel)
	}
	if err != nil {
		return nil, err
	}

	current := strings.TrimSpace(target.CurrentVersion)
	updateAvailable := latest != "" && current != "" && !strings.EqualFold(current, "LATEST") && latest != current

	return &core.UpdateStatus{
		CurrentVersion:  current,
		LatestVersion:   latest,
		UpdateAvailable: updateAvailable,
		ReleaseURL:      releaseURL,
		CheckedAt:       time.Now().UTC(),
	}, nil
}

func (c *MinecraftChecker) latestMojang(ctx context.Context) (string, string, error) {
	u := c.mojangURL()
	body, err := fetchJSONBody(ctx, c.httpClient(), u)
	if err != nil {
		return "", "", fmt.Errorf("mojang manifest: %w", err)
	}
	var manifest struct {
		Latest struct {
			Release  string `json:"release"`
			Snapshot string `json:"snapshot"`
		} `json:"latest"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return "", "", fmt.Errorf("decode mojang manifest: %w", err)
	}
	if strings.TrimSpace(manifest.Latest.Release) == "" {
		return "", "", fmt.Errorf("mojang manifest missing latest.release")
	}
	return strings.TrimSpace(manifest.Latest.Release), u, nil
}

func (c *MinecraftChecker) latestPaper(ctx context.Context) (string, string, error) {
	u := c.paperURL()
	body, err := fetchJSONBody(ctx, c.httpClient(), u)
	if err != nil {
		return "", "", fmt.Errorf("papermc project: %w", err)
	}
	var project struct {
		Versions []string `json:"versions"`
	}
	if err := json.Unmarshal(body, &project); err != nil {
		return "", "", fmt.Errorf("decode papermc project: %w", err)
	}
	if len(project.Versions) == 0 {
		return "", "", fmt.Errorf("papermc project contains no versions")
	}
	latest := strings.TrimSpace(project.Versions[len(project.Versions)-1])
	if latest == "" {
		return "", "", fmt.Errorf("papermc latest version is empty")
	}
	return latest, u, nil
}

func (c *MinecraftChecker) latestFabric(ctx context.Context) (string, string, error) {
	u := c.fabricURL()
	body, err := fetchJSONBody(ctx, c.httpClient(), u)
	if err != nil {
		return "", "", fmt.Errorf("fabric game versions: %w", err)
	}
	var versions []struct {
		Version string `json:"version"`
		Stable  bool   `json:"stable"`
	}
	if err := json.Unmarshal(body, &versions); err != nil {
		return "", "", fmt.Errorf("decode fabric game versions: %w", err)
	}
	for _, v := range versions {
		if v.Stable && strings.TrimSpace(v.Version) != "" {
			return strings.TrimSpace(v.Version), u, nil
		}
	}
	for _, v := range versions {
		if strings.TrimSpace(v.Version) != "" {
			return strings.TrimSpace(v.Version), u, nil
		}
	}
	return "", "", fmt.Errorf("fabric game versions empty")
}

func fetchJSONBody(ctx context.Context, client *http.Client, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}
