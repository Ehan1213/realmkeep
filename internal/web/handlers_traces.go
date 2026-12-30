package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

const (
	traceKeepaliveInterval = 15 * time.Second
	maxTraceListLimit      = 1000
)

type tracesPageData struct {
	basePageData
	Events       []core.TraceEvent
	LastTraceID  int64
	FilterSource string
	FilterLevel  string
	FilterTrace  string
	FilterEvent  string
	StreamQuery  string
	Verbose      bool
	BotStatus    *BotStatus
	HasStore     bool
}

func parseTraceFilter(r *http.Request) core.TraceFilter {
	q := r.URL.Query()
	source := strings.TrimSpace(q.Get("source"))
	if strings.EqualFold(source, "all") {
		source = ""
	}
	level := strings.TrimSpace(q.Get("level"))
	if level == "" {
		level = strings.TrimSpace(q.Get("min_level"))
	}
	if strings.EqualFold(level, "all") {
		level = ""
	}
	limit := 0
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 {
			if n > maxTraceListLimit {
				n = maxTraceListLimit
			}
			limit = n
		}
	}
	return core.TraceFilter{
		Source:     source,
		Event:      strings.TrimSpace(q.Get("event")),
		MinLevel:   core.TraceLevel(strings.ToLower(level)),
		TraceID:    strings.TrimSpace(q.Get("trace_id")),
		InstanceID: strings.TrimSpace(q.Get("instance_id")),
		Limit:      limit,
	}
}

func encodeTraceFilterQuery(f core.TraceFilter) string {
	vals := url.Values{}
	if f.Source != "" {
		vals.Set("source", f.Source)
	}
	if f.MinLevel != "" {
		vals.Set("level", string(f.MinLevel))
	}
	if f.TraceID != "" {
		vals.Set("trace_id", f.TraceID)
	}
	if f.Event != "" {
		vals.Set("event", f.Event)
	}
	if f.InstanceID != "" {
		vals.Set("instance_id", f.InstanceID)
	}
	if f.Limit > 0 {
		vals.Set("limit", strconv.Itoa(f.Limit))
	}
	return vals.Encode()
}

func (s *Server) handleTracesGet(w http.ResponseWriter, r *http.Request) {
	filter := parseTraceFilter(r)
	events := s.svc.ListTraces(filter)
	if events == nil {
		events = []core.TraceEvent{}
	}
	verbose := s.svc.VerboseTracing()
	botStatus := s.currentBotStatus()

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"verbose":    verbose,
			"bot_status": botStatus,
			"events":     events,
		})
		return
	}

	var lastID int64
	if len(events) > 0 {
		lastID = events[len(events)-1].ID
	}

	data := tracesPageData{
		basePageData: s.baseData(r, "traces", true),
		Events:       events,
		LastTraceID:  lastID,
		FilterSource: filter.Source,
		FilterLevel:  string(filter.MinLevel),
		FilterTrace:  filter.TraceID,
		FilterEvent:  filter.Event,
		StreamQuery:  encodeTraceFilterQuery(filter),
		Verbose:      verbose,
		BotStatus:    botStatus,
		HasStore:     s.svc.TraceStore() != nil,
	}
	s.render(w, http.StatusOK, "traces.html", data)
}

func (s *Server) handleTracesStreamSSE(w http.ResponseWriter, r *http.Request) {
	filter := parseTraceFilter(r)
	ch, cancel := s.svc.SubscribeTraces(filter)
	defer cancel()

	flusher, hasFlusher := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if hasFlusher {
		flusher.Flush()
	}

	var lastSentID int64
	if rawSince := strings.TrimSpace(r.URL.Query().Get("since_id")); rawSince != "" {
		if parsed, err := strconv.ParseInt(rawSince, 10, 64); err == nil && parsed > 0 {
			lastSentID = parsed
		}
	}

	backlogParam := strings.TrimSpace(r.URL.Query().Get("backlog"))
	includeBacklog := backlogParam != "0" && !strings.EqualFold(backlogParam, "false")
	if includeBacklog {
		for _, ev := range s.svc.ListTraces(filter) {
			if ev.ID <= lastSentID {
				continue
			}
			raw, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			writeSSEEvent(w, "trace", string(raw))
			lastSentID = ev.ID
		}
		if hasFlusher {
			flusher.Flush()
		}
	}

	keepalive := time.NewTicker(traceKeepaliveInterval)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.ID <= lastSentID {
				continue
			}
			raw, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			writeSSEEvent(w, "trace", string(raw))
			lastSentID = ev.ID
			if hasFlusher {
				flusher.Flush()
			}
		case <-keepalive.C:
			_, _ = io.WriteString(w, ": keepalive\n\n")
			if hasFlusher {
				flusher.Flush()
			}
		}
	}
}

func (s *Server) handleTracesVerbosePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	enabled := !s.svc.VerboseTracing()
	redirectTarget := "/traces"

	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			Enabled *bool `json:"enabled"`
			Verbose *bool `json:"verbose"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err == nil {
			if body.Enabled != nil {
				enabled = *body.Enabled
			} else if body.Verbose != nil {
				enabled = *body.Verbose
			}
		}
	} else {
		_ = r.ParseForm()
		if raw := strings.TrimSpace(r.FormValue("enabled")); raw != "" {
			enabled = parseFormBool(raw)
		} else if raw := strings.TrimSpace(r.FormValue("verbose")); raw != "" {
			enabled = parseFormBool(raw)
		}
		if rawRedir := strings.TrimSpace(r.FormValue("redirect")); strings.HasPrefix(rawRedir, "/traces") && !strings.HasPrefix(rawRedir, "//") {
			redirectTarget = rawRedir
		}
	}

	valStr := "false"
	if enabled {
		valStr = "true"
	}
	if err := s.svc.SetSetting(ctx, webActor(), core.Setting{
		Key:   "logging.verbose",
		Value: valStr,
	}); err != nil {
		if wantsJSON(r) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		http.Redirect(w, r, "/traces?err="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	s.svc.SetVerboseTracing(enabled)
	s.svc.RecordTrace(core.TraceEvent{
		Source:  "web",
		Event:   "tracing.verbose_changed",
		Level:   core.TraceLevelInfo,
		ActorID: webActor().ID,
		Status:  "ok",
		Message: fmt.Sprintf("verbose tracing set to %v", enabled),
		Fields:  map[string]string{"verbose": valStr},
	})

	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]any{"verbose": enabled})
		return
	}
	sep := "?"
	if strings.Contains(redirectTarget, "?") {
		sep = "&"
	}
	msg := "Verbose tracing disabled"
	if enabled {
		msg = "Verbose tracing enabled"
	}
	http.Redirect(w, r, redirectTarget+sep+"msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (s *Server) handleTracesClearPost(w http.ResponseWriter, r *http.Request) {
	if ts := s.svc.TraceStore(); ts != nil {
		ts.Clear()
	}
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]any{"cleared": true})
		return
	}
	http.Redirect(w, r, "/traces?msg="+url.QueryEscape("Cleared in-memory trace buffer"), http.StatusSeeOther)
}
