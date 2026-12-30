package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

type instanceCardView struct {
	Instance  core.Instance
	Info      *core.ContainerInfo
	Stats     *core.ContainerStats
	Players   *core.PlayerStatus
	Diagnosis *core.CrashDiagnosis
}

type dashboardPageData struct {
	basePageData
	Host            *core.Host
	HostProfile     *core.HostProfile
	DoctorReport    *core.DoctorReport
	Instances       []instanceCardView
	RAMReservedMB   int64
	RAMTotalMB      int64
	UsableRAMMB     int64
	RAMPercent      int
	DataPath        string
	DataDiskSummary string
	DataDiskPercent int
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	data := dashboardPageData{
		basePageData:    s.baseData(r, "dashboard", true),
		DataPath:        "/srv/realmkeep/games",
		DataDiskSummary: "—",
	}

	host, err := s.resolveHost(ctx)
	if err == nil && host != nil {
		data.Host = host
		data.RAMTotalMB = host.RAMTotalMB
		if host.DataPath != "" {
			data.DataPath = host.DataPath
		}
		if host.ProfileJSON != "" && host.ProfileJSON != "{}" {
			var hp core.HostProfile
			if json.Unmarshal([]byte(host.ProfileJSON), &hp) == nil {
				data.HostProfile = &hp
			}
		}
		if s.deps.Profiler != nil && host.RAMTotalMB > 0 {
			if rec, recErr := s.deps.Profiler.Recommend(&core.HostProfile{
				Hostname:    host.Hostname,
				OSVersion:   host.OSVersion,
				CPUModel:    host.CPUModel,
				CPUCores:    host.CPUCores,
				RAMTotalMB:  host.RAMTotalMB,
				SwapTotalMB: host.SwapTotalMB,
			}); recErr == nil && rec != nil {
				data.UsableRAMMB = rec.UsableGameRAMMB
			}
		}
		if data.UsableRAMMB == 0 && host.RAMTotalMB > 0 {
			reserve := int64(2048)
			if host.RAMTotalMB <= 8192 {
				reserve = 1536
			}
			if host.RAMTotalMB > reserve {
				data.UsableRAMMB = host.RAMTotalMB - reserve
			}
		}

		if total, free, dErr := statDiskUsage(data.DataPath); dErr == nil && total > 0 {
			usedPct := int(((float64(total) - float64(free)) / float64(total)) * 100.0)
			if usedPct < 0 {
				usedPct = 0
			}
			if usedPct > 100 {
				usedPct = 100
			}
			data.DataDiskPercent = usedPct
			data.DataDiskSummary = fmt.Sprintf("%d%% used (%d GiB free / %d GiB total)",
				usedPct, free/(1024*1024*1024), total/(1024*1024*1024))
		}
	}

	s.mu.RLock()
	data.DoctorReport = s.lastDoctor
	s.mu.RUnlock()
	if data.DoctorReport == nil && s.deps.Doctor != nil && host != nil {
		if rep, dErr := s.deps.Doctor.Run(ctx, host.ID); dErr == nil {
			s.mu.Lock()
			s.lastDoctor = rep
			s.mu.Unlock()
			data.DoctorReport = rep
		}
	}

	hostID := ""
	if host != nil {
		hostID = host.ID
	}
	instances, err := s.svc.ListInstances(ctx, hostID)
	if err == nil {
		for _, inst := range instances {
			card := instanceCardView{
				Instance:  inst,
				Diagnosis: parseDiagnosisJSON(inst.LastDiagnosisJSON),
			}
			if _, info, stats, players, stErr := s.svc.GetInstanceStatus(ctx, inst.ID); stErr == nil {
				card.Info = info
				card.Stats = stats
				card.Players = players
			}
			if inst.Status == core.StatusRunning || inst.Status == core.StatusStarting {
				data.RAMReservedMB += inst.RAMReservationMB
			}
			data.Instances = append(data.Instances, card)
		}
	}

	if data.RAMTotalMB > 0 {
		pct := int((float64(data.RAMReservedMB) / float64(data.RAMTotalMB)) * 100.0)
		if pct > 100 {
			pct = 100
		}
		data.RAMPercent = pct
	}

	s.render(w, http.StatusOK, "dashboard.html", data)
}

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	emit := func() {
		payload := s.buildEventsSnapshot(r.Context())
		raw, err := json.Marshal(payload)
		if err != nil {
			return
		}
		writeSSEEvent(w, "status", string(raw))
		if ok {
			flusher.Flush()
		}
	}

	emit()

	ticker := time.NewTicker(s.deps.EventTickEvery)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			emit()
		}
	}
}

type sseInstanceSummary struct {
	ID               string              `json:"id"`
	Slug             string              `json:"slug"`
	Status           core.InstanceStatus `json:"status"`
	OnlinePlayers    int                 `json:"online_players"`
	MaxPlayers       int                 `json:"max_players"`
	RAMReservationMB int64               `json:"ram_reservation_mb"`
	UpdateAvailable  bool                `json:"update_available"`
}

type sseStatusPayload struct {
	HostID      string               `json:"host_id,omitempty"`
	RAMUsedMB   int64                `json:"ram_used_mb"`
	RAMTotalMB  int64                `json:"ram_total_mb"`
	UsableRAMMB int64                `json:"usable_ram_mb"`
	Instances   []sseInstanceSummary `json:"instances"`
	Timestamp   string               `json:"timestamp"`
}

func (s *Server) buildEventsSnapshot(ctx context.Context) sseStatusPayload {
	out := sseStatusPayload{
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	host, err := s.resolveHost(ctx)
	hostID := ""
	if err == nil && host != nil {
		hostID = host.ID
		out.HostID = host.ID
		out.RAMTotalMB = host.RAMTotalMB
	}
	instances, err := s.svc.ListInstances(ctx, hostID)
	if err != nil {
		return out
	}
	for _, inst := range instances {
		item := sseInstanceSummary{
			ID:               inst.ID,
			Slug:             inst.Slug,
			Status:           inst.Status,
			RAMReservationMB: inst.RAMReservationMB,
			UpdateAvailable:  inst.UpdateAvailable,
		}
		if inst.Status == core.StatusRunning || inst.Status == core.StatusStarting {
			out.RAMUsedMB += inst.RAMReservationMB
		}
		if _, _, _, players, stErr := s.svc.GetInstanceStatus(ctx, inst.ID); stErr == nil && players != nil {
			item.OnlinePlayers = players.Online
			item.MaxPlayers = players.Max
		}
		out.Instances = append(out.Instances, item)
	}
	return out
}

func parseDiagnosisJSON(raw string) *core.CrashDiagnosis {
	if raw == "" || raw == "{}" {
		return nil
	}
	var diag core.CrashDiagnosis
	if err := json.Unmarshal([]byte(raw), &diag); err != nil || diag.Code == "" {
		return nil
	}
	return &diag
}
