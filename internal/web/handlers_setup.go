package web

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
)

type setupPageData struct {
	basePageData
	Step                int
	Profile             *core.HostProfile
	Recommendation      *core.ProfileRecommendation
	HostName            string
	DataPath            string
	BackupPath          string
	DDNSDomain          string
	TailscaleEnabled    bool
	TailscaleIP         string
	TailscaleAuthKeySet bool
	ProvisionRunID      string
	ProvisionDone       bool
	ProvisionOutput     string
}

const maxProvisionRuns = 16

type provisionStream struct {
	mu        sync.Mutex
	createdAt time.Time
	lines     []string
	partial   string
	done      bool
	errMsg    string
	notify    chan struct{}
}

func newProvisionStream() *provisionStream {
	return &provisionStream{
		createdAt: time.Now().UTC(),
		notify:    make(chan struct{}),
	}
}

func (ps *provisionStream) isDone() bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.done
}

func (ps *provisionStream) Write(p []byte) (int, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	ps.partial += string(p)
	changed := false
	for {
		idx := strings.IndexByte(ps.partial, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(ps.partial[:idx], "\r")
		ps.partial = ps.partial[idx+1:]
		ps.lines = append(ps.lines, line)
		changed = true
	}
	if changed {
		close(ps.notify)
		ps.notify = make(chan struct{})
	}
	return len(p), nil
}

func (ps *provisionStream) finish(err error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if strings.TrimSpace(ps.partial) != "" {
		ps.lines = append(ps.lines, strings.TrimRight(ps.partial, "\r"))
		ps.partial = ""
	}
	ps.done = true
	if err != nil {
		ps.errMsg = err.Error()
		ps.lines = append(ps.lines, "ERROR: "+err.Error())
	}
	close(ps.notify)
	ps.notify = make(chan struct{})
}

func (ps *provisionStream) snapshot() (lines []string, done bool, errMsg string, waitCh chan struct{}) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	cp := append([]string(nil), ps.lines...)
	return cp, ps.done, ps.errMsg, ps.notify
}

func (s *Server) handleSetupGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hasPass := s.hasAdminPassword(ctx)
	if hasPass && s.getSettingValue(ctx, settingSetupCompleted) == "true" && r.URL.Query().Get("step") == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	step := 1
	if hasPass {
		step = 2
		if rawStep := r.URL.Query().Get("step"); rawStep != "" {
			if n, err := strconv.Atoi(rawStep); err == nil && n >= 1 && n <= 4 {
				step = n
			}
		}
	}

	data := s.buildSetupData(ctx, r, step)
	s.render(w, http.StatusOK, "setup.html", data)
}

func (s *Server) buildSetupData(ctx context.Context, r *http.Request, step int) setupPageData {
	data := setupPageData{
		basePageData: s.baseData(r, "setup", s.isAuthenticated(r)),
		Step:         step,
		HostName:     "realmkeep-host",
		DataPath:     "/srv/realmkeep/games",
		BackupPath:   "/srv/realmkeep/backups",
	}

	host, hostErr := s.resolveHost(ctx)
	if hostErr == nil && host != nil {
		if host.Name != "" {
			data.HostName = host.Name
		}
		if host.DataPath != "" {
			data.DataPath = host.DataPath
		}
		if host.BackupPath != "" {
			data.BackupPath = host.BackupPath
		}
		if host.ProfileJSON != "" && host.ProfileJSON != "{}" {
			var p core.HostProfile
			if json.Unmarshal([]byte(host.ProfileJSON), &p) == nil {
				data.Profile = &p
			}
		}
	}

	if step == 2 {
		hostID := s.targetHostID(ctx)
		if prof, rec, err := s.svc.ProfileHost(ctx, webActor(), hostID); err == nil {
			data.Profile = prof
			data.Recommendation = rec
			if hostErr != nil || host == nil {
				if prof.Hostname != "" {
					data.HostName = prof.Hostname
				}
				if rec.DataPath != "" {
					data.DataPath = rec.DataPath
				}
				if rec.BackupPath != "" {
					data.BackupPath = rec.BackupPath
				}
			}
		} else if s.deps.Profiler != nil {
			if prof, pErr := s.deps.Profiler.Profile(ctx); pErr == nil {
				data.Profile = prof
				if rec, rErr := s.deps.Profiler.Recommend(prof); rErr == nil {
					data.Recommendation = rec
					if hostErr != nil || host == nil {
						if prof.Hostname != "" {
							data.HostName = prof.Hostname
						}
						data.DataPath = rec.DataPath
						data.BackupPath = rec.BackupPath
					}
				}
			}
		}
	}

	if step == 3 {
		data.DDNSDomain = s.getSettingValue(ctx, "network.ddns_domain")
		data.TailscaleEnabled = strings.EqualFold(s.getSettingValue(ctx, "network.tailscale_enabled"), "true")
		data.TailscaleIP = s.getSettingValue(ctx, "network.tailscale_ip")
		data.TailscaleAuthKeySet = strings.TrimSpace(s.getSettingValue(ctx, "network.tailscale_auth_key")) != ""
	}

	if runID := r.URL.Query().Get("run"); runID != "" {
		data.ProvisionRunID = runID
		if ps := s.getProvisionStream(runID); ps != nil {
			lines, done, _, _ := ps.snapshot()
			data.ProvisionDone = done
			data.ProvisionOutput = strings.Join(lines, "\n")
		}
	}
	return data
}

func (s *Server) handleSetupPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		data := s.buildSetupData(ctx, r, 1)
		data.FlashError = "Invalid form submission"
		s.render(w, http.StatusBadRequest, "setup.html", data)
		return
	}

	step := 1
	if s.hasAdminPassword(ctx) {
		if raw := r.FormValue("step"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 4 {
				step = n
			}
		} else {
			step = 2
		}
	}

	switch step {
	case 1:
		password := r.FormValue("password")
		confirm := r.FormValue("confirm_password")
		if strings.TrimSpace(password) == "" {
			data := s.buildSetupData(ctx, r, 1)
			data.FlashError = "Password is required"
			s.render(w, http.StatusBadRequest, "setup.html", data)
			return
		}
		if password != confirm {
			data := s.buildSetupData(ctx, r, 1)
			data.FlashError = "Passwords do not match"
			s.render(w, http.StatusBadRequest, "setup.html", data)
			return
		}
		if err := s.setAdminPassword(ctx, password); err != nil {
			data := s.buildSetupData(ctx, r, 1)
			data.FlashError = err.Error()
			s.render(w, http.StatusInternalServerError, "setup.html", data)
			return
		}
		if err := s.issueSessionCookie(w, r); err != nil {
			data := s.buildSetupData(ctx, r, 1)
			data.FlashError = err.Error()
			s.render(w, http.StatusInternalServerError, "setup.html", data)
			return
		}
		http.Redirect(w, r, "/setup?step=2", http.StatusSeeOther)

	case 2:
		hostID := s.targetHostID(ctx)
		host, err := s.resolveHost(ctx)
		if err != nil || host == nil {
			host = &core.Host{
				ID:      hostID,
				IsLocal: true,
			}
		}
		if name := strings.TrimSpace(r.FormValue("host_name")); name != "" {
			host.Name = name
		} else if host.Name == "" {
			host.Name = hostID
		}
		if dp := strings.TrimSpace(r.FormValue("data_path")); dp != "" {
			host.DataPath = dp
		}
		if bp := strings.TrimSpace(r.FormValue("backup_path")); bp != "" {
			host.BackupPath = bp
		}
		if err := s.svc.RegisterHost(ctx, webActor(), host); err != nil {
			data := s.buildSetupData(ctx, r, 2)
			data.FlashError = err.Error()
			s.render(w, http.StatusBadRequest, "setup.html", data)
			return
		}
		http.Redirect(w, r, "/setup?step=3", http.StatusSeeOther)

	case 3:
		ddns := strings.TrimSpace(r.FormValue("ddns_domain"))
		tsEnabled := "false"
		if strings.EqualFold(r.FormValue("tailscale_enabled"), "true") || r.FormValue("tailscale_enabled") == "on" {
			tsEnabled = "true"
		}
		tsIP := strings.TrimSpace(r.FormValue("tailscale_ip"))
		tsAuthKey := strings.TrimSpace(r.FormValue("tailscale_auth_key"))

		settings := []core.Setting{
			{Key: "network.ddns_domain", Value: ddns},
			{Key: "network.tailscale_enabled", Value: tsEnabled},
			{Key: "network.tailscale_ip", Value: tsIP},
		}
		if tsAuthKey != "" && tsAuthKey != config.RedactedPlaceholder {
			settings = append(settings, core.Setting{
				Key:       "network.tailscale_auth_key",
				Value:     tsAuthKey,
				Encrypted: true,
			})
		}

		for _, item := range settings {
			if err := s.svc.SetSetting(ctx, webActor(), item); err != nil {
				data := s.buildSetupData(ctx, r, 3)
				data.FlashError = err.Error()
				s.render(w, http.StatusInternalServerError, "setup.html", data)
				return
			}
		}
		http.Redirect(w, r, "/setup?step=4", http.StatusSeeOther)

	default:
		http.Redirect(w, r, "/setup?step=4", http.StatusSeeOther)
	}
}

func (s *Server) startProvisionRun(ctx context.Context) (string, *provisionStream) {
	hostID := s.targetHostID(ctx)
	host, err := s.resolveHost(ctx)
	if errors.Is(err, core.ErrNotFound) {
		host = &core.Host{
			ID:      hostID,
			Name:    hostID,
			IsLocal: true,
		}
		_ = s.svc.RegisterHost(ctx, webActor(), host)
	}

	extraVars := s.buildProvisionExtraVars(ctx, hostID, host)

	runID := randomRunID()
	ps := newProvisionStream()
	s.mu.Lock()
	s.provisionRuns[runID] = ps
	s.pruneProvisionRunsLocked()
	s.mu.Unlock()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		provCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()

		var buf bytes.Buffer
		mw := io.MultiWriter(ps, &buf)
		res, err := s.svc.ProvisionHost(provCtx, webActor(), core.ProvisionRequest{
			HostID:    hostID,
			Playbook:  "site.yml",
			ExtraVars: extraVars,
		}, mw)
		if err == nil && res != nil && !res.Succeeded {
			err = fmt.Errorf("provisioning finished with %d failure(s)", res.Failed)
		} else if err == nil && res != nil {
			_, _ = fmt.Fprintf(ps, "Provisioning completed: changed=%d failed=%d", res.Changed, res.Failed)
			if rep, docErr := s.svc.RunDoctor(provCtx, webActor(), hostID); docErr == nil && rep != nil {
				s.mu.Lock()
				s.lastDoctor = rep
				s.mu.Unlock()
			}
		}
		ps.finish(err)
	}()

	select {
	case <-doneCh:
	case <-time.After(150 * time.Millisecond):
	}
	return runID, ps
}

func (s *Server) buildProvisionExtraVars(ctx context.Context, hostID string, host *core.Host) map[string]any {
	extraVars := make(map[string]any)

	if host != nil {
		if dp := strings.TrimSpace(host.DataPath); dp != "" {
			extraVars["realmkeep_data_path"] = dp
		}
		if bp := strings.TrimSpace(host.BackupPath); bp != "" {
			extraVars["realmkeep_backup_path"] = bp
		}
	}

	if webPort := parseWebListenPort(s.addr); webPort > 0 {
		extraVars["realmkeep_web_port"] = webPort
	}

	allowedPorts := make([]map[string]any, 0)
	if s.svc != nil && s.svc.Store() != nil {
		if ports, err := s.svc.Store().ListPorts(ctx, hostID); err == nil {
			for _, p := range ports {
				bindAddr := strings.TrimSpace(p.BindAddr)
				if bindAddr == "127.0.0.1" || bindAddr == "::1" || p.HostPort <= 0 {
					continue
				}
				proto := strings.ToLower(strings.TrimSpace(p.Protocol))
				if proto == "" {
					proto = "tcp"
				}
				allowedPorts = append(allowedPorts, map[string]any{
					"port":    p.HostPort,
					"proto":   proto,
					"comment": p.Purpose,
				})
			}
		}
	}
	extraVars["realmkeep_allowed_ports"] = allowedPorts

	extraVars["realmkeep_enable_tailscale"] = strings.EqualFold(strings.TrimSpace(s.getSettingValue(ctx, "network.tailscale_enabled")), "true")
	if tsAuthKey := strings.TrimSpace(s.getSettingValue(ctx, "network.tailscale_auth_key")); tsAuthKey != "" && tsAuthKey != config.RedactedPlaceholder {
		extraVars["realmkeep_tailscale_auth_key"] = tsAuthKey
	}
	extraVars["realmkeep_ddns_domain"] = strings.TrimSpace(s.getSettingValue(ctx, "network.ddns_domain"))

	return extraVars
}

func parseWebListenPort(addr string) int {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return 8080
	}
	_, portStr, err := net.SplitHostPort(trimmed)
	if err != nil {
		return 8080
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return 8080
	}
	return port
}

func (s *Server) handleSetupProvisionPost(w http.ResponseWriter, r *http.Request) {
	runID, ps := s.startProvisionRun(r.Context())

	if wantsJSON(r) {
		lines, done, errMsg, _ := ps.snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"run_id": runID,
			"done":   done,
			"error":  errMsg,
			"lines":  lines,
		})
		return
	}

	http.Redirect(w, r, "/setup?step=4&run="+runID, http.StatusSeeOther)
}

func (s *Server) handleSetupProvisionStream(w http.ResponseWriter, r *http.Request) {
	runID := r.URL.Query().Get("run")
	ps := s.getProvisionStream(runID)
	if ps == nil {
		http.NotFound(w, r)
		return
	}

	flusher, ok := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	if ok {
		flusher.Flush()
	}

	sent := 0
	for {
		lines, done, errMsg, waitCh := ps.snapshot()
		for sent < len(lines) {
			writeSSEEvent(w, "output", lines[sent])
			sent++
		}
		if ok {
			flusher.Flush()
		}
		if done {
			payload := "ok"
			if errMsg != "" {
				payload = errMsg
			}
			writeSSEEvent(w, "done", payload)
			if ok {
				flusher.Flush()
			}
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-waitCh:
		}
	}
}

func (s *Server) handleSetupCompletePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := s.svc.SetSetting(ctx, webActor(), core.Setting{
		Key:   settingSetupCompleted,
		Value: "true",
	}); err != nil {
		data := s.buildSetupData(ctx, r, 4)
		data.FlashError = err.Error()
		s.render(w, http.StatusInternalServerError, "setup.html", data)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) targetHostID(ctx context.Context) string {
	if strings.TrimSpace(s.deps.HostID) != "" {
		return s.deps.HostID
	}
	if h, err := s.resolveHost(ctx); err == nil && h != nil && h.ID != "" {
		return h.ID
	}
	return defaultHostID
}

func (s *Server) pruneProvisionRunsLocked() {
	if len(s.provisionRuns) <= maxProvisionRuns {
		return
	}
	type entry struct {
		id        string
		createdAt time.Time
	}
	completed := make([]entry, 0, len(s.provisionRuns))
	for id, ps := range s.provisionRuns {
		if ps.isDone() {
			completed = append(completed, entry{id: id, createdAt: ps.createdAt})
		}
	}
	sort.Slice(completed, func(i, j int) bool {
		return completed[i].createdAt.Before(completed[j].createdAt)
	})
	for _, e := range completed {
		if len(s.provisionRuns) <= maxProvisionRuns {
			break
		}
		delete(s.provisionRuns, e.id)
	}
}

func (s *Server) getProvisionStream(runID string) *provisionStream {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.provisionRuns[runID]
}

func randomRunID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func writeSSEEvent(w io.Writer, event, data string) {
	if event != "" {
		_, _ = fmt.Fprintf(w, "event: %s\n", event)
	}
	scanner := bufio.NewScanner(strings.NewReader(data))
	wroteLine := false
	for scanner.Scan() {
		wroteLine = true
		_, _ = fmt.Fprintf(w, "data: %s\n", scanner.Text())
	}
	if !wroteLine {
		_, _ = io.WriteString(w, "data: \n")
	}
	_, _ = io.WriteString(w, "\n")
}
