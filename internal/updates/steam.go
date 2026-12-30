package updates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

const defaultSteamCMDURL = "https://api.steamcmd.net/v1/info"

// SteamACFChecker compares local SteamCMD appmanifest_<appid>.acf buildid values
// against the SteamCMD public info API.
type SteamACFChecker struct {
	SteamCMDURL string
	HTTPClient  *http.Client
}

var _ core.UpdateChecker = (*SteamACFChecker)(nil)

func (c *SteamACFChecker) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: defaultUpdatesTimeout}
}

func (c *SteamACFChecker) steamCMDURL() string {
	if c != nil && strings.TrimSpace(c.SteamCMDURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.SteamCMDURL), "/")
	}
	return defaultSteamCMDURL
}

// CheckUpdate reads the local ACF manifest (falling back to target.CurrentVersion
// if the manifest file is absent) and compares against SteamCMD branch buildid.
func (c *SteamACFChecker) CheckUpdate(ctx context.Context, target core.UpdateTarget) (*core.UpdateStatus, error) {
	appID := strings.TrimSpace(target.SteamAppID)
	if appID == "" {
		return nil, fmt.Errorf("%w: steam_app_id is required", core.ErrInvalidInput)
	}

	var current string
	if strings.TrimSpace(target.DataDir) != "" {
		manifestPath := filepath.Join(target.DataDir, "steamapps", fmt.Sprintf("appmanifest_%s.acf", appID))
		raw, err := os.ReadFile(manifestPath)
		if err == nil {
			buildID, parseErr := ParseACFBuildID(string(raw))
			if parseErr != nil {
				return nil, fmt.Errorf("parse %s: %w", manifestPath, parseErr)
			}
			current = buildID
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read %s: %w", manifestPath, err)
		}
	}
	if current == "" {
		current = strings.TrimSpace(target.CurrentVersion)
	}

	branch := strings.TrimSpace(target.Channel)
	if branch == "" {
		branch = "public"
	}

	reqURL := c.steamCMDURL() + "/" + appID
	body, err := fetchJSONBody(ctx, c.httpClient(), reqURL)
	if err != nil {
		return nil, fmt.Errorf("steamcmd fetch: %w", err)
	}

	var payload struct {
		Data map[string]struct {
			Depots struct {
				Branches map[string]struct {
					BuildID json.RawMessage `json:"buildid"`
				} `json:"branches"`
			} `json:"depots"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode steamcmd response: %w", err)
	}

	appData, ok := payload.Data[appID]
	if !ok {
		return nil, fmt.Errorf("steamcmd response missing app %s", appID)
	}
	branchData, ok := appData.Depots.Branches[branch]
	if !ok {
		return nil, fmt.Errorf("steamcmd response missing branch %q for app %s", branch, appID)
	}
	latest := parseJSONScalarString(branchData.BuildID)
	if latest == "" {
		return nil, fmt.Errorf("steamcmd response missing buildid for app %s branch %q", appID, branch)
	}

	updateAvailable := latest != "" && current != "" && latest != current

	return &core.UpdateStatus{
		CurrentVersion:  current,
		LatestVersion:   latest,
		UpdateAvailable: updateAvailable,
		ReleaseURL:      reqURL,
		CheckedAt:       time.Now().UTC(),
	}, nil
}

func parseJSONScalarString(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		return strings.TrimSpace(n.String())
	}
	return ""
}

// ParseACFBuildID parses a Valve VDF/ACF manifest document and extracts the
// top-level AppState "buildid" value.
func ParseACFBuildID(content string) (string, error) {
	tokens, err := tokenizeVDF(content)
	if err != nil {
		return "", err
	}

	depth := 0
	var lastKey string
	expectValue := false

	for _, tok := range tokens {
		switch tok.kind {
		case vdfOpenBrace:
			depth++
			expectValue = false
			lastKey = ""
		case vdfCloseBrace:
			if depth > 0 {
				depth--
			}
			expectValue = false
			lastKey = ""
		case vdfString:
			if !expectValue {
				lastKey = tok.val
				expectValue = true
				continue
			}
			// Key-value pair at AppState depth (1) or flat depth (0).
			if depth <= 1 && strings.EqualFold(lastKey, "buildid") {
				return strings.TrimSpace(tok.val), nil
			}
			expectValue = false
			lastKey = ""
		}
	}
	return "", errors.New("buildid not found in ACF manifest")
}

type vdfTokenKind int

const (
	vdfString vdfTokenKind = iota
	vdfOpenBrace
	vdfCloseBrace
)

type vdfToken struct {
	kind vdfTokenKind
	val  string
}

func tokenizeVDF(input string) ([]vdfToken, error) {
	var tokens []vdfToken
	n := len(input)
	for i := 0; i < n; {
		c := input[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '/' && i+1 < n && input[i+1] == '/' {
			for i < n && input[i] != '\n' {
				i++
			}
			continue
		}
		switch c {
		case '{':
			tokens = append(tokens, vdfToken{kind: vdfOpenBrace})
			i++
		case '}':
			tokens = append(tokens, vdfToken{kind: vdfCloseBrace})
			i++
		case '"':
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				ch := input[i]
				if ch == '\\' && i+1 < n {
					i++
					switch input[i] {
					case 'n':
						sb.WriteByte('\n')
					case 't':
						sb.WriteByte('\t')
					default:
						sb.WriteByte(input[i])
					}
					i++
					continue
				}
				if ch == '"' {
					closed = true
					i++
					break
				}
				sb.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, errors.New("unterminated quoted string in VDF/ACF")
			}
			tokens = append(tokens, vdfToken{kind: vdfString, val: sb.String()})
		default:
			start := i
			for i < n && input[i] != ' ' && input[i] != '\t' && input[i] != '\r' && input[i] != '\n' && input[i] != '{' && input[i] != '}' && input[i] != '"' {
				i++
			}
			tokens = append(tokens, vdfToken{kind: vdfString, val: input[start:i]})
		}
	}
	return tokens, nil
}
