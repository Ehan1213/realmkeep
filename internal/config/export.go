package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"filippo.io/age"
	"filippo.io/age/armor"
	"github.com/Ehan1213/realmkeep/internal/core"
	"gopkg.in/yaml.v3"
)

// RedactedPlaceholder replaces secret values in redacted configuration exports.
const RedactedPlaceholder = "<REDACTED>"

// ExportOptions controls secret redaction and optional passphrase encryption for ExportYAML.
type ExportOptions struct {
	IncludeSecrets bool
	Passphrase     string
}

// ImportResult summarizes the host, settings, and instances applied by ImportYAML.
type ImportResult struct {
	HostID            string
	SettingsRestored  int
	InstancesDeployed []string
	InstancesSkipped  []string
}

// ExportYAML exports the host, settings, and instance specifications as declarative YAML,
// optionally redacting secrets and/or encrypting with an age passphrase.
func ExportYAML(ctx context.Context, st core.Store, hostID string, opts ExportOptions) ([]byte, error) {
	if st == nil {
		return nil, fmt.Errorf("%w: store is required", core.ErrInvalidInput)
	}

	host, err := resolveExportHost(ctx, st, hostID)
	if err != nil {
		return nil, err
	}

	settings, err := st.ListSettings(ctx)
	if err != nil {
		return nil, err
	}

	instances, err := st.ListInstances(ctx, host.ID)
	if err != nil {
		return nil, err
	}

	schema := ExportSchema{
		SchemaVersion: 1,
		Host:          hostToMap(host),
		Settings:      make(map[string]string, len(settings)),
		Instances:     make([]map[string]any, 0, len(instances)),
	}

	for _, s := range settings {
		val := s.Value
		if !opts.IncludeSecrets {
			switch {
			case s.Key == "discord.config_json":
				val = redactDiscordConfigJSON(s.Value)
			case isSecretSettingKey(s.Key) || s.Encrypted:
				val = RedactedPlaceholder
			}
		}
		schema.Settings[s.Key] = val
	}

	for _, inst := range instances {
		cfg := parseJSONStringMap(inst.ConfigJSON)
		env := parseJSONStringMap(inst.EnvJSON)
		if !opts.IncludeSecrets {
			redactConfigMap(cfg)
			redactConfigMap(env)
		}

		ports, err := st.ListInstancePorts(ctx, inst.ID)
		if err != nil {
			return nil, err
		}

		portEntries := make([]map[string]any, 0, len(ports))
		for _, p := range ports {
			portEntries = append(portEntries, map[string]any{
				"purpose":          p.Purpose,
				"protocol":         p.Protocol,
				"host_port":        p.HostPort,
				"container_port":   p.ContainerPort,
				"bind_addr":        p.BindAddr,
				"exact_port_match": p.ExactPortMatch,
			})
		}

		instMap := map[string]any{
			"slug":               inst.Slug,
			"game_id":            inst.GameID,
			"display_name":       inst.DisplayName,
			"auto_start":         inst.AutoStart,
			"ram_reservation_mb": inst.RAMReservationMB,
			"ram_limit_mb":       inst.RAMLimitMB,
			"cpu_limit":          inst.CPULimit,
			"idle_timeout_min":   inst.IdleTimeoutMin,
			"config":             cfg,
			"env":                env,
			"ports":              portEntries,
		}
		schema.Instances = append(schema.Instances, instMap)
	}

	plainYAML, err := yaml.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("marshal export yaml: %w", err)
	}

	if opts.Passphrase == "" {
		return plainYAML, nil
	}

	recipient, err := age.NewScryptRecipient(opts.Passphrase)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid passphrase: %v", core.ErrInvalidInput, err)
	}

	var buf bytes.Buffer
	armoredWriter := armor.NewWriter(&buf)
	ageWriter, err := age.Encrypt(armoredWriter, recipient)
	if err != nil {
		return nil, fmt.Errorf("encrypt export yaml: %w", err)
	}
	if _, err := ageWriter.Write(plainYAML); err != nil {
		_ = ageWriter.Close()
		_ = armoredWriter.Close()
		return nil, fmt.Errorf("write encrypted export yaml: %w", err)
	}
	if err := ageWriter.Close(); err != nil {
		_ = armoredWriter.Close()
		return nil, fmt.Errorf("finalize encrypted export yaml: %w", err)
	}
	if err := armoredWriter.Close(); err != nil {
		return nil, fmt.Errorf("finalize armored export yaml: %w", err)
	}

	return buf.Bytes(), nil
}

// ImportYAML parses an unencrypted or age-armored realmkeep YAML export and
// reconstructs the host, non-redacted settings, and instances through core.Service.
func ImportYAML(ctx context.Context, svc *core.Service, actor core.Actor, raw []byte, passphrase string) (*ImportResult, error) {
	if svc == nil {
		return nil, fmt.Errorf("%w: service is required", core.ErrInvalidInput)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%w: yaml input is empty", core.ErrInvalidInput)
	}

	plain := raw
	if bytes.Contains(raw, []byte(armor.Header)) {
		if passphrase == "" {
			return nil, fmt.Errorf("%w: passphrase is required to decrypt age-encrypted configuration", core.ErrInvalidInput)
		}
		identity, err := age.NewScryptIdentity(passphrase)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid passphrase: %v", core.ErrInvalidInput, err)
		}
		decReader, err := age.Decrypt(armor.NewReader(bytes.NewReader(raw)), identity)
		if err != nil {
			return nil, fmt.Errorf("decrypt age configuration: %w", err)
		}
		plain, err = io.ReadAll(decReader)
		if err != nil {
			return nil, fmt.Errorf("read decrypted configuration: %w", err)
		}
	}

	var schema ExportSchema
	if err := yaml.Unmarshal(plain, &schema); err != nil {
		return nil, fmt.Errorf("%w: parse yaml: %v", core.ErrInvalidInput, err)
	}
	if schema.SchemaVersion != 1 {
		return nil, fmt.Errorf("%w: unsupported schema_version %d (expected 1)", core.ErrInvalidInput, schema.SchemaVersion)
	}

	host, err := mapToHost(schema.Host)
	if err != nil {
		return nil, err
	}
	if err := svc.RegisterHost(ctx, actor, host); err != nil {
		return nil, err
	}

	result := &ImportResult{
		HostID: host.ID,
	}

	if len(schema.Settings) > 0 {
		keys := make([]string, 0, len(schema.Settings))
		for k := range schema.Settings {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, k := range keys {
			v := schema.Settings[k]
			if v == RedactedPlaceholder {
				continue
			}
			if k == "discord.config_json" {
				v = restoreDiscordConfigJSON(ctx, svc, v)
			}
			if err := svc.SetSetting(ctx, actor, core.Setting{
				Key:       k,
				Value:     v,
				Encrypted: isEncryptedSetting(k),
			}); err != nil {
				return nil, err
			}
			result.SettingsRestored++
		}
	}

	for _, instMap := range schema.Instances {
		slug := stringVal(instMap["slug"])
		gameID := stringVal(instMap["game_id"])
		if strings.TrimSpace(slug) == "" || strings.TrimSpace(gameID) == "" {
			return nil, fmt.Errorf("%w: instance slug and game_id are required", core.ErrInvalidInput)
		}

		if _, err := svc.Store().GetInstanceBySlug(ctx, host.ID, slug); err == nil {
			result.InstancesSkipped = append(result.InstancesSkipped, slug)
			continue
		} else if !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}

		cfg := extractStringMap(instMap["config"])
		env := extractStringMap(instMap["env"])
		stripRedactedKeys(cfg)
		stripRedactedKeys(env)

		req := core.DeployInstanceRequest{
			HostID:           host.ID,
			Slug:             slug,
			GameID:           gameID,
			DisplayName:      stringVal(instMap["display_name"]),
			AutoStart:        boolVal(instMap["auto_start"]),
			RAMReservationMB: int64Val(instMap["ram_reservation_mb"]),
			RAMLimitMB:       int64Val(instMap["ram_limit_mb"]),
			CPULimit:         float64Val(instMap["cpu_limit"]),
			IdleTimeoutMin:   int(int64Val(instMap["idle_timeout_min"])),
			Config:           cfg,
			Env:              env,
			PortOverrides:    extractPortOverrides(instMap["ports"]),
			StartAfterDeploy: false,
		}
		if _, _, err := svc.DeployInstance(ctx, actor, req); err != nil {
			return nil, err
		}
		result.InstancesDeployed = append(result.InstancesDeployed, slug)
	}

	return result, nil
}

func resolveExportHost(ctx context.Context, st core.Store, hostID string) (*core.Host, error) {
	if strings.TrimSpace(hostID) == "" {
		hosts, err := st.ListHosts(ctx)
		if err != nil {
			return nil, err
		}
		if len(hosts) == 0 {
			return nil, fmt.Errorf("%w: no hosts found", core.ErrNotFound)
		}
		h := hosts[0]
		return &h, nil
	}
	return st.GetHost(ctx, hostID)
}

func hostToMap(h *core.Host) map[string]any {
	m := map[string]any{
		"id":            h.ID,
		"name":          h.Name,
		"hostname":      h.Hostname,
		"os_version":    h.OSVersion,
		"cpu_model":     h.CPUModel,
		"cpu_cores":     h.CPUCores,
		"ram_total_mb":  h.RAMTotalMB,
		"swap_total_mb": h.SwapTotalMB,
		"data_path":     h.DataPath,
		"backup_path":   h.BackupPath,
		"is_local":      h.IsLocal,
	}
	if h.ProfileJSON != "" && h.ProfileJSON != "{}" {
		m["profile_json"] = h.ProfileJSON
	}
	return m
}

func mapToHost(m map[string]any) (*core.Host, error) {
	if len(m) == 0 {
		return nil, fmt.Errorf("%w: host section is required", core.ErrInvalidInput)
	}
	id := strings.TrimSpace(stringVal(m["id"]))
	name := strings.TrimSpace(stringVal(m["name"]))
	hostname := strings.TrimSpace(stringVal(m["hostname"]))
	if name == "" {
		if hostname != "" {
			name = hostname
		} else {
			name = id
		}
	}
	if id == "" || name == "" {
		return nil, fmt.Errorf("%w: host id and name are required", core.ErrInvalidInput)
	}

	isLocal := true
	if _, exists := m["is_local"]; exists {
		isLocal = boolVal(m["is_local"])
	}

	return &core.Host{
		ID:          id,
		Name:        name,
		Hostname:    hostname,
		OSVersion:   stringVal(m["os_version"]),
		CPUModel:    stringVal(m["cpu_model"]),
		CPUCores:    int(int64Val(m["cpu_cores"])),
		RAMTotalMB:  int64Val(m["ram_total_mb"]),
		SwapTotalMB: int64Val(m["swap_total_mb"]),
		DataPath:    stringVal(m["data_path"]),
		BackupPath:  stringVal(m["backup_path"]),
		IsLocal:     isLocal,
		ProfileJSON: stringVal(m["profile_json"]),
	}, nil
}

func isSecretSettingKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if strings.HasPrefix(lower, "auth.") || lower == "discord.token" {
		return true
	}
	return strings.Contains(lower, "password") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "token")
}

func isEncryptedSetting(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	return lower == "auth.session_secret" || lower == "discord.token"
}

func isSecretConfigKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" {
		return false
	}
	switch lower {
	case "password", "secret", "token", "rcon_password", "admin_password", "server_password":
		return true
	}
	return strings.Contains(lower, "password") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "token")
}

func redactDiscordConfigJSON(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return RedactedPlaceholder
	}
	for k := range obj {
		if strings.EqualFold(k, "token") {
			obj[k] = RedactedPlaceholder
		}
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return RedactedPlaceholder
	}
	return string(encoded)
}

func restoreDiscordConfigJSON(ctx context.Context, svc *core.Service, raw string) string {
	var imported map[string]any
	if err := json.Unmarshal([]byte(raw), &imported); err != nil {
		return raw
	}

	tokenKey := ""
	tokenVal := ""
	for k, v := range imported {
		if strings.EqualFold(k, "token") {
			tokenKey = k
			if s, ok := v.(string); ok {
				tokenVal = s
			}
			break
		}
	}
	if tokenKey == "" || tokenVal != RedactedPlaceholder {
		return raw
	}

	preserved := ""
	if existing, err := svc.GetSetting(ctx, "discord.config_json"); err == nil && existing != nil {
		var cur map[string]any
		if json.Unmarshal([]byte(existing.Value), &cur) == nil {
			for k, v := range cur {
				if strings.EqualFold(k, "token") {
					if s, ok := v.(string); ok && s != "" && s != RedactedPlaceholder {
						preserved = s
					}
					break
				}
			}
		}
	}

	imported[tokenKey] = preserved
	encoded, err := json.Marshal(imported)
	if err != nil {
		return raw
	}
	return string(encoded)
}

func parseJSONStringMap(raw string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func redactConfigMap(m map[string]string) {
	for k := range m {
		if isSecretConfigKey(k) {
			m[k] = RedactedPlaceholder
		}
	}
}

func stripRedactedKeys(m map[string]string) {
	for k, v := range m {
		if v == RedactedPlaceholder {
			delete(m, k)
		}
	}
}

func extractStringMap(v any) map[string]string {
	out := make(map[string]string)
	switch typed := v.(type) {
	case map[string]string:
		for k, val := range typed {
			out[k] = val
		}
	case map[string]any:
		for k, val := range typed {
			out[k] = stringVal(val)
		}
	case map[any]any:
		for k, val := range typed {
			out[stringVal(k)] = stringVal(val)
		}
	}
	return out
}

func extractPortOverrides(v any) map[string]int {
	items, ok := v.([]any)
	if !ok {
		if typed, ok2 := v.([]map[string]any); ok2 {
			out := make(map[string]int, len(typed))
			for _, item := range typed {
				purpose := stringVal(item["purpose"])
				hostPort := int(int64Val(item["host_port"]))
				if purpose != "" && hostPort > 0 {
					out[purpose] = hostPort
				}
			}
			return out
		}
		return nil
	}
	out := make(map[string]int, len(items))
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		purpose := stringVal(item["purpose"])
		hostPort := int(int64Val(item["host_port"]))
		if purpose != "" && hostPort > 0 {
			out[purpose] = hostPort
		}
	}
	return out
}

func stringVal(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	default:
		return fmt.Sprintf("%v", t)
	}
}

func boolVal(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		b, _ := strconv.ParseBool(strings.TrimSpace(t))
		return b
	case int:
		return t != 0
	case int64:
		return t != 0
	default:
		return false
	}
}

func int64Val(v any) int64 {
	switch t := v.(type) {
	case int:
		return int64(t)
	case int64:
		return t
	case uint64:
		return int64(t)
	case float64:
		return int64(t)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n
	default:
		return 0
	}
}

func float64Val(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case float32:
		return float64(t)
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f
	default:
		return 0
	}
}
