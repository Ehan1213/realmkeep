package trace

import (
	"context"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Ehan1213/realmkeep/internal/core"
)

const (
	defaultRingCapacity = 1000
	subscriberBufSize   = 64
	redactedValue       = "<REDACTED>"
)

var _ core.TraceStore = (*RingStore)(nil)

var (
	bearerTokenRe = regexp.MustCompile(`(?i)\b(Bearer\s+)[^\s"'` + "`" + `,;)\]}]+`)
	authBotRe     = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*bot\s+)[^\s"'` + "`" + `,;)\]}]+`)
	botTokenRe    = regexp.MustCompile(`\b(Bot\s+)([^\s"'` + "`" + `,;)\]}]+)`)
)

type subscriber struct {
	filter core.TraceFilter
	ch     chan core.TraceEvent
}

// RingStore is a bounded, thread-safe in-memory core.TraceStore backed by a ring buffer.
// It supports runtime verbose toggling, automatic secret redaction, non-blocking live
// subscriber fan-out, and optional slog mirroring.
type RingStore struct {
	mu      sync.RWMutex
	logger  *slog.Logger
	verbose atomic.Bool

	buf    []core.TraceEvent
	head   int
	count  int
	nextID int64

	subs      map[uint64]*subscriber
	nextSubID uint64
}

// NewRingStore creates a bounded in-memory RingStore.
// If capacity <= 0, it defaults to 1000 events.
func NewRingStore(capacity int, logger *slog.Logger, verbose bool) *RingStore {
	if capacity <= 0 {
		capacity = defaultRingCapacity
	}
	rs := &RingStore{
		logger: logger,
		buf:    make([]core.TraceEvent, capacity),
		subs:   make(map[uint64]*subscriber),
	}
	rs.verbose.Store(verbose)
	return rs
}

// Verbose reports whether debug-level trace capture is currently enabled.
func (r *RingStore) Verbose() bool {
	return r.verbose.Load()
}

// SetVerbose toggles debug-level trace capture at runtime.
func (r *RingStore) SetVerbose(enabled bool) {
	r.verbose.Store(enabled)
}

// Record sanitizes and appends ev to the ring buffer, fans it out to matching
// subscribers without blocking, and mirrors it to slog if a logger is configured.
// When Verbose() is false, TraceLevelDebug events are dropped.
func (r *RingStore) Record(ev core.TraceEvent) {
	ev.Level = normalizeLevel(ev.Level)
	if ev.Level == core.TraceLevelDebug && !r.verbose.Load() {
		return
	}

	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	} else {
		ev.Timestamp = ev.Timestamp.UTC()
	}

	sanitized := sanitizeEvent(ev)

	r.mu.Lock()
	r.nextID++
	sanitized.ID = r.nextID

	r.buf[r.head] = sanitized
	r.head = (r.head + 1) % len(r.buf)
	if r.count < len(r.buf) {
		r.count++
	}

	for _, sub := range r.subs {
		if !sub.filter.Matches(sanitized) {
			continue
		}
		select {
		case sub.ch <- cloneTraceEvent(sanitized):
		default:
			// Drop for slow consumers rather than blocking the caller.
		}
	}
	r.mu.Unlock()

	r.mirrorToSlog(sanitized)
}

// List returns up to filter.Limit (default 200 when <= 0) of the most recent
// matching trace events in chronological (oldest-to-newest) order.
func (r *RingStore) List(filter core.TraceFilter) []core.TraceEvent {
	limit := filter.EffectiveLimit()

	r.mu.RLock()
	if r.count == 0 {
		r.mu.RUnlock()
		return []core.TraceEvent{}
	}

	capLen := len(r.buf)
	matched := make([]core.TraceEvent, 0, min(limit, r.count))
	for i := 0; i < r.count; i++ {
		idx := ((r.head-1-i)%capLen + capLen) % capLen
		ev := r.buf[idx]
		if !filter.Matches(ev) {
			continue
		}
		matched = append(matched, cloneTraceEvent(ev))
		if len(matched) >= limit {
			break
		}
	}
	r.mu.RUnlock()

	// Reverse into chronological (oldest-to-newest) order.
	for i, j := 0, len(matched)-1; i < j; i, j = i+1, j-1 {
		matched[i], matched[j] = matched[j], matched[i]
	}
	return matched
}

// Subscribe registers a live stream of future trace events matching filter.
// The returned cancel function is idempotent and closes the stream channel.
func (r *RingStore) Subscribe(filter core.TraceFilter) (<-chan core.TraceEvent, func()) {
	ch := make(chan core.TraceEvent, subscriberBufSize)

	r.mu.Lock()
	r.nextSubID++
	id := r.nextSubID
	r.subs[id] = &subscriber{
		filter: filter,
		ch:     ch,
	}
	r.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			r.mu.Lock()
			if sub, ok := r.subs[id]; ok {
				delete(r.subs, id)
				close(sub.ch)
			}
			r.mu.Unlock()
		})
	}
	return ch, cancel
}

// Clear removes all buffered trace events while preserving monotonic event IDs
// and active subscribers.
func (r *RingStore) Clear() {
	r.mu.Lock()
	clear(r.buf)
	r.head = 0
	r.count = 0
	r.mu.Unlock()
}

func (r *RingStore) mirrorToSlog(ev core.TraceEvent) {
	if r.logger == nil {
		return
	}
	ctx := context.Background()
	level := slog.LevelInfo
	switch ev.Level {
	case core.TraceLevelDebug:
		// If the configured slog handler filters out Debug (e.g. default LevelInfo),
		// emit at Info when verbose tracing is explicitly enabled so debug traces are visible.
		if r.logger.Enabled(ctx, slog.LevelDebug) {
			level = slog.LevelDebug
		} else {
			level = slog.LevelInfo
		}
	case core.TraceLevelInfo:
		level = slog.LevelInfo
	case core.TraceLevelWarn:
		level = slog.LevelWarn
	case core.TraceLevelError:
		level = slog.LevelError
	}

	attrs := make([]slog.Attr, 0, 12+len(ev.Fields))
	attrs = append(attrs,
		slog.Int64("trace_seq", ev.ID),
		slog.String("source", ev.Source),
		slog.String("event", ev.Event),
		slog.String("trace_level", string(ev.Level)),
	)
	if ev.TraceID != "" {
		attrs = append(attrs, slog.String("trace_id", ev.TraceID))
	}
	if ev.HostID != "" {
		attrs = append(attrs, slog.String("host_id", ev.HostID))
	}
	if ev.InstanceID != "" {
		attrs = append(attrs, slog.String("instance_id", ev.InstanceID))
	}
	if ev.ActorID != "" {
		attrs = append(attrs, slog.String("actor_id", ev.ActorID))
	}
	if ev.Status != "" {
		attrs = append(attrs, slog.String("status", ev.Status))
	}
	if ev.DurationMs > 0 {
		attrs = append(attrs, slog.Int64("duration_ms", ev.DurationMs))
	}
	if ev.Error != "" {
		attrs = append(attrs, slog.String("error", ev.Error))
	}
	if len(ev.Fields) > 0 {
		keys := make([]string, 0, len(ev.Fields))
		for k := range ev.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			attrs = append(attrs, slog.String("field."+k, ev.Fields[k]))
		}
	}

	msg := ev.Message
	if msg == "" {
		msg = ev.Event
	}
	r.logger.LogAttrs(ctx, level, msg, attrs...)
}

func normalizeLevel(l core.TraceLevel) core.TraceLevel {
	switch strings.ToLower(strings.TrimSpace(string(l))) {
	case "", string(core.TraceLevelInfo):
		return core.TraceLevelInfo
	case string(core.TraceLevelDebug):
		return core.TraceLevelDebug
	case string(core.TraceLevelWarn), "warning":
		return core.TraceLevelWarn
	case string(core.TraceLevelError):
		return core.TraceLevelError
	default:
		return core.TraceLevel(strings.ToLower(strings.TrimSpace(string(l))))
	}
}

func sanitizeEvent(ev core.TraceEvent) core.TraceEvent {
	out := ev
	out.Message = redactSecretText(ev.Message)
	out.Error = redactSecretText(ev.Error)

	if len(ev.Fields) > 0 {
		out.Fields = make(map[string]string, len(ev.Fields))
		for k, v := range ev.Fields {
			if isSensitiveFieldKey(k) {
				out.Fields[k] = redactedValue
			} else {
				out.Fields[k] = redactSecretText(v)
			}
		}
	} else {
		out.Fields = nil
	}
	return out
}

func cloneTraceEvent(ev core.TraceEvent) core.TraceEvent {
	if len(ev.Fields) == 0 {
		return ev
	}
	cloned := ev
	cloned.Fields = make(map[string]string, len(ev.Fields))
	for k, v := range ev.Fields {
		cloned.Fields[k] = v
	}
	return cloned
}

func isSensitiveFieldKey(key string) bool {
	lower := strings.ToLower(key)
	return strings.Contains(lower, "token") ||
		strings.Contains(lower, "password") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "auth_key") ||
		strings.Contains(lower, "authorization")
}

func redactSecretText(s string) string {
	if s == "" {
		return s
	}
	s = bearerTokenRe.ReplaceAllString(s, "${1}"+redactedValue)
	s = authBotRe.ReplaceAllString(s, "${1}"+redactedValue)
	s = botTokenRe.ReplaceAllStringFunc(s, func(match string) string {
		parts := botTokenRe.FindStringSubmatch(match)
		if len(parts) != 3 {
			return match
		}
		prefix, candidate := parts[1], parts[2]
		if looksLikeBotToken(candidate) {
			return prefix + redactedValue
		}
		return match
	})
	return s
}

func looksLikeBotToken(candidate string) bool {
	trimmed := strings.TrimRight(candidate, ".!?:")
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "token") || strings.Contains(lower, "secret") {
		return true
	}
	if strings.Contains(trimmed, ".") || strings.Contains(trimmed, "_") || strings.Contains(trimmed, "-") {
		return true
	}
	if len(trimmed) >= 20 {
		return true
	}
	var hasDigit, hasUpper, hasLower bool
	for i, r := range trimmed {
		switch {
		case unicode.IsDigit(r):
			hasDigit = true
		case unicode.IsUpper(r):
			if i > 0 {
				hasUpper = true
			}
		case unicode.IsLower(r):
			hasLower = true
		}
	}
	return hasDigit || (hasUpper && hasLower)
}
