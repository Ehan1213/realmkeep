package web

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/Ehan1213/realmkeep/internal/core"
)

type instanceNewPageData struct {
	basePageData
	Games            []core.GameManifest
	SelectedGame     *core.GameManifest
	DefaultSlug      string
	RAMReservationMB int64
	RAMLimitMB       int64
	CPULimit         string
	BasicFields      []core.ConfigField
	AdvancedFields   []core.ConfigField
}

type configFieldValue struct {
	core.ConfigField
	Value string
}

type instanceDetailPageData struct {
	basePageData
	Instance           *core.Instance
	Info               *core.ContainerInfo
	Stats              *core.ContainerStats
	Players            *core.PlayerStatus
	Diagnosis          *core.CrashDiagnosis
	Ports              []core.PortAllocation
	Manifest           *core.GameManifest
	JoinNotes          string
	ShowPlayerOverride bool
	SupportsMods       bool
	ModDir             string
	InitialLogs        string
	ConfigFields       []configFieldValue
	RawConfig          string
	RawEnv             string
}

func (s *Server) handleInstanceNewGet(w http.ResponseWriter, r *http.Request) {
	data := s.buildInstanceNewData(r, r.URL.Query().Get("game"))
	s.render(w, http.StatusOK, "instance_new.html", data)
}

func (s *Server) buildInstanceNewData(r *http.Request, selectedID string) instanceNewPageData {
	data := instanceNewPageData{
		basePageData: s.baseData(r, "deploy", true),
		CPULimit:     "2.0",
	}
	cat := s.catalog()
	if cat == nil {
		data.FlashError = "Game catalog is not available"
		return data
	}

	games, err := cat.ListGames()
	if err != nil {
		data.FlashError = err.Error()
		return data
	}
	data.Games = games
	if len(games) == 0 {
		return data
	}

	var chosen core.GameManifest
	found := false
	for _, g := range games {
		if g.ID == selectedID {
			chosen = g
			found = true
			break
		}
	}
	if !found {
		chosen = games[0]
	}

	data.SelectedGame = &chosen
	data.DefaultSlug = chosen.ID + "-1"
	data.RAMReservationMB = chosen.RAMFormula.BaseMB
	if data.RAMReservationMB <= 0 {
		data.RAMReservationMB = 512
	}
	data.RAMLimitMB = chosen.RAMFormula.RecommendedMB
	if data.RAMLimitMB < data.RAMReservationMB {
		data.RAMLimitMB = data.RAMReservationMB
	}

	for _, f := range chosen.ConfigSchema {
		if f.Advanced {
			data.AdvancedFields = append(data.AdvancedFields, f)
		} else {
			data.BasicFields = append(data.BasicFields, f)
		}
	}
	return data
}

func (s *Server) handleInstanceCreatePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req core.DeployInstanceRequest
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON request"})
			return
		}
	} else {
		if err := r.ParseForm(); err != nil {
			data := s.buildInstanceNewData(r, "")
			data.FlashError = "Invalid form submission"
			s.render(w, http.StatusBadRequest, "instance_new.html", data)
			return
		}

		gameID := strings.TrimSpace(r.FormValue("game_id"))
		req = core.DeployInstanceRequest{
			HostID:           strings.TrimSpace(r.FormValue("host_id")),
			Slug:             strings.TrimSpace(r.FormValue("slug")),
			GameID:           gameID,
			DisplayName:      strings.TrimSpace(r.FormValue("display_name")),
			AutoStart:        parseFormBool(r.FormValue("auto_start")),
			StartAfterDeploy: parseFormBool(r.FormValue("start_after_deploy")),
			Config:           make(map[string]string),
			Env:              make(map[string]string),
			PortOverrides:    make(map[string]int),
		}
		if v, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("ram_reservation_mb")), 10, 64); err == nil {
			req.RAMReservationMB = v
		}
		if v, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("ram_limit_mb")), 10, 64); err == nil {
			req.RAMLimitMB = v
		}
		if v, err := strconv.ParseFloat(strings.TrimSpace(r.FormValue("cpu_limit")), 64); err == nil {
			req.CPULimit = v
		}
		if v, err := strconv.Atoi(strings.TrimSpace(r.FormValue("idle_timeout_min"))); err == nil {
			req.IdleTimeoutMin = v
		}

		for k, vals := range r.PostForm {
			if len(vals) == 0 {
				continue
			}
			val := vals[0]
			switch {
			case strings.HasPrefix(k, "cfg_"):
				req.Config[strings.TrimPrefix(k, "cfg_")] = val
			case strings.HasPrefix(k, "env_"):
				req.Env[strings.TrimPrefix(k, "env_")] = val
			case strings.HasPrefix(k, "port_"):
				purpose := strings.TrimPrefix(k, "port_")
				if p, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && p > 0 {
					req.PortOverrides[purpose] = p
				}
			}
		}
	}

	if req.HostID == "" {
		req.HostID = s.targetHostID(ctx)
	}

	inst, _, err := s.svc.DeployInstance(ctx, webActor(), req)
	if err != nil {
		if wantsJSON(r) {
			status := http.StatusBadRequest
			if errors.Is(err, core.ErrConflict) {
				status = http.StatusConflict
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		data := s.buildInstanceNewData(r, req.GameID)
		data.FlashError = err.Error()
		s.render(w, http.StatusBadRequest, "instance_new.html", data)
		return
	}

	if wantsJSON(r) {
		writeJSON(w, http.StatusCreated, inst)
		return
	}
	http.Redirect(w, r, "/instances/"+inst.ID+"?msg="+url.QueryEscape("Deployed "+inst.Slug), http.StatusSeeOther)
}

func (s *Server) handleInstanceDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	data, err := s.buildInstanceDetailData(r, id)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, http.StatusOK, "instance_detail.html", data)
}

func (s *Server) buildInstanceDetailData(r *http.Request, id string) (instanceDetailPageData, error) {
	ctx := r.Context()
	data := instanceDetailPageData{
		basePageData: s.baseData(r, "dashboard", true),
	}

	inst, info, stats, players, err := s.svc.GetInstanceStatus(ctx, id)
	if err != nil {
		return data, err
	}
	data.Instance = inst
	data.Info = info
	data.Stats = stats
	data.Players = players
	data.Diagnosis = parseDiagnosisJSON(inst.LastDiagnosisJSON)

	ports, err := s.svc.Store().ListInstancePorts(ctx, inst.ID)
	if err == nil {
		data.Ports = ports
	}

	cfgMap := parseStringMap(inst.ConfigJSON)
	envMap := parseStringMap(inst.EnvJSON)
	data.RawConfig = formatKeyValueLines(cfgMap)
	data.RawEnv = formatKeyValueLines(envMap)

	if cat := s.catalog(); cat != nil {
		if m, mErr := cat.GetGame(inst.GameID); mErr == nil && m != nil {
			data.Manifest = m
			data.JoinNotes = m.JoinNotes
			data.ShowPlayerOverride = m.QueryMode == "log-parser" || inst.GameID == "dragonwilds"
			data.SupportsMods = strings.TrimSpace(m.ModDir) != ""
			data.ModDir = m.ModDir

			for _, f := range m.ConfigSchema {
				val, ok := cfgMap[f.Key]
				if !ok {
					val = f.Default
				}
				data.ConfigFields = append(data.ConfigFields, configFieldValue{
					ConfigField: f,
					Value:       val,
				})
			}
		}
	}
	if !data.ShowPlayerOverride && inst.GameID == "dragonwilds" {
		data.ShowPlayerOverride = true
	}

	if rc, logErr := s.svc.InstanceLogs(ctx, inst.ID, core.LogOptions{Follow: false, Tail: 50}); logErr == nil {
		raw, _ := io.ReadAll(io.LimitReader(rc, 64*1024))
		_ = rc.Close()
		data.InitialLogs = string(raw)
	}

	return data, nil
}

func (s *Server) handleInstanceConfigPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	inst, err := s.svc.Store().GetInstance(ctx, id)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if err := r.ParseForm(); err != nil {
		s.renderInstanceDetailError(w, r, id, http.StatusBadRequest, "Invalid config form")
		return
	}

	cfgMap := parseStringMap(inst.ConfigJSON)
	envMap := parseStringMap(inst.EnvJSON)
	mode := r.FormValue("mode")

	if mode == "raw" {
		if rawCfg := r.FormValue("raw_config"); strings.TrimSpace(rawCfg) != "" || r.PostForm.Has("raw_config") {
			cfgMap = parseKeyValueLines(rawCfg)
		}
		if rawEnv := r.FormValue("raw_env"); strings.TrimSpace(rawEnv) != "" || r.PostForm.Has("raw_env") {
			envMap = parseKeyValueLines(rawEnv)
		}
	} else {
		for k, vals := range r.PostForm {
			if len(vals) == 0 || !strings.HasPrefix(k, "cfg_") {
				continue
			}
			cfgMap[strings.TrimPrefix(k, "cfg_")] = vals[0]
		}
	}

	_, updErr := s.svc.UpdateInstanceConfig(ctx, webActor(), id, cfgMap, envMap)
	if updErr != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": updErr.Error()})
			return
		}
		s.renderInstanceDetailError(w, r, id, http.StatusUnprocessableEntity, updErr.Error())
		return
	}

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	http.Redirect(w, r, "/instances/"+id+"?msg="+url.QueryEscape("Configuration applied and server restarted"), http.StatusSeeOther)
}

func (s *Server) handleInstanceLogsSSE(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rc, err := s.svc.InstanceLogs(r.Context(), id, core.LogOptions{
		Follow: true,
		Tail:   100,
	})
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer rc.Close()

	flusher, ok := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	if ok {
		flusher.Flush()
	}

	scanner := bufio.NewScanner(rc)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		if r.Context().Err() != nil {
			return
		}
		writeSSEEvent(w, "log", scanner.Text())
		if ok {
			flusher.Flush()
		}
	}
	writeSSEEvent(w, "end", "stream closed")
	if ok {
		flusher.Flush()
	}
}

func (s *Server) handleInstanceImportWorldPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	r.Body = http.MaxBytesReader(w, r.Body, maxMultipartUploadBytes)

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.renderInstanceDetailError(w, r, id, http.StatusBadRequest, "Failed to parse world archive upload: "+err.Error())
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	file, header, err := openFirstMultipartFile(r, "file", "world_archive")
	if err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.renderInstanceDetailError(w, r, id, http.StatusBadRequest, err.Error())
		return
	}
	defer file.Close()

	inst, valRes, err := s.svc.ImportWorld(ctx, webActor(), id, header.Filename, file)
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, core.ErrInvalidInput) {
			status = http.StatusBadRequest
		} else if errors.Is(err, core.ErrNotFound) {
			status = http.StatusNotFound
		}
		if wantsJSON(r) {
			writeJSON(w, status, map[string]any{
				"error":      err.Error(),
				"validation": valRes,
			})
			return
		}
		s.renderInstanceDetailError(w, r, id, status, err.Error())
		return
	}

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"instance":   inst,
			"validation": valRes,
		})
		return
	}
	msg := "World imported and server restarted"
	if valRes != nil && valRes.DetectedWorld != "" {
		msg = fmt.Sprintf("Imported world %q and restarted server", valRes.DetectedWorld)
	}
	http.Redirect(w, r, "/instances/"+id+"?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleInstanceUploadModPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	r.Body = http.MaxBytesReader(w, r.Body, maxMultipartUploadBytes)

	if err := r.ParseMultipartForm(32 << 20); err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.renderInstanceDetailError(w, r, id, http.StatusBadRequest, "Failed to parse mod upload: "+err.Error())
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	file, header, err := openFirstMultipartFile(r, "file", "mod_file")
	if err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.renderInstanceDetailError(w, r, id, http.StatusBadRequest, err.Error())
		return
	}
	defer file.Close()

	inst, err := s.svc.UploadMod(ctx, webActor(), id, header.Filename, file)
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, core.ErrInvalidInput) {
			status = http.StatusBadRequest
		} else if errors.Is(err, core.ErrNotFound) {
			status = http.StatusNotFound
		}
		if wantsJSON(r) {
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		s.renderInstanceDetailError(w, r, id, status, err.Error())
		return
	}

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, inst)
		return
	}
	http.Redirect(w, r, "/instances/"+id+"?msg="+url.QueryEscape("Uploaded mod "+header.Filename), http.StatusSeeOther)
}

func (s *Server) handleInstancePlayerOverridePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/instances/"+id+"?err="+url.QueryEscape("Invalid form"), http.StatusSeeOther)
		return
	}

	action := strings.ToLower(strings.TrimSpace(r.FormValue("action")))
	var err error
	var msg string
	if action == "clear" {
		err = s.svc.ClearManualPlayerCount(ctx, webActor(), id)
		msg = "Cleared manual player count override"
	} else {
		count, convErr := strconv.Atoi(strings.TrimSpace(r.FormValue("count")))
		if convErr != nil {
			err = fmt.Errorf("%w: invalid player count", core.ErrInvalidInput)
		} else {
			err = s.svc.SetManualPlayerCount(ctx, webActor(), id, count)
			msg = fmt.Sprintf("Set manual player count to %d", count)
		}
	}

	if err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.renderInstanceDetailError(w, r, id, http.StatusBadRequest, err.Error())
		return
	}

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	http.Redirect(w, r, "/instances/"+id+"?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleInstanceStartPost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	res, err := s.svc.StartInstance(r.Context(), webActor(), id)
	s.handleInstanceActionResult(w, r, id, "Started instance", res, err)
}

func (s *Server) handleInstanceStopPost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = r.ParseForm()
	force := parseFormBool(r.FormValue("force"))
	err := s.svc.StopInstance(r.Context(), webActor(), id, force)
	s.handleInstanceActionResult(w, r, id, "Stopped instance", nil, err)
}

func (s *Server) handleInstanceRestartPost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.svc.RestartInstance(r.Context(), webActor(), id)
	s.handleInstanceActionResult(w, r, id, "Restarted instance", nil, err)
}

func (s *Server) handleInstanceBackupPost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b, err := s.svc.BackupInstance(r.Context(), webActor(), id, core.BackupKindManual, "manual")
	s.handleInstanceActionResult(w, r, id, "Created manual backup", b, err)
}

func (s *Server) handleInstanceUpdatePost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	inst, err := s.svc.UpdateInstance(r.Context(), webActor(), id)
	s.handleInstanceActionResult(w, r, id, "Updated instance", inst, err)
}

func (s *Server) handleInstanceDeletePost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_ = r.ParseForm()
	removeFiles := parseFormBool(r.FormValue("remove_files"))
	if err := s.svc.DeleteInstance(r.Context(), webActor(), id, removeFiles); err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.renderInstanceDetailError(w, r, id, http.StatusBadRequest, err.Error())
		return
	}
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		return
	}
	http.Redirect(w, r, "/?msg="+url.QueryEscape("Instance deleted"), http.StatusSeeOther)
}

func (s *Server) handleInstanceActionResult(w http.ResponseWriter, r *http.Request, id, okMsg string, payload any, err error) {
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, core.ErrPlayersOnline) {
			status = http.StatusConflict
		} else if errors.Is(err, core.ErrInsufficientRAM) {
			status = http.StatusInsufficientStorage
		} else if errors.Is(err, core.ErrNotFound) {
			status = http.StatusNotFound
		}
		if wantsJSON(r) {
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		s.renderInstanceDetailError(w, r, id, status, err.Error())
		return
	}
	if wantsJSON(r) {
		if payload != nil {
			writeJSON(w, http.StatusOK, payload)
		} else {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		}
		return
	}
	http.Redirect(w, r, "/instances/"+id+"?msg="+url.QueryEscape(okMsg), http.StatusSeeOther)
}

func (s *Server) renderInstanceDetailError(w http.ResponseWriter, r *http.Request, id string, status int, msg string) {
	data, dErr := s.buildInstanceDetailData(r, id)
	if dErr != nil {
		if errors.Is(dErr, core.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, dErr.Error(), http.StatusInternalServerError)
		return
	}
	data.FlashError = msg
	s.render(w, status, "instance_detail.html", data)
}

func openFirstMultipartFile(r *http.Request, fieldNames ...string) (io.ReadCloser, *multipartFileHeaderAlias, error) {
	for _, name := range fieldNames {
		f, hdr, err := r.FormFile(name)
		if err == nil {
			return f, &multipartFileHeaderAlias{Filename: hdr.Filename}, nil
		}
	}
	return nil, nil, fmt.Errorf("%w: upload file is required", core.ErrInvalidInput)
}

type multipartFileHeaderAlias struct {
	Filename string
}

func parseFormBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "on", "yes":
		return true
	default:
		return false
	}
}

func parseStringMap(raw string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func formatKeyValueLines(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, m[k])
	}
	return b.String()
}

func parseKeyValueLines(raw string) map[string]string {
	out := make(map[string]string)
	scanner := bufio.NewScanner(strings.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		val := strings.TrimSpace(v)
		out[key] = val
	}
	return out
}
