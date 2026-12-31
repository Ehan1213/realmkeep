package mcp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/diagnose"
)

// SQLite setting keys used by the built-in MCP server and skills manager.
const (
	SettingEnabled         = "mcp.enabled"
	SettingMode            = "mcp.mode"
	SettingTokenHash       = "mcp.token_hash"
	SettingSkillsRequested = "mcp.skills_requested"
	SettingSkillsInstalled = "mcp.skills_installed"
	SettingSkillsVersion   = "mcp.skills_version"
)

// MCP access modes.
const (
	ModeReadOnly = "readonly"
	ModeOperator = "operator"
)

// ProtocolVersion is the MCP Streamable HTTP protocol version advertised on initialize.
const ProtocolVersion = "2025-03-26"

const (
	maxRequestBodyBytes = 1 << 20   // 1 MiB
	maxLogReadBytes     = 256 << 10 // 256 KiB
	defaultLogTail      = 100
	maxLogTail          = 500
	tokenPrefix         = "rk_mcp_"
)

// JSON-RPC 2.0 error codes.
const (
	errCodeParseError     = -32700
	errCodeInvalidRequest = -32600
	errCodeMethodNotFound = -32601
	errCodeInvalidParams  = -32602
	errCodeInternalError  = -32603
	errCodeForbidden      = -32003
)

// Actor returns the core.Actor attributed to all MCP operations.
func Actor() core.Actor {
	return core.Actor{
		Type: core.ActorMCP,
		ID:   "mcp",
	}
}

// NormalizeMode canonicalizes an MCP mode string to ModeOperator or ModeReadOnly.
func NormalizeMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), ModeOperator) {
		return ModeOperator
	}
	return ModeReadOnly
}

// HashToken returns the lowercase SHA-256 hex digest of a bearer token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

// GenerateToken generates a new high-entropy bearer token and its SHA-256 hex hash.
func GenerateToken() (plaintext string, hash string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("generate mcp token: %w", err)
	}
	plaintext = tokenPrefix + hex.EncodeToString(raw)
	return plaintext, HashToken(plaintext), nil
}

// VerifyToken checks a presented plaintext bearer token against a stored SHA-256 hex hash
// using constant-time comparison.
func VerifyToken(token, storedHash string) bool {
	token = strings.TrimSpace(token)
	storedHash = strings.ToLower(strings.TrimSpace(storedHash))
	if token == "" || len(storedHash) != sha256.Size*2 {
		return false
	}
	got := HashToken(token)
	return subtle.ConstantTimeCompare([]byte(got), []byte(storedHash)) == 1
}

// RotateToken generates a new bearer token, persists its SHA-256 hash in SQLite via svc,
// and returns the plaintext token once for display to the admin.
func RotateToken(ctx context.Context, svc *core.Service, actor core.Actor) (string, error) {
	if svc == nil {
		return "", fmt.Errorf("%w: service is required", core.ErrInvalidInput)
	}
	plaintext, hash, err := GenerateToken()
	if err != nil {
		return "", err
	}
	if err := svc.SetSetting(ctx, actor, core.Setting{
		Key:       SettingTokenHash,
		Value:     hash,
		Encrypted: true,
	}); err != nil {
		return "", err
	}
	return plaintext, nil
}

// ServerOptions configures optional adapters for the built-in MCP server.
type ServerOptions struct {
	Version    string
	HostID     string
	Catalog    core.CatalogProvider
	Translator core.CrashTranslator
}

// Server implements a Streamable HTTP JSON-RPC 2.0 MCP server as an http.Handler.
type Server struct {
	svc        *core.Service
	version    string
	hostID     string
	catalog    core.CatalogProvider
	translator core.CrashTranslator
	tools      []toolSpec
	toolByName map[string]toolSpec
}

type toolSpec struct {
	Name        string
	Description string
	Operator    bool
	InputSchema map[string]any
	Handler     func(ctx context.Context, rawArgs json.RawMessage) (result any, meta auditMeta, err error)
}

type auditMeta struct {
	HostID     string
	InstanceID string
	TargetType string
	TargetID   string
	Summary    string
}

// NewServer constructs a Streamable HTTP MCP server backed by core.Service.
func NewServer(svc *core.Service, opts ServerOptions) *Server {
	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = "dev"
	}
	cat := opts.Catalog
	if cat == nil {
		if reg, err := catalog.NewRegistry(); err == nil {
			cat = reg
		}
	}
	trans := opts.Translator
	if trans == nil {
		trans = diagnose.NewTranslator()
	}

	s := &Server{
		svc:        svc,
		version:    ver,
		hostID:     strings.TrimSpace(opts.HostID),
		catalog:    cat,
		translator: trans,
	}
	s.registerTools()
	return s
}

func (s *Server) registerTools() {
	s.tools = []toolSpec{
		// Read-only (Advisor) tools
		{
			Name:        "list_hosts",
			Description: "List all registered Realmkeep hosts and their hardware capacity summaries.",
			InputSchema: objectSchema(nil, nil),
			Handler:     s.toolListHosts,
		},
		{
			Name:        "get_host_profile",
			Description: "Return the hardware, storage, and network profile for a host.",
			InputSchema: objectSchema(map[string]any{
				"host_id": propString("Optional host ID; defaults to the primary local host."),
			}, nil),
			Handler: s.toolGetHostProfile,
		},
		{
			Name:        "list_instances",
			Description: "List deployed game server instances with redacted configuration summaries.",
			InputSchema: objectSchema(map[string]any{
				"host_id": propString("Optional host ID to filter instances."),
			}, nil),
			Handler: s.toolListInstances,
		},
		{
			Name:        "get_instance_status",
			Description: "Get live status, container health, resource stats, allocated ports, and online players for an instance.",
			InputSchema: objectSchema(map[string]any{
				"instance_id": propString("Instance ID or slug."),
			}, []string{"instance_id"}),
			Handler: s.toolGetInstanceStatus,
		},
		{
			Name:        "get_instance_logs",
			Description: "Fetch a bounded, secret-redacted tail of container logs for an instance.",
			InputSchema: objectSchema(map[string]any{
				"instance_id": propString("Instance ID or slug."),
				"tail":        propInt("Number of recent log lines to return (default 100, max 500)."),
			}, []string{"instance_id"}),
			Handler: s.toolGetInstanceLogs,
		},
		{
			Name:        "diagnose_instance",
			Description: "Run deterministic crash-log diagnosis on an instance's exit status and redacted logs.",
			InputSchema: objectSchema(map[string]any{
				"instance_id": propString("Instance ID or slug."),
				"tail":        propInt("Number of recent log lines to inspect (default 100, max 500)."),
			}, []string{"instance_id"}),
			Handler: s.toolDiagnoseInstance,
		},
		{
			Name:        "run_network_doctor",
			Description: "Run host networking, firewall (UFW/DOCKER-USER), disk, and SMART diagnostic checks.",
			InputSchema: objectSchema(map[string]any{
				"host_id": propString("Optional host ID; defaults to the primary local host."),
			}, nil),
			Handler: s.toolRunNetworkDoctor,
		},
		{
			Name:        "list_backups",
			Description: "List backup archives and checkpoints for an instance.",
			InputSchema: objectSchema(map[string]any{
				"instance_id": propString("Instance ID or slug."),
			}, []string{"instance_id"}),
			Handler: s.toolListBackups,
		},
		{
			Name:        "get_game_catalog",
			Description: "Return supported game manifests, RAM formulas, ports, and config schemas from the embedded catalog.",
			InputSchema: objectSchema(map[string]any{
				"game_id": propString("Optional game ID to fetch a single manifest."),
			}, nil),
			Handler: s.toolGetGameCatalog,
		},

		// Operator tools (require mcp.mode == "operator")
		{
			Name:        "start_instance",
			Description: "Start a stopped game server instance (with RAM pre-flight check and health wait).",
			Operator:    true,
			InputSchema: objectSchema(map[string]any{
				"instance_id": propString("Instance ID or slug."),
			}, []string{"instance_id"}),
			Handler: s.toolStartInstance,
		},
		{
			Name:        "stop_instance",
			Description: "Stop a running game server instance (refuses if players are online unless force is true).",
			Operator:    true,
			InputSchema: objectSchema(map[string]any{
				"instance_id": propString("Instance ID or slug."),
				"force":       propBool("Force stop even if players are online (default false)."),
			}, []string{"instance_id"}),
			Handler: s.toolStopInstance,
		},
		{
			Name:        "restart_instance",
			Description: "Restart a game server instance and wait for startup health.",
			Operator:    true,
			InputSchema: objectSchema(map[string]any{
				"instance_id": propString("Instance ID or slug."),
			}, []string{"instance_id"}),
			Handler: s.toolRestartInstance,
		},
		{
			Name:        "backup_instance",
			Description: "Create a manual backup checkpoint for an instance.",
			Operator:    true,
			InputSchema: objectSchema(map[string]any{
				"instance_id": propString("Instance ID or slug."),
				"tag":         propString("Optional tag for the backup checkpoint."),
			}, []string{"instance_id"}),
			Handler: s.toolBackupInstance,
		},
		{
			Name:        "update_instance_config",
			Description: "Apply schema-validated config/env updates to an instance wrapped in auto-checkpoint and auto-rollback.",
			Operator:    true,
			InputSchema: objectSchema(map[string]any{
				"instance_id": propString("Instance ID or slug."),
				"config":      propStringMap("Key-value config overrides merged with existing instance config."),
				"env":         propStringMap("Key-value environment overrides merged with existing instance env."),
			}, []string{"instance_id"}),
			Handler: s.toolUpdateInstanceConfig,
		},
		{
			Name:        "apply_instance_update",
			Description: "Pull the latest game container image and restart an instance wrapped in auto-checkpoint and auto-rollback.",
			Operator:    true,
			InputSchema: objectSchema(map[string]any{
				"instance_id": propString("Instance ID or slug."),
			}, []string{"instance_id"}),
			Handler: s.toolApplyInstanceUpdate,
		},
	}

	s.toolByName = make(map[string]toolSpec, len(s.tools))
	for _, t := range s.tools {
		s.toolByName[t.Name] = t
	}
}

// ServeHTTP handles Streamable HTTP JSON-RPC 2.0 MCP requests.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// 1. Completely inert (404) when disabled.
	if s.svc == nil || !s.isEnabled(ctx) {
		http.NotFound(w, r)
		return
	}

	// 2. Only POST is allowed on /mcp.
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed; use POST"})
		return
	}

	// 3. Reject cross-origin browser requests (same CSRF rule as internal/web).
	if msg := checkOriginCSRF(r); msg != "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": msg})
		return
	}

	// 4. Validate Bearer token using constant-time comparison against stored SHA-256 hash.
	token, ok := extractBearerToken(r.Header.Get("Authorization"))
	storedHash := s.getSettingValue(ctx, SettingTokenHash)
	if !ok || !VerifyToken(token, storedHash) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="realmkeep-mcp"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or missing bearer token"})
		return
	}

	// 5. Parse JSON-RPC 2.0 request.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeRPCError(w, http.StatusBadRequest, nil, errCodeParseError, "failed to read request body", nil)
		return
	}
	if int64(len(body)) > maxRequestBodyBytes {
		writeRPCError(w, http.StatusRequestEntityTooLarge, nil, errCodeInvalidRequest, "request body too large", nil)
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeRPCError(w, http.StatusBadRequest, nil, errCodeParseError, "invalid JSON payload", nil)
		return
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		writeRPCError(w, http.StatusBadRequest, req.ID, errCodeInvalidRequest, "invalid JSON-RPC 2.0 request", nil)
		return
	}

	// Notifications have no response body in MCP Streamable HTTP.
	if req.Method == "notifications/initialized" || (strings.HasPrefix(req.Method, "notifications/") && len(req.ID) == 0) {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		writeRPCResult(w, req.ID, map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    "realmkeep",
				"version": s.version,
			},
		})
	case "ping":
		writeRPCResult(w, req.ID, map[string]any{})
	case "tools/list":
		mode := s.activeMode(ctx)
		tools := s.listToolsForMode(mode)
		writeRPCResult(w, req.ID, map[string]any{
			"tools": tools,
		})
	case "tools/call":
		s.handleToolsCall(w, r, req)
	default:
		writeRPCError(w, http.StatusOK, req.ID, errCodeMethodNotFound, fmt.Sprintf("unknown method %q", req.Method), nil)
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

func (s *Server) handleToolsCall(w http.ResponseWriter, r *http.Request, req rpcRequest) {
	ctx := r.Context()
	var params toolCallParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, errCodeInvalidParams, "invalid tools/call params", nil)
			return
		}
	}
	name := strings.TrimSpace(params.Name)
	if name == "" {
		writeRPCError(w, http.StatusOK, req.ID, errCodeInvalidParams, "tool name is required", nil)
		return
	}

	mode := s.activeMode(ctx)
	spec, ok := s.toolByName[name]
	if !ok {
		_ = s.svc.RecordAudit(ctx, Actor(), "", "", "mcp.tool."+name, "mcp_tool", name, "denied", fmt.Sprintf("unknown or blocked MCP tool %q", name), map[string]any{
			"mode": mode,
		})
		s.recordTrace(core.TraceLevelWarn, "mcp.tool."+name, "", "", "denied", fmt.Sprintf("unknown or blocked MCP tool %q", name), "", 0)
		writeRPCError(w, http.StatusOK, req.ID, errCodeMethodNotFound, fmt.Sprintf("unknown or unsupported tool %q", name), nil)
		return
	}

	if spec.Operator && mode != ModeOperator {
		msg := fmt.Sprintf("tool %q requires operator mode (current mode: %s)", name, mode)
		_ = s.svc.RecordAudit(ctx, Actor(), "", "", "mcp.tool."+name, "mcp_tool", name, "denied", msg, map[string]any{
			"mode": mode,
		})
		s.recordTrace(core.TraceLevelWarn, "mcp.tool."+name, "", "", "denied", msg, "", 0)
		writeRPCError(w, http.StatusOK, req.ID, errCodeForbidden, msg, nil)
		return
	}

	start := time.Now()
	res, meta, err := spec.Handler(ctx, params.Arguments)
	durMs := time.Since(start).Milliseconds()

	targetType := meta.TargetType
	if targetType == "" {
		targetType = "mcp_tool"
	}
	targetID := meta.TargetID
	if targetID == "" {
		targetID = name
	}

	if err != nil {
		errMsg := RedactLogLine(err.Error())
		_ = s.svc.RecordAudit(ctx, Actor(), meta.HostID, meta.InstanceID, "mcp.tool."+name, targetType, targetID, "error", errMsg, map[string]any{
			"mode":        mode,
			"duration_ms": durMs,
		})
		s.recordTrace(core.TraceLevelError, "mcp.tool."+name, meta.HostID, meta.InstanceID, "error", errMsg, errMsg, durMs)
		writeRPCResult(w, req.ID, map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": "error: " + errMsg},
			},
			"isError": true,
		})
		return
	}

	summary := meta.Summary
	if summary == "" {
		summary = fmt.Sprintf("executed MCP tool %s", name)
	}
	_ = s.svc.RecordAudit(ctx, Actor(), meta.HostID, meta.InstanceID, "mcp.tool."+name, targetType, targetID, "ok", summary, map[string]any{
		"mode":        mode,
		"duration_ms": durMs,
	})
	s.recordTrace(core.TraceLevelInfo, "mcp.tool."+name, meta.HostID, meta.InstanceID, "ok", summary, "", durMs)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if encErr := enc.Encode(res); encErr != nil {
		writeRPCError(w, http.StatusOK, req.ID, errCodeInternalError, "failed to encode tool result", nil)
		return
	}

	writeRPCResult(w, req.ID, map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": strings.TrimSpace(buf.String())},
		},
		"isError": false,
	})
}

func (s *Server) listToolsForMode(mode string) []map[string]any {
	out := make([]map[string]any, 0, len(s.tools))
	for _, t := range s.tools {
		if t.Operator && mode != ModeOperator {
			continue
		}
		out = append(out, map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"inputSchema": t.InputSchema,
		})
	}
	return out
}

func (s *Server) isEnabled(ctx context.Context) bool {
	return strings.EqualFold(strings.TrimSpace(s.getSettingValue(ctx, SettingEnabled)), "true")
}

func (s *Server) activeMode(ctx context.Context) string {
	return NormalizeMode(s.getSettingValue(ctx, SettingMode))
}

func (s *Server) getSettingValue(ctx context.Context, key string) string {
	if s.svc == nil {
		return ""
	}
	st, err := s.svc.GetSetting(ctx, key)
	if err != nil || st == nil {
		return ""
	}
	return st.Value
}

func (s *Server) recordTrace(level core.TraceLevel, event, hostID, instanceID, status, msg, errStr string, durMs int64) {
	if s.svc == nil {
		return
	}
	s.svc.RecordTrace(core.TraceEvent{
		Timestamp:  time.Now().UTC(),
		Source:     "mcp",
		Event:      event,
		Level:      level,
		HostID:     hostID,
		InstanceID: instanceID,
		ActorID:    "mcp",
		DurationMs: durMs,
		Status:     status,
		Message:    msg,
		Error:      errStr,
	})
}

// --- Tool Handlers ---

type hostSummaryDTO struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Hostname    string    `json:"hostname"`
	OSVersion   string    `json:"os_version"`
	CPUModel    string    `json:"cpu_model"`
	CPUCores    int       `json:"cpu_cores"`
	RAMTotalMB  int64     `json:"ram_total_mb"`
	SwapTotalMB int64     `json:"swap_total_mb"`
	DataPath    string    `json:"data_path"`
	BackupPath  string    `json:"backup_path"`
	IsLocal     bool      `json:"is_local"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func toHostSummary(h core.Host) hostSummaryDTO {
	return hostSummaryDTO{
		ID:          h.ID,
		Name:        h.Name,
		Hostname:    h.Hostname,
		OSVersion:   h.OSVersion,
		CPUModel:    h.CPUModel,
		CPUCores:    h.CPUCores,
		RAMTotalMB:  h.RAMTotalMB,
		SwapTotalMB: h.SwapTotalMB,
		DataPath:    h.DataPath,
		BackupPath:  h.BackupPath,
		IsLocal:     h.IsLocal,
		UpdatedAt:   h.UpdatedAt,
	}
}

type instanceSummaryDTO struct {
	ID                   string              `json:"id"`
	HostID               string              `json:"host_id"`
	Slug                 string              `json:"slug"`
	GameID               string              `json:"game_id"`
	DisplayName          string              `json:"display_name"`
	Image                string              `json:"image"`
	ImageDigest          string              `json:"image_digest,omitempty"`
	Status               core.InstanceStatus `json:"status"`
	DesiredState         string              `json:"desired_state"`
	AutoStart            bool                `json:"auto_start"`
	RAMReservationMB     int64               `json:"ram_reservation_mb"`
	RAMLimitMB           int64               `json:"ram_limit_mb"`
	CPULimit             float64             `json:"cpu_limit"`
	IdleTimeoutMin       int                 `json:"idle_timeout_min"`
	DataDir              string              `json:"data_dir"`
	Config               map[string]string   `json:"config,omitempty"`
	Env                  map[string]string   `json:"env,omitempty"`
	CurrentVersion       string              `json:"current_version,omitempty"`
	AvailableVersion     string              `json:"available_version,omitempty"`
	UpdateAvailable      bool                `json:"update_available"`
	ApplyUpdateWhenEmpty bool                `json:"apply_update_when_empty"`
	RollbackAttempts     int                 `json:"rollback_attempts"`
	LastCheckpointID     string              `json:"last_checkpoint_id,omitempty"`
	LastError            string              `json:"last_error,omitempty"`
	CreatedAt            time.Time           `json:"created_at"`
	UpdatedAt            time.Time           `json:"updated_at"`
}

func (s *Server) sanitizeInstance(inst *core.Instance) instanceSummaryDTO {
	if inst == nil {
		return instanceSummaryDTO{}
	}
	passwordKeys := s.passwordKeysForGame(inst.GameID)
	cfg := RedactMap(parseJSONMap(inst.ConfigJSON), passwordKeys)
	env := RedactMap(parseJSONMap(inst.EnvJSON), passwordKeys)
	return instanceSummaryDTO{
		ID:                   inst.ID,
		HostID:               inst.HostID,
		Slug:                 inst.Slug,
		GameID:               inst.GameID,
		DisplayName:          inst.DisplayName,
		Image:                inst.Image,
		ImageDigest:          inst.ImageDigest,
		Status:               inst.Status,
		DesiredState:         inst.DesiredState,
		AutoStart:            inst.AutoStart,
		RAMReservationMB:     inst.RAMReservationMB,
		RAMLimitMB:           inst.RAMLimitMB,
		CPULimit:             inst.CPULimit,
		IdleTimeoutMin:       inst.IdleTimeoutMin,
		DataDir:              inst.DataDir,
		Config:               cfg,
		Env:                  env,
		CurrentVersion:       inst.CurrentVersion,
		AvailableVersion:     inst.AvailableVersion,
		UpdateAvailable:      inst.UpdateAvailable,
		ApplyUpdateWhenEmpty: inst.ApplyUpdateWhenEmpty,
		RollbackAttempts:     inst.RollbackAttempts,
		LastCheckpointID:     inst.LastCheckpointID,
		LastError:            RedactLogLine(inst.LastError),
		CreatedAt:            inst.CreatedAt,
		UpdatedAt:            inst.UpdatedAt,
	}
}

func (s *Server) passwordKeysForGame(gameID string) map[string]bool {
	if s.catalog == nil || strings.TrimSpace(gameID) == "" {
		return nil
	}
	m, err := s.catalog.GetGame(gameID)
	if err != nil || m == nil {
		return nil
	}
	out := make(map[string]bool)
	for _, f := range m.ConfigSchema {
		if strings.EqualFold(f.Type, "password") {
			if f.Key != "" {
				out[strings.ToLower(f.Key)] = true
			}
			if f.EnvVar != "" {
				out[strings.ToLower(f.EnvVar)] = true
			}
		}
	}
	return out
}

type backupSummaryDTO struct {
	ID          string          `json:"id"`
	HostID      string          `json:"host_id"`
	InstanceID  string          `json:"instance_id"`
	Kind        core.BackupKind `json:"kind"`
	Tag         string          `json:"tag,omitempty"`
	SizeBytes   int64           `json:"size_bytes"`
	SHA256      string          `json:"sha256,omitempty"`
	ImageDigest string          `json:"image_digest,omitempty"`
	Status      string          `json:"status"`
	Notes       string          `json:"notes,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
}

func toBackupSummary(b core.Backup) backupSummaryDTO {
	return backupSummaryDTO{
		ID:          b.ID,
		HostID:      b.HostID,
		InstanceID:  b.InstanceID,
		Kind:        b.Kind,
		Tag:         b.Tag,
		SizeBytes:   b.SizeBytes,
		SHA256:      b.SHA256,
		ImageDigest: b.ImageDigest,
		Status:      b.Status,
		Notes:       RedactLogLine(b.Notes),
		CreatedAt:   b.CreatedAt,
	}
}

func (s *Server) resolveHost(ctx context.Context, requestedID string) (*core.Host, error) {
	id := strings.TrimSpace(requestedID)
	if id == "" {
		id = s.hostID
	}
	if id != "" {
		h, err := s.svc.Store().GetHost(ctx, id)
		if err == nil {
			return h, nil
		}
		if requestedID != "" || !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
	}
	hosts, err := s.svc.ListHosts(ctx)
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("%w: no hosts registered", core.ErrNotFound)
	}
	h := hosts[0]
	return &h, nil
}

func (s *Server) resolveInstance(ctx context.Context, idOrSlug string) (*core.Instance, error) {
	key := strings.TrimSpace(idOrSlug)
	if key == "" {
		return nil, fmt.Errorf("%w: instance_id is required", core.ErrInvalidInput)
	}
	inst, err := s.svc.Store().GetInstance(ctx, key)
	if err == nil {
		return inst, nil
	}
	if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	// Fallback: match by slug across hosts.
	all, listErr := s.svc.ListInstances(ctx, "")
	if listErr != nil {
		return nil, err
	}
	for i := range all {
		if strings.EqualFold(all[i].Slug, key) {
			return &all[i], nil
		}
	}
	return nil, err
}

func (s *Server) toolListHosts(ctx context.Context, _ json.RawMessage) (any, auditMeta, error) {
	hosts, err := s.svc.ListHosts(ctx)
	if err != nil {
		return nil, auditMeta{TargetType: "host", TargetID: "all"}, err
	}
	out := make([]hostSummaryDTO, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, toHostSummary(h))
	}
	return map[string]any{"hosts": out}, auditMeta{
		TargetType: "host",
		TargetID:   "all",
		Summary:    fmt.Sprintf("listed %d host(s)", len(out)),
	}, nil
}

func (s *Server) toolGetHostProfile(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		HostID string `json:"host_id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "host"}, err
	}
	host, err := s.resolveHost(ctx, args.HostID)
	if err != nil {
		return nil, auditMeta{HostID: args.HostID, TargetType: "host", TargetID: args.HostID}, err
	}
	var profile *core.HostProfile
	if strings.TrimSpace(host.ProfileJSON) != "" {
		var p core.HostProfile
		if json.Unmarshal([]byte(host.ProfileJSON), &p) == nil {
			profile = &p
		}
	}
	return map[string]any{
		"host":    toHostSummary(*host),
		"profile": profile,
	}, auditMeta{
		HostID:     host.ID,
		TargetType: "host",
		TargetID:   host.ID,
		Summary:    fmt.Sprintf("retrieved profile for host %s", host.ID),
	}, nil
}

func (s *Server) toolListInstances(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		HostID string `json:"host_id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "instance"}, err
	}
	instances, err := s.svc.ListInstances(ctx, strings.TrimSpace(args.HostID))
	if err != nil {
		return nil, auditMeta{HostID: args.HostID, TargetType: "instance", TargetID: "all"}, err
	}
	out := make([]instanceSummaryDTO, 0, len(instances))
	for i := range instances {
		out = append(out, s.sanitizeInstance(&instances[i]))
	}
	return map[string]any{"instances": out}, auditMeta{
		HostID:     args.HostID,
		TargetType: "instance",
		TargetID:   "all",
		Summary:    fmt.Sprintf("listed %d instance(s)", len(out)),
	}, nil
}

func (s *Server) toolGetInstanceStatus(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		InstanceID string `json:"instance_id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "instance"}, err
	}
	resolved, err := s.resolveInstance(ctx, args.InstanceID)
	if err != nil {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "instance", TargetID: args.InstanceID}, err
	}
	inst, info, stats, players, err := s.svc.GetInstanceStatus(ctx, resolved.ID)
	if err != nil {
		return nil, auditMeta{HostID: resolved.HostID, InstanceID: resolved.ID, TargetType: "instance", TargetID: resolved.ID}, err
	}
	ports, _ := s.svc.Store().ListInstancePorts(ctx, inst.ID)
	return map[string]any{
		"instance":  s.sanitizeInstance(inst),
		"container": info,
		"stats":     stats,
		"players":   players,
		"ports":     ports,
	}, auditMeta{
		HostID:     inst.HostID,
		InstanceID: inst.ID,
		TargetType: "instance",
		TargetID:   inst.ID,
		Summary:    fmt.Sprintf("inspected status for %s (%s)", inst.Slug, inst.Status),
	}, nil
}

func (s *Server) toolGetInstanceLogs(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		InstanceID string `json:"instance_id"`
		Tail       int    `json:"tail"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "instance"}, err
	}
	resolved, err := s.resolveInstance(ctx, args.InstanceID)
	if err != nil {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "instance", TargetID: args.InstanceID}, err
	}
	tail := clampTail(args.Tail)
	lines, truncated, err := s.fetchRedactedLogs(ctx, resolved.ID, tail)
	if err != nil {
		return nil, auditMeta{HostID: resolved.HostID, InstanceID: resolved.ID, TargetType: "instance", TargetID: resolved.ID}, err
	}
	return map[string]any{
		"instance_id": resolved.ID,
		"slug":        resolved.Slug,
		"tail":        tail,
		"truncated":   truncated,
		"lines":       lines,
	}, auditMeta{
		HostID:     resolved.HostID,
		InstanceID: resolved.ID,
		TargetType: "instance",
		TargetID:   resolved.ID,
		Summary:    fmt.Sprintf("fetched %d log line(s) for %s", len(lines), resolved.Slug),
	}, nil
}

func (s *Server) toolDiagnoseInstance(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		InstanceID string `json:"instance_id"`
		Tail       int    `json:"tail"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "instance"}, err
	}
	resolved, err := s.resolveInstance(ctx, args.InstanceID)
	if err != nil {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "instance", TargetID: args.InstanceID}, err
	}

	inst, info, _, _, err := s.svc.GetInstanceStatus(ctx, resolved.ID)
	if err != nil {
		return nil, auditMeta{HostID: resolved.HostID, InstanceID: resolved.ID, TargetType: "instance", TargetID: resolved.ID}, err
	}

	tail := clampTail(args.Tail)
	lines, _, logErr := s.fetchRedactedLogs(ctx, inst.ID, tail)
	exitCode := 0
	oomKilled := false
	if info != nil {
		exitCode = info.ExitCode
		oomKilled = info.OOMKilled
	}

	var diag *core.CrashDiagnosis
	if len(lines) > 0 || info != nil {
		diag = s.translator.Diagnose(inst.GameID, exitCode, oomKilled, lines)
	} else if strings.TrimSpace(inst.LastDiagnosisJSON) != "" {
		var saved core.CrashDiagnosis
		if json.Unmarshal([]byte(inst.LastDiagnosisJSON), &saved) == nil {
			saved.LogTail = redactLines(saved.LogTail)
			saved.Summary = RedactLogLine(saved.Summary)
			diag = &saved
		}
	}
	if diag == nil {
		diag = s.translator.Diagnose(inst.GameID, exitCode, oomKilled, lines)
	}
	if diag != nil {
		diag.LogTail = redactLines(diag.LogTail)
	}

	resp := map[string]any{
		"instance_id": inst.ID,
		"slug":        inst.Slug,
		"game_id":     inst.GameID,
		"status":      inst.Status,
		"diagnosis":   diag,
	}
	if logErr != nil {
		resp["log_fetch_warning"] = RedactLogLine(logErr.Error())
	}
	return resp, auditMeta{
		HostID:     inst.HostID,
		InstanceID: inst.ID,
		TargetType: "instance",
		TargetID:   inst.ID,
		Summary:    fmt.Sprintf("diagnosed %s (%s)", inst.Slug, diag.Code),
	}, nil
}

func (s *Server) toolRunNetworkDoctor(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		HostID string `json:"host_id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "host"}, err
	}
	hostID := strings.TrimSpace(args.HostID)
	if hostID == "" {
		if h, err := s.resolveHost(ctx, ""); err == nil && h != nil {
			hostID = h.ID
		} else if s.hostID != "" {
			hostID = s.hostID
		} else {
			hostID = "local"
		}
	}
	report, err := s.svc.RunDoctor(ctx, Actor(), hostID)
	if err != nil {
		return nil, auditMeta{HostID: hostID, TargetType: "host", TargetID: hostID}, err
	}
	return report, auditMeta{
		HostID:     hostID,
		TargetType: "host",
		TargetID:   hostID,
		Summary:    fmt.Sprintf("ran network doctor (%d checks)", len(report.Checks)),
	}, nil
}

func (s *Server) toolListBackups(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		InstanceID string `json:"instance_id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "backup"}, err
	}
	resolved, err := s.resolveInstance(ctx, args.InstanceID)
	if err != nil {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "backup", TargetID: args.InstanceID}, err
	}
	backups, err := s.svc.ListBackups(ctx, resolved.ID)
	if err != nil {
		return nil, auditMeta{HostID: resolved.HostID, InstanceID: resolved.ID, TargetType: "backup", TargetID: resolved.ID}, err
	}
	out := make([]backupSummaryDTO, 0, len(backups))
	for _, b := range backups {
		out = append(out, toBackupSummary(b))
	}
	return map[string]any{
		"instance_id": resolved.ID,
		"slug":        resolved.Slug,
		"backups":     out,
	}, auditMeta{
		HostID:     resolved.HostID,
		InstanceID: resolved.ID,
		TargetType: "backup",
		TargetID:   resolved.ID,
		Summary:    fmt.Sprintf("listed %d backup(s) for %s", len(out), resolved.Slug),
	}, nil
}

func (s *Server) toolGetGameCatalog(_ context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	if s.catalog == nil {
		return nil, auditMeta{TargetType: "catalog"}, fmt.Errorf("%w: catalog provider not configured", core.ErrNotImplemented)
	}
	var args struct {
		GameID string `json:"game_id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "catalog"}, err
	}
	if gid := strings.TrimSpace(args.GameID); gid != "" {
		m, err := s.catalog.GetGame(gid)
		if err != nil {
			return nil, auditMeta{TargetType: "catalog", TargetID: gid}, err
		}
		return map[string]any{"game": m}, auditMeta{
			TargetType: "catalog",
			TargetID:   m.ID,
			Summary:    fmt.Sprintf("retrieved catalog manifest for %s", m.ID),
		}, nil
	}
	games, err := s.catalog.ListGames()
	if err != nil {
		return nil, auditMeta{TargetType: "catalog", TargetID: "all"}, err
	}
	return map[string]any{"games": games}, auditMeta{
		TargetType: "catalog",
		TargetID:   "all",
		Summary:    fmt.Sprintf("listed %d catalog game(s)", len(games)),
	}, nil
}

func (s *Server) toolStartInstance(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		InstanceID string `json:"instance_id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "instance"}, err
	}
	resolved, err := s.resolveInstance(ctx, args.InstanceID)
	if err != nil {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "instance", TargetID: args.InstanceID}, err
	}
	res, err := s.svc.StartInstance(ctx, Actor(), resolved.ID)
	if err != nil {
		return nil, auditMeta{HostID: resolved.HostID, InstanceID: resolved.ID, TargetType: "instance", TargetID: resolved.ID}, err
	}
	return map[string]any{
		"instance":         s.sanitizeInstance(res.Instance),
		"evicted_slugs":    res.EvictedSlugs,
		"reclaimed_ram_mb": res.ReclaimedRAMMB,
	}, auditMeta{
		HostID:     resolved.HostID,
		InstanceID: resolved.ID,
		TargetType: "instance",
		TargetID:   resolved.ID,
		Summary:    fmt.Sprintf("started %s", resolved.Slug),
	}, nil
}

func (s *Server) toolStopInstance(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		InstanceID string `json:"instance_id"`
		Force      bool   `json:"force"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "instance"}, err
	}
	resolved, err := s.resolveInstance(ctx, args.InstanceID)
	if err != nil {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "instance", TargetID: args.InstanceID}, err
	}
	if err := s.svc.StopInstance(ctx, Actor(), resolved.ID, args.Force); err != nil {
		return nil, auditMeta{HostID: resolved.HostID, InstanceID: resolved.ID, TargetType: "instance", TargetID: resolved.ID}, err
	}
	return map[string]any{
		"instance_id": resolved.ID,
		"slug":        resolved.Slug,
		"status":      core.StatusStopped,
		"force":       args.Force,
	}, auditMeta{
		HostID:     resolved.HostID,
		InstanceID: resolved.ID,
		TargetType: "instance",
		TargetID:   resolved.ID,
		Summary:    fmt.Sprintf("stopped %s", resolved.Slug),
	}, nil
}

func (s *Server) toolRestartInstance(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		InstanceID string `json:"instance_id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "instance"}, err
	}
	resolved, err := s.resolveInstance(ctx, args.InstanceID)
	if err != nil {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "instance", TargetID: args.InstanceID}, err
	}
	if err := s.svc.RestartInstance(ctx, Actor(), resolved.ID); err != nil {
		return nil, auditMeta{HostID: resolved.HostID, InstanceID: resolved.ID, TargetType: "instance", TargetID: resolved.ID}, err
	}
	return map[string]any{
		"instance_id": resolved.ID,
		"slug":        resolved.Slug,
		"status":      core.StatusRunning,
	}, auditMeta{
		HostID:     resolved.HostID,
		InstanceID: resolved.ID,
		TargetType: "instance",
		TargetID:   resolved.ID,
		Summary:    fmt.Sprintf("restarted %s", resolved.Slug),
	}, nil
}

func (s *Server) toolBackupInstance(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		InstanceID string `json:"instance_id"`
		Tag        string `json:"tag"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "backup"}, err
	}
	resolved, err := s.resolveInstance(ctx, args.InstanceID)
	if err != nil {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "backup", TargetID: args.InstanceID}, err
	}
	b, err := s.svc.BackupInstance(ctx, Actor(), resolved.ID, core.BackupKindManual, strings.TrimSpace(args.Tag))
	if err != nil {
		return nil, auditMeta{HostID: resolved.HostID, InstanceID: resolved.ID, TargetType: "backup", TargetID: resolved.ID}, err
	}
	return map[string]any{
		"backup": toBackupSummary(*b),
	}, auditMeta{
		HostID:     resolved.HostID,
		InstanceID: resolved.ID,
		TargetType: "backup",
		TargetID:   b.ID,
		Summary:    fmt.Sprintf("created manual backup %s for %s", b.ID, resolved.Slug),
	}, nil
}

func (s *Server) toolUpdateInstanceConfig(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		InstanceID string            `json:"instance_id"`
		Config     map[string]string `json:"config"`
		Env        map[string]string `json:"env"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "instance"}, err
	}
	if len(args.Config) == 0 && len(args.Env) == 0 {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "instance", TargetID: args.InstanceID}, fmt.Errorf("%w: config or env updates are required", core.ErrInvalidInput)
	}
	resolved, err := s.resolveInstance(ctx, args.InstanceID)
	if err != nil {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "instance", TargetID: args.InstanceID}, err
	}

	var mergedCfg map[string]string
	if args.Config != nil {
		mergedCfg = parseJSONMap(resolved.ConfigJSON)
		for k, v := range args.Config {
			if v == config.RedactedPlaceholder {
				continue
			}
			mergedCfg[k] = v
		}
	}
	var mergedEnv map[string]string
	if args.Env != nil {
		mergedEnv = parseJSONMap(resolved.EnvJSON)
		for k, v := range args.Env {
			if v == config.RedactedPlaceholder {
				continue
			}
			mergedEnv[k] = v
		}
	}

	updated, err := s.svc.UpdateInstanceConfig(ctx, Actor(), resolved.ID, mergedCfg, mergedEnv)
	if err != nil {
		return nil, auditMeta{HostID: resolved.HostID, InstanceID: resolved.ID, TargetType: "instance", TargetID: resolved.ID}, err
	}
	return map[string]any{
		"instance": s.sanitizeInstance(updated),
	}, auditMeta{
		HostID:     resolved.HostID,
		InstanceID: resolved.ID,
		TargetType: "instance",
		TargetID:   resolved.ID,
		Summary:    fmt.Sprintf("updated configuration for %s", resolved.Slug),
	}, nil
}

func (s *Server) toolApplyInstanceUpdate(ctx context.Context, rawArgs json.RawMessage) (any, auditMeta, error) {
	var args struct {
		InstanceID string `json:"instance_id"`
	}
	if err := decodeArgs(rawArgs, &args); err != nil {
		return nil, auditMeta{TargetType: "instance"}, err
	}
	resolved, err := s.resolveInstance(ctx, args.InstanceID)
	if err != nil {
		return nil, auditMeta{InstanceID: args.InstanceID, TargetType: "instance", TargetID: args.InstanceID}, err
	}
	updated, err := s.svc.UpdateInstance(ctx, Actor(), resolved.ID)
	if err != nil {
		return nil, auditMeta{HostID: resolved.HostID, InstanceID: resolved.ID, TargetType: "instance", TargetID: resolved.ID}, err
	}
	return map[string]any{
		"instance": s.sanitizeInstance(updated),
	}, auditMeta{
		HostID:     resolved.HostID,
		InstanceID: resolved.ID,
		TargetType: "instance",
		TargetID:   resolved.ID,
		Summary:    fmt.Sprintf("applied image update for %s", resolved.Slug),
	}, nil
}

// --- Helpers & Secret Redaction ---

func (s *Server) fetchRedactedLogs(ctx context.Context, instanceID string, tail int) ([]string, bool, error) {
	rc, err := s.svc.InstanceLogs(ctx, instanceID, core.LogOptions{
		Tail:       tail,
		Timestamps: true,
	})
	if err != nil {
		return nil, false, err
	}
	defer rc.Close()

	raw, err := io.ReadAll(io.LimitReader(rc, maxLogReadBytes+1))
	if err != nil {
		return nil, false, err
	}
	truncated := false
	if len(raw) > maxLogReadBytes {
		raw = raw[len(raw)-maxLogReadBytes:]
		truncated = true
	}

	var lines []string
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	sc.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for sc.Scan() {
		lines = append(lines, RedactLogLine(sc.Text()))
	}
	if len(lines) > tail {
		lines = lines[len(lines)-tail:]
		truncated = true
	}
	return lines, truncated, nil
}

func clampTail(tail int) int {
	if tail <= 0 {
		return defaultLogTail
	}
	if tail > maxLogTail {
		return maxLogTail
	}
	return tail
}

func decodeArgs(raw json.RawMessage, dst any) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%w: invalid tool arguments: %v", core.ErrInvalidInput, err)
	}
	return nil
}

func parseJSONMap(raw string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// IsSensitiveKey reports whether a config/env key name likely holds a secret.
func IsSensitiveKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" {
		return false
	}
	needles := []string{
		"password",
		"passwd",
		"secret",
		"token",
		"passphrase",
		"auth_key",
		"authkey",
		"api_key",
		"apikey",
		"private_key",
		"privatekey",
		"credential",
		"cookie",
		"session",
		"age_key",
		"discord_token",
	}
	for _, n := range needles {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return strings.HasSuffix(lower, "_key") || lower == "key"
}

// RedactMap returns a copy of m with sensitive keys replaced by "<REDACTED>".
func RedactMap(m map[string]string, extraSensitive map[string]bool) map[string]string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(m))
	for _, k := range keys {
		v := m[k]
		if v != "" && (IsSensitiveKey(k) || extraSensitive[strings.ToLower(k)]) {
			out[k] = config.RedactedPlaceholder
		} else {
			out[k] = RedactLogLine(v)
		}
	}
	return out
}

var (
	reBearerSecret = regexp.MustCompile(`(?i)(authorization\s*:\s*bearer\s+|bearer\s+)[A-Za-z0-9._~+/=-]+`)
	reKVSecret     = regexp.MustCompile(`(?i)\b([A-Za-z0-9_.-]*(?:password|passwd|secret|token|passphrase|api_?key|auth_?key|private_?key|discord_token)[A-Za-z0-9_.-]*\s*[=:]\s*)("[^"]*"|'[^']*'|\S+)`)
	reAgeSecretKey = regexp.MustCompile(`AGE-SECRET-KEY-[A-Z0-9]+`)
	reMCPToken     = regexp.MustCompile(`rk_mcp_[0-9a-fA-F]+`)
)

// RedactLogLine scrubs bearer tokens, secret key-value assignments, age keys, and MCP tokens.
func RedactLogLine(line string) string {
	if line == "" {
		return ""
	}
	out := reBearerSecret.ReplaceAllString(line, "${1}"+config.RedactedPlaceholder)
	out = reKVSecret.ReplaceAllString(out, "${1}"+config.RedactedPlaceholder)
	out = reAgeSecretKey.ReplaceAllString(out, config.RedactedPlaceholder)
	out = reMCPToken.ReplaceAllString(out, config.RedactedPlaceholder)
	return out
}

func redactLines(lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = RedactLogLine(l)
	}
	return out
}

func checkOriginCSRF(r *http.Request) string {
	if secFetch := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); secFetch != "" {
		switch secFetch {
		case "same-origin", "same-site", "none":
		default:
			return "cross-site request blocked"
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if strings.EqualFold(origin, "null") {
			return "cross-origin request blocked"
		}
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
			return "cross-origin request blocked"
		}
	}
	return ""
}

func extractBearerToken(authHeader string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(authHeader))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return "", false
	}
	if fields[1] == "" {
		return "", false
	}
	return fields[1], true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, http.StatusOK, rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeRPCError(w http.ResponseWriter, httpStatus int, id json.RawMessage, code int, msg string, data any) {
	writeJSON(w, httpStatus, rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &rpcError{
			Code:    code,
			Message: msg,
			Data:    data,
		},
	})
}

func objectSchema(props map[string]any, required []string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func propString(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func propInt(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func propBool(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func propStringMap(desc string) map[string]any {
	return map[string]any{
		"type":                 "object",
		"description":          desc,
		"additionalProperties": map[string]any{"type": "string"},
	}
}
