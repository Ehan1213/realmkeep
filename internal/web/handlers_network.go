package web

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/config"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/tunnel"
)

type portRowView struct {
	Port         core.PortAllocation
	InstanceSlug string
}

type networkPageData struct {
	basePageData
	Ports               []portRowView
	DoctorReport        *core.DoctorReport
	ProbeResult         string
	ProbeReachable      bool
	ProvisionRunID      string
	ProvisionDone       bool
	ProvisionOutput     string
	DDNSDomain          string
	TailscaleEnabled    bool
	TailscaleIP         string
	TailscaleAuthKeySet bool
	PlayitAvailable     bool
	PlayitEnabled       bool
	PlayitStatus        tunnel.PlayitStatus
}

func (s *Server) handleNetworkGet(w http.ResponseWriter, r *http.Request) {
	data := s.buildNetworkData(r)
	s.render(w, http.StatusOK, "network.html", data)
}

func (s *Server) buildNetworkData(r *http.Request) networkPageData {
	ctx := r.Context()
	data := networkPageData{
		basePageData:        s.baseData(r, "network", true),
		DDNSDomain:          s.getSettingValue(ctx, "network.ddns_domain"),
		TailscaleEnabled:    strings.EqualFold(s.getSettingValue(ctx, "network.tailscale_enabled"), "true"),
		TailscaleIP:         s.getSettingValue(ctx, "network.tailscale_ip"),
		TailscaleAuthKeySet: strings.TrimSpace(s.getSettingValue(ctx, "network.tailscale_auth_key")) != "",
		PlayitAvailable:     s.deps.Playit != nil,
		PlayitEnabled:       strings.EqualFold(s.getSettingValue(ctx, "network.playit_enabled"), "true"),
	}
	if s.deps.Playit != nil {
		data.PlayitStatus = s.deps.Playit.Status(ctx)
		if data.PlayitStatus.Running {
			data.PlayitEnabled = true
		}
	}

	s.mu.RLock()
	data.DoctorReport = s.lastDoctor
	s.mu.RUnlock()

	if runID := strings.TrimSpace(r.URL.Query().Get("run")); runID != "" {
		data.ProvisionRunID = runID
		if ps := s.getProvisionStream(runID); ps != nil {
			lines, done, _, _ := ps.snapshot()
			data.ProvisionDone = done
			data.ProvisionOutput = strings.Join(lines, "\n")
		}
	}

	hostID := s.targetHostID(ctx)
	instances, _ := s.svc.ListInstances(ctx, hostID)
	slugByID := make(map[string]string, len(instances))
	for _, inst := range instances {
		slugByID[inst.ID] = inst.Slug
	}

	ports, err := s.svc.Store().ListPorts(ctx, hostID)
	if err != nil {
		data.FlashError = err.Error()
		return data
	}
	for _, p := range ports {
		slug := slugByID[p.InstanceID]
		if slug == "" {
			slug = p.InstanceID
		}
		data.Ports = append(data.Ports, portRowView{
			Port:         p,
			InstanceSlug: slug,
		})
	}
	return data
}

func (s *Server) handleNetworkDoctorPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hostID := s.targetHostID(ctx)

	rep, err := s.svc.RunDoctor(ctx, webActor(), hostID)
	if err != nil && s.deps.Doctor != nil {
		rep, err = s.deps.Doctor.Run(ctx, hostID)
	}
	if err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		data := s.buildNetworkData(r)
		data.FlashError = err.Error()
		s.render(w, http.StatusUnprocessableEntity, "network.html", data)
		return
	}

	s.mu.Lock()
	s.lastDoctor = rep
	s.mu.Unlock()

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, rep)
		return
	}
	data := s.buildNetworkData(r)
	data.DoctorReport = rep
	data.FlashSuccess = fmt.Sprintf("Completed %d diagnostic check(s)", len(rep.Checks))
	s.render(w, http.StatusOK, "network.html", data)
}

func (s *Server) handleNetworkProbePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		data := s.buildNetworkData(r)
		data.FlashError = "Invalid probe form"
		s.render(w, http.StatusBadRequest, "network.html", data)
		return
	}

	port, err := strconv.Atoi(strings.TrimSpace(r.FormValue("port")))
	if err != nil || port <= 0 || port > 65535 {
		data := s.buildNetworkData(r)
		data.FlashError = "Invalid port number"
		s.render(w, http.StatusBadRequest, "network.html", data)
		return
	}
	proto := strings.ToLower(strings.TrimSpace(r.FormValue("protocol")))
	if proto == "" {
		proto = "tcp"
	}
	if proto != "tcp" && proto != "udp" {
		data := s.buildNetworkData(r)
		data.FlashError = "Protocol must be tcp or udp"
		s.render(w, http.StatusBadRequest, "network.html", data)
		return
	}
	host := strings.TrimSpace(r.FormValue("host"))
	if host == "" {
		host = s.defaultProbeHost(ctx)
	}

	var reachable bool
	if s.deps.PortProbeFunc != nil {
		reachable, err = s.deps.PortProbeFunc(ctx, host, port, proto)
	} else if proto == "tcp" {
		conn, dialErr := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 2*time.Second)
		if dialErr == nil {
			_ = conn.Close()
			reachable = true
		} else {
			err = dialErr
		}
	} else {
		err = fmt.Errorf("port probe adapter not configured for %s", proto)
	}

	if wantsJSON(r) {
		payload := map[string]any{
			"host":      host,
			"port":      port,
			"protocol":  proto,
			"reachable": reachable,
		}
		if err != nil {
			payload["error"] = err.Error()
		}
		writeJSON(w, http.StatusOK, payload)
		return
	}

	data := s.buildNetworkData(r)
	data.ProbeReachable = reachable
	if err != nil {
		data.ProbeResult = fmt.Sprintf("Port %d/%s on %s probe failed: %v", port, proto, host, err)
	} else if reachable {
		data.ProbeResult = fmt.Sprintf("Port %d/%s on %s is reachable.", port, proto, host)
	} else {
		data.ProbeResult = fmt.Sprintf("Port %d/%s on %s is unreachable.", port, proto, host)
	}
	s.render(w, http.StatusOK, "network.html", data)
}

func (s *Server) defaultProbeHost(ctx context.Context) string {
	if ip := strings.TrimSpace(s.getSettingValue(ctx, "network.public_ip")); ip != "" {
		return ip
	}
	if domain := strings.TrimSpace(s.getSettingValue(ctx, "network.ddns_domain")); domain != "" {
		return domain
	}
	return "127.0.0.1"
}

func (s *Server) handleNetworkProvisionPost(w http.ResponseWriter, r *http.Request) {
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

	http.Redirect(w, r, "/network?run="+runID, http.StatusSeeOther)
}

func (s *Server) handleNetworkPlayitPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		data := s.buildNetworkData(r)
		data.FlashError = "Invalid Playit.gg request"
		s.render(w, http.StatusBadRequest, "network.html", data)
		return
	}
	if s.deps.Playit == nil {
		data := s.buildNetworkData(r)
		data.FlashError = "Playit.gg tunnel manager is not configured on this server"
		s.render(w, http.StatusNotImplemented, "network.html", data)
		return
	}

	action := strings.ToLower(strings.TrimSpace(r.FormValue("action")))
	switch action {
	case "enable", "start":
		st, err := s.deps.Playit.Start(ctx)
		if err != nil {
			data := s.buildNetworkData(r)
			data.FlashError = "Failed to start Playit.gg tunnel: " + err.Error()
			s.render(w, http.StatusUnprocessableEntity, "network.html", data)
			return
		}
		_ = s.svc.SetSetting(ctx, webActor(), core.Setting{
			Key:   "network.playit_enabled",
			Value: "true",
		})
		msg := "Playit.gg tunnel enabled"
		if st.ClaimURL != "" {
			msg = "Playit.gg tunnel started — click the Claim link below to finish setup"
		}
		http.Redirect(w, r, "/network?msg="+url.QueryEscape(msg), http.StatusSeeOther)

	case "disable", "stop":
		if err := s.deps.Playit.Stop(ctx); err != nil {
			data := s.buildNetworkData(r)
			data.FlashError = "Failed to stop Playit.gg tunnel: " + err.Error()
			s.render(w, http.StatusUnprocessableEntity, "network.html", data)
			return
		}
		_ = s.svc.SetSetting(ctx, webActor(), core.Setting{
			Key:   "network.playit_enabled",
			Value: "false",
		})
		http.Redirect(w, r, "/network?msg="+url.QueryEscape("Playit.gg tunnel disabled"), http.StatusSeeOther)

	default:
		data := s.buildNetworkData(r)
		data.FlashError = "Unknown Playit.gg action"
		s.render(w, http.StatusBadRequest, "network.html", data)
	}
}

func (s *Server) handleNetworkTailscalePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		data := s.buildNetworkData(r)
		data.FlashError = "Invalid network settings form"
		s.render(w, http.StatusBadRequest, "network.html", data)
		return
	}

	ddns := strings.TrimSpace(r.FormValue("ddns_domain"))
	tsEnabled := "false"
	if parseFormBool(r.FormValue("tailscale_enabled")) {
		tsEnabled = "true"
	}
	tsIP := strings.TrimSpace(r.FormValue("tailscale_ip"))
	tsAuthKey := strings.TrimSpace(r.FormValue("tailscale_auth_key"))

	items := []core.Setting{
		{Key: "network.ddns_domain", Value: ddns},
		{Key: "network.tailscale_enabled", Value: tsEnabled},
		{Key: "network.tailscale_ip", Value: tsIP},
	}
	if tsAuthKey != "" && tsAuthKey != config.RedactedPlaceholder {
		items = append(items, core.Setting{
			Key:       "network.tailscale_auth_key",
			Value:     tsAuthKey,
			Encrypted: true,
		})
	}
	for _, item := range items {
		if err := s.svc.SetSetting(ctx, webActor(), item); err != nil {
			data := s.buildNetworkData(r)
			data.FlashError = err.Error()
			s.render(w, http.StatusInternalServerError, "network.html", data)
			return
		}
	}
	http.Redirect(w, r, "/network?msg="+url.QueryEscape("Remote access settings saved. Click Run Host Hardening to apply Tailscale."), http.StatusSeeOther)
}
