package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/mcp"
	"github.com/Ehan1213/realmkeep/internal/tunnel"
)

//go:embed assets/* templates/*
var embeddedFS embed.FS

const (
	defaultHostID           = "local"
	maxMultipartUploadBytes = 512 << 20 // 512 MiB
	maxYAMLImportBytes      = 16 << 20  // 16 MiB
)

// BotStatus reports the live runtime state of the embedded Discord bot.
type BotStatus struct {
	Connected       bool      `json:"connected"`
	GuildID         string    `json:"guild_id,omitempty"`
	StatusChannelID string    `json:"status_channel_id,omitempty"`
	Source          string    `json:"source"`
	LastError       string    `json:"last_error,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// PlayitController manages the optional Playit.gg tunnel container.
type PlayitController interface {
	Start(ctx context.Context) (tunnel.PlayitStatus, error)
	Stop(ctx context.Context) error
	Status(ctx context.Context) tunnel.PlayitStatus
}

// SkillsController manages on-demand installation and status of the companion MCP skills pack.
type SkillsController interface {
	Install(ctx context.Context) (*mcp.SkillsInfo, error)
	Status() mcp.SkillsInfo
}

// WebDeps holds optional adapters injected into the embedded Web UI server.
type WebDeps struct {
	HostID         string
	DevMode        bool
	Profiler       core.Profiler
	Doctor         core.DoctorRunner
	Catalog        core.CatalogProvider
	Playit         PlayitController
	MCP            http.Handler
	Skills         SkillsController
	PortProbeFunc  func(ctx context.Context, host string, port int, proto string) (bool, error)
	BotRestartFunc func(ctx context.Context) error
	BotStatusFunc  func() BotStatus
	SelfUpdateFunc func(ctx context.Context) error
	EventTickEvery time.Duration
}

// Server hosts the embedded HTML/SSE Web UI, auth gate, and health endpoints.
type Server struct {
	addr      string
	version   string
	svc       *core.Service
	deps      WebDeps
	mux       *http.ServeMux
	handler   http.Handler
	templates map[string]*template.Template
	assets    http.Handler

	mu              sync.RWMutex
	sessionSecret   []byte
	lastDoctor      *core.DoctorReport
	provisionRuns   map[string]*provisionStream
	pendingMCPToken string
}

// NewServer creates the embedded HTTP server bound to addr.
func NewServer(addr, version string, svc *core.Service) *Server {
	return NewServerWithDeps(addr, version, svc, WebDeps{})
}

// NewServerWithDeps creates the embedded HTTP server with optional UI dependencies.
func NewServerWithDeps(addr, version string, svc *core.Service, deps WebDeps) *Server {
	if deps.Catalog == nil {
		if reg, err := catalog.NewRegistry(); err == nil {
			deps.Catalog = reg
		}
	}
	if deps.EventTickEvery <= 0 {
		deps.EventTickEvery = 2 * time.Second
	}
	if deps.MCP == nil && svc != nil {
		deps.MCP = mcp.NewServer(svc, mcp.ServerOptions{
			Version: version,
			HostID:  deps.HostID,
			Catalog: deps.Catalog,
		})
	}

	assetsSub, _ := fs.Sub(embeddedFS, "assets")
	s := &Server{
		addr:          addr,
		version:       version,
		svc:           svc,
		deps:          deps,
		mux:           http.NewServeMux(),
		templates:     mustParseTemplates(),
		assets:        http.StripPrefix("/static/", http.FileServer(http.FS(assetsSub))),
		provisionRuns: make(map[string]*provisionStream),
	}
	s.routes()
	webHandler := s.withCSRF(s.withAuth(s.mux))
	s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			s.handleMCP(w, r)
			return
		}
		webHandler.ServeHTTP(w, r)
	})
	return s
}

var templateFuncs = template.FuncMap{
	"formatGiB": func(bytes int64) string {
		if bytes <= 0 {
			return "0.0 GiB"
		}
		gib := float64(bytes) / (1024 * 1024 * 1024)
		if gib >= 1024 {
			return fmt.Sprintf("%.2f TiB", gib/1024)
		}
		return fmt.Sprintf("%.1f GiB", gib)
	},
	"formatMB":    formatMBHuman,
	"formatBytes": formatBytesHuman,
	"memValue": func(mb int64) string {
		v, _ := splitMemoryInput(mb)
		return v
	},
	"memUnit": func(mb int64) string {
		_, u := splitMemoryInput(mb)
		return u
	},
}

func (s *Server) withCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if secFetch := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); secFetch != "" {
				switch secFetch {
				case "same-origin", "same-site", "none":
				default:
					rejectCSRF(w, r, "cross-site request blocked")
					return
				}
			}
			if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
				if strings.EqualFold(origin, "null") {
					rejectCSRF(w, r, "cross-origin request blocked")
					return
				}
				u, err := url.Parse(origin)
				if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
					rejectCSRF(w, r, "cross-origin request blocked")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func rejectCSRF(w http.ResponseWriter, r *http.Request, msg string) {
	if wantsJSON(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": msg})
		return
	}
	http.Error(w, msg, http.StatusForbidden)
}

func mustParseTemplates() map[string]*template.Template {
	pages := []string{
		"login.html",
		"setup.html",
		"dashboard.html",
		"instance_new.html",
		"instance_detail.html",
		"backups.html",
		"network.html",
		"settings.html",
		"traces.html",
	}
	out := make(map[string]*template.Template, len(pages))
	for _, p := range pages {
		tmpl, err := template.New("layout.html").Funcs(templateFuncs).ParseFS(embeddedFS, "templates/layout.html", "templates/"+p)
		if err != nil {
			panic(fmt.Sprintf("parse web template %s: %v", p, err))
		}
		out[p] = tmpl
	}
	return out
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.Handle("GET /static/", s.assets)

	s.mux.HandleFunc("GET /login", s.handleLoginGet)
	s.mux.HandleFunc("POST /login", s.handleLoginPost)
	s.mux.HandleFunc("POST /logout", s.handleLogoutPost)

	s.mux.HandleFunc("GET /setup", s.handleSetupGet)
	s.mux.HandleFunc("POST /setup", s.handleSetupPost)
	s.mux.HandleFunc("POST /setup/provision", s.handleSetupProvisionPost)
	s.mux.HandleFunc("GET /setup/provision/stream", s.handleSetupProvisionStream)
	s.mux.HandleFunc("POST /setup/complete", s.handleSetupCompletePost)

	s.mux.HandleFunc("GET /{$}", s.handleDashboard)
	s.mux.HandleFunc("GET /events", s.handleEventsSSE)

	s.mux.HandleFunc("GET /instances/new", s.handleInstanceNewGet)
	s.mux.HandleFunc("POST /instances", s.handleInstanceCreatePost)
	s.mux.HandleFunc("GET /instances/{id}", s.handleInstanceDetail)
	s.mux.HandleFunc("POST /instances/{id}/resources", s.handleInstanceResources)
	s.mux.HandleFunc("POST /instances/{id}/config", s.handleInstanceConfigPost)
	s.mux.HandleFunc("GET /instances/{id}/logs", s.handleInstanceLogsSSE)
	s.mux.HandleFunc("POST /instances/{id}/import-world", s.handleInstanceImportWorldPost)
	s.mux.HandleFunc("POST /instances/{id}/mods", s.handleInstanceUploadModPost)
	s.mux.HandleFunc("POST /instances/{id}/players/override", s.handleInstancePlayerOverridePost)
	s.mux.HandleFunc("POST /instances/{id}/start", s.handleInstanceStartPost)
	s.mux.HandleFunc("POST /instances/{id}/stop", s.handleInstanceStopPost)
	s.mux.HandleFunc("POST /instances/{id}/restart", s.handleInstanceRestartPost)
	s.mux.HandleFunc("POST /instances/{id}/backup", s.handleInstanceBackupPost)
	s.mux.HandleFunc("POST /instances/{id}/update", s.handleInstanceUpdatePost)
	s.mux.HandleFunc("POST /instances/{id}/delete", s.handleInstanceDeletePost)

	s.mux.HandleFunc("GET /backups", s.handleBackupsGet)
	s.mux.HandleFunc("POST /backups/create", s.handleBackupCreatePost)
	s.mux.HandleFunc("GET /backups/{id}/download", s.handleBackupDownloadGet)
	s.mux.HandleFunc("POST /backups/{id}/restore", s.handleBackupRestorePost)
	s.mux.HandleFunc("POST /backups/{id}/delete", s.handleBackupDeletePost)

	s.mux.HandleFunc("GET /network", s.handleNetworkGet)
	s.mux.HandleFunc("POST /network/doctor", s.handleNetworkDoctorPost)
	s.mux.HandleFunc("POST /network/probe", s.handleNetworkProbePost)
	s.mux.HandleFunc("POST /network/provision", s.handleNetworkProvisionPost)
	s.mux.HandleFunc("GET /network/provision/stream", s.handleSetupProvisionStream)
	s.mux.HandleFunc("POST /network/playit", s.handleNetworkPlayitPost)
	s.mux.HandleFunc("POST /network/tailscale", s.handleNetworkTailscalePost)

	s.mux.HandleFunc("GET /settings", s.handleSettingsGet)
	s.mux.HandleFunc("POST /settings", s.handleSettingsPost)
	s.mux.HandleFunc("POST /settings/mcp", s.handleSettingsMCPPost)
	s.mux.HandleFunc("POST /settings/mcp/token", s.handleSettingsMCPTokenPost)
	s.mux.HandleFunc("POST /settings/mcp/skills", s.handleSettingsMCPSkillsPost)
	s.mux.HandleFunc("POST /settings/export", s.handleSettingsExportPost)
	s.mux.HandleFunc("POST /settings/import", s.handleSettingsImportPost)
	s.mux.HandleFunc("POST /settings/self-update", s.handleSettingsSelfUpdatePost)

	s.mux.HandleFunc("GET /traces", s.handleTracesGet)
	s.mux.HandleFunc("GET /traces/stream", s.handleTracesStreamSSE)
	s.mux.HandleFunc("POST /traces/verbose", s.handleTracesVerbosePost)
	s.mux.HandleFunc("POST /traces/clear", s.handleTracesClearPost)
}

// Handler returns the root http.Handler for testing or embedding.
func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if s.deps.MCP == nil {
		http.NotFound(w, r)
		return
	}
	s.deps.MCP.ServeHTTP(w, r)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "ok",
		"service": "realmkeep",
		"version": s.version,
		"time":    time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleIndexNoService(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>realmkeep</title></head>
<body>
  <h1>realmkeep daemon</h1>
  <p>Service not configured. Health check: <a href="/healthz">/healthz</a></p>
</body>
</html>
`))
}

// ListenAndServe runs the HTTP server until ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.addr,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

type basePageData struct {
	Version       string
	Nav           string
	Authenticated bool
	FlashError    string
	FlashSuccess  string
}

func (s *Server) baseData(r *http.Request, nav string, authenticated bool) basePageData {
	return basePageData{
		Version:       s.version,
		Nav:           nav,
		Authenticated: authenticated,
		FlashError:    r.URL.Query().Get("err"),
		FlashSuccess:  r.URL.Query().Get("msg"),
	}
}

func (s *Server) render(w http.ResponseWriter, status int, page string, data any) {
	tmpl, ok := s.templates[page]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "layout.html", data); err != nil {
		http.Error(w, fmt.Sprintf("render template: %v", err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func wantsJSON(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return true
	}
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html")
}

func webActor() core.Actor {
	return core.Actor{
		Type: core.ActorWeb,
		ID:   "admin",
	}
}

func (s *Server) resolveHost(ctx context.Context) (*core.Host, error) {
	if s.svc == nil {
		return nil, core.ErrNotFound
	}
	if strings.TrimSpace(s.deps.HostID) != "" {
		h, err := s.svc.Store().GetHost(ctx, s.deps.HostID)
		if err == nil {
			return h, nil
		}
		if !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
	}
	hosts, err := s.svc.ListHosts(ctx)
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, core.ErrNotFound
	}
	h := hosts[0]
	return &h, nil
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

func (s *Server) catalog() core.CatalogProvider {
	return s.deps.Catalog
}

func (s *Server) currentBotStatus() *BotStatus {
	if s.deps.BotStatusFunc == nil {
		return nil
	}
	st := s.deps.BotStatusFunc()
	return &st
}

func statDiskUsage(path string) (totalBytes, freeBytes uint64, err error) {
	if strings.TrimSpace(path) == "" {
		return 0, 0, errors.New("empty path")
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Blocks * bsize, st.Bavail * bsize, nil
}
