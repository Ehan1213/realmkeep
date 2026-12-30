package web

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

type portRowView struct {
	Port         core.PortAllocation
	InstanceSlug string
}

type networkPageData struct {
	basePageData
	Ports           []portRowView
	DoctorReport    *core.DoctorReport
	ProbeResult     string
	ProbeReachable  bool
	ProvisionRunID  string
	ProvisionDone   bool
	ProvisionOutput string
}

func (s *Server) handleNetworkGet(w http.ResponseWriter, r *http.Request) {
	data := s.buildNetworkData(r)
	s.render(w, http.StatusOK, "network.html", data)
}

func (s *Server) buildNetworkData(r *http.Request) networkPageData {
	ctx := r.Context()
	data := networkPageData{
		basePageData: s.baseData(r, "network", true),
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
	host := strings.TrimSpace(r.FormValue("host"))
	if host == "" {
		host = strings.TrimSpace(s.getSettingValue(ctx, "network.ddns_domain"))
	}
	if host == "" {
		host = "127.0.0.1"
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
