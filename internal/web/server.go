package web

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// Server hosts the embedded HTMX + SSE Web UI and health endpoints.
// Full UI views and auth land in Phase 3.
type Server struct {
	addr    string
	version string
	svc     *core.Service
	mux     *http.ServeMux
}

// NewServer creates the embedded HTTP server bound to addr.
func NewServer(addr, version string, svc *core.Service) *Server {
	s := &Server{
		addr:    addr,
		version: version,
		svc:     svc,
		mux:     http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /", s.handleIndex)
}

// Handler returns the root http.Handler for testing or embedding.
func (s *Server) Handler() http.Handler {
	return s.mux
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

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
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
  <p>Phase 0 foundation active. Embedded HTMX/SSE control panel arrives in Phase 3.</p>
  <p>Health check: <a href="/healthz">/healthz</a></p>
</body>
</html>
`))
}

// ListenAndServe runs the HTTP server until ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.addr,
		Handler:           s.mux,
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
