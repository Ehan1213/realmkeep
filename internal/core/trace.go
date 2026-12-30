package core

import (
	"strings"
	"time"
)

// TraceLevel represents the severity/verbosity level of a structured trace event.
type TraceLevel string

const (
	TraceLevelDebug TraceLevel = "debug"
	TraceLevelInfo  TraceLevel = "info"
	TraceLevelWarn  TraceLevel = "warn"
	TraceLevelError TraceLevel = "error"
)

// DefaultTraceLimit is the default maximum number of events returned by TraceStore.List
// when TraceFilter.Limit is <= 0.
const DefaultTraceLimit = 200

// TraceLevelRank returns the numeric severity rank for a TraceLevel:
// debug=0, info=1, warn=2, error=3. Unknown or empty levels default to info (1).
func TraceLevelRank(l TraceLevel) int {
	switch strings.ToLower(strings.TrimSpace(string(l))) {
	case string(TraceLevelDebug):
		return 0
	case string(TraceLevelInfo):
		return 1
	case string(TraceLevelWarn), "warning":
		return 2
	case string(TraceLevelError):
		return 3
	default:
		return 1
	}
}

// TraceEvent is a structured, JSON-serializable operational trace emitted by
// RealmKeep subsystems (Discord bot, Web UI, lifecycle engine, future MCP, etc.).
type TraceEvent struct {
	ID         int64             `json:"id"`
	Timestamp  time.Time         `json:"timestamp"`
	TraceID    string            `json:"trace_id,omitempty"`
	Source     string            `json:"source"`
	Event      string            `json:"event"`
	Level      TraceLevel        `json:"level"`
	HostID     string            `json:"host_id,omitempty"`
	InstanceID string            `json:"instance_id,omitempty"`
	ActorID    string            `json:"actor_id,omitempty"`
	DurationMs int64             `json:"duration_ms,omitempty"`
	Status     string            `json:"status,omitempty"`
	Message    string            `json:"message"`
	Error      string            `json:"error,omitempty"`
	Fields     map[string]string `json:"fields,omitempty"`
}

// TraceFilter selects trace events for listing or live subscription.
type TraceFilter struct {
	Source     string     `json:"source,omitempty"`
	Event      string     `json:"event,omitempty"`
	MinLevel   TraceLevel `json:"min_level,omitempty"`
	TraceID    string     `json:"trace_id,omitempty"`
	InstanceID string     `json:"instance_id,omitempty"`
	Limit      int        `json:"limit,omitempty"`
}

// EffectiveLimit returns Limit if > 0, otherwise DefaultTraceLimit (200).
func (f TraceFilter) EffectiveLimit() int {
	if f.Limit <= 0 {
		return DefaultTraceLimit
	}
	return f.Limit
}

// Matches reports whether ev satisfies all non-empty constraints in f.
func (f TraceFilter) Matches(ev TraceEvent) bool {
	if src := strings.TrimSpace(f.Source); src != "" && !strings.EqualFold(ev.Source, src) {
		return false
	}
	if evt := strings.TrimSpace(f.Event); evt != "" && !strings.Contains(strings.ToLower(ev.Event), strings.ToLower(evt)) {
		return false
	}
	if minLvl := strings.TrimSpace(string(f.MinLevel)); minLvl != "" && TraceLevelRank(ev.Level) < TraceLevelRank(TraceLevel(minLvl)) {
		return false
	}
	if tid := strings.TrimSpace(f.TraceID); tid != "" && ev.TraceID != tid {
		return false
	}
	if iid := strings.TrimSpace(f.InstanceID); iid != "" && ev.InstanceID != iid {
		return false
	}
	return true
}

// TraceSink is the write-side tracing contract used by subsystems to emit structured events
// and inspect or toggle verbose debug tracing at runtime.
type TraceSink interface {
	Record(ev TraceEvent)
	Verbose() bool
	SetVerbose(enabled bool)
}

// TraceStore extends TraceSink with bounded history querying, live event streaming,
// and buffer clearing for Web UI SSE and diagnostic tooling.
type TraceStore interface {
	TraceSink
	// List returns up to filter.Limit (default 200 when <= 0) of the most recent
	// matching trace events in chronological (oldest-to-newest) order.
	List(filter TraceFilter) []TraceEvent
	// Subscribe registers a live stream of future matching trace events.
	// Calling the returned cancel function unsubscribes and closes the channel;
	// cancel is safe to call multiple times.
	Subscribe(filter TraceFilter) (<-chan TraceEvent, func())
	// Clear removes all buffered trace events from memory.
	Clear()
}
