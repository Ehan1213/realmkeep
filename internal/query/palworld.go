package query

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

const defaultPalworldHTTPTimeout = 5 * time.Second

// PalworldClient queries Palworld (and the dummy-game simulator) over its
// loopback REST API (/v1/api/players and best-effort /v1/api/info) using Basic Auth.
type PalworldClient struct {
	HTTPClient *http.Client
	Scheme     string
}

var _ core.QueryClient = (*PalworldClient)(nil)

func (c *PalworldClient) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: defaultPalworldHTTPTimeout}
}

func (c *PalworldClient) scheme() string {
	if c != nil && strings.TrimSpace(c.Scheme) != "" {
		return strings.TrimSpace(c.Scheme)
	}
	return "http"
}

// QueryPlayers retrieves online players from Palworld's REST API.
func (c *PalworldClient) QueryPlayers(ctx context.Context, target core.QueryTarget) (*core.PlayerStatus, error) {
	addr := strings.TrimSpace(target.Address)
	if addr == "" {
		addr = "127.0.0.1"
	}
	port := target.Port
	if port <= 0 {
		port = 8212
	}
	username := strings.TrimSpace(target.Meta["username"])
	if username == "" {
		username = "admin"
	}

	baseURL := fmt.Sprintf("%s://%s", c.scheme(), net.JoinHostPort(addr, strconv.Itoa(port)))
	client := c.httpClient()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/api/players", nil)
	if err != nil {
		return nil, fmt.Errorf("palworld players request: %w", err)
	}
	req.SetBasicAuth(username, target.Password)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("palworld players GET: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("palworld players HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var playersResp struct {
		Players []struct {
			Name     string  `json:"name"`
			PlayerID string  `json:"playerId"`
			UserID   string  `json:"userId"`
			Ping     float64 `json:"ping"`
		} `json:"players"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&playersResp); err != nil {
		return nil, fmt.Errorf("palworld decode players: %w", err)
	}

	players := make([]core.PlayerInfo, 0, len(playersResp.Players))
	for _, p := range playersResp.Players {
		id := p.PlayerID
		if id == "" {
			id = p.UserID
		}
		players = append(players, core.PlayerInfo{
			Name:   p.Name,
			ID:     id,
			PingMs: int(math.Round(p.Ping)),
		})
	}

	status := &core.PlayerStatus{
		Online:      len(players),
		Players:     players,
		Source:      "rest",
		CollectedAt: time.Now().UTC(),
	}

	// Best-effort /v1/api/info for server name, version, and max players if exposed.
	if infoReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/api/info", nil); err == nil {
		infoReq.SetBasicAuth(username, target.Password)
		if infoResp, err := client.Do(infoReq); err == nil {
			defer infoResp.Body.Close()
			if infoResp.StatusCode == http.StatusOK {
				var info struct {
					Version    string `json:"version"`
					ServerName string `json:"servername"`
					MaxPlayers int    `json:"maxplayers"`
				}
				if err := json.NewDecoder(io.LimitReader(infoResp.Body, 256<<10)).Decode(&info); err == nil {
					status.Version = info.Version
					status.ServerName = info.ServerName
					if info.MaxPlayers > 0 {
						status.Max = info.MaxPlayers
					}
				}
			}
		}
	}

	// Best-effort /v1/api/metrics for maxplayernum when /v1/api/info did not report max players.
	if status.Max == 0 {
		if metricsReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/api/metrics", nil); err == nil {
			metricsReq.SetBasicAuth(username, target.Password)
			if metricsResp, err := client.Do(metricsReq); err == nil {
				defer metricsResp.Body.Close()
				if metricsResp.StatusCode == http.StatusOK {
					var metrics struct {
						MaxPlayerNum float64 `json:"maxplayernum"`
					}
					if err := json.NewDecoder(io.LimitReader(metricsResp.Body, 256<<10)).Decode(&metrics); err == nil {
						if m := int(math.Round(metrics.MaxPlayerNum)); m > 0 {
							status.Max = m
						}
					}
				}
			}
		}
	}

	// Fall back to target metadata max_players if neither info nor metrics reported it.
	if status.Max == 0 {
		if maxStr := strings.TrimSpace(target.Meta["max_players"]); maxStr != "" {
			if m, err := strconv.Atoi(maxStr); err == nil && m >= 0 {
				status.Max = m
			}
		}
	}

	return status, nil
}
