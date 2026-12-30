package query

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

type dragonwildsState struct {
	players        map[string]int64
	nextSeq        int64
	manualOverride *int
}

// DragonwildsLogTracker tracks online players by parsing Dragonwilds stdout logs
// and supports manual count overrides when log formats change.
type DragonwildsLogTracker struct {
	mu        sync.RWMutex
	instances map[string]*dragonwildsState
}

var (
	_ core.QueryClient           = (*DragonwildsLogTracker)(nil)
	_ core.LogIngestor           = (*DragonwildsLogTracker)(nil)
	_ core.ManualPlayerOverride  = (*DragonwildsLogTracker)(nil)
	_ core.PlayerTrackerResetter = (*DragonwildsLogTracker)(nil)
)

// NewDragonwildsLogTracker creates a thread-safe log-based player tracker.
func NewDragonwildsLogTracker() *DragonwildsLogTracker {
	return &DragonwildsLogTracker{
		instances: make(map[string]*dragonwildsState),
	}
}

var (
	reDWLogNetJoin        = regexp.MustCompile(`LogNet:\s+Join succeeded:\s+(.+)$`)
	reDWBracketJoin       = regexp.MustCompile(`\[Dragonwilds\]\s+Player joined:\s+(.+?)(?:\s+\(online:\s*\d+/\d+\))?$`)
	reDWLogNetLeave       = regexp.MustCompile(`LogNet:\s+UChannel::Close:\s+Player\s+(.+?)\s+disconnected\s*$`)
	reDWBracketLeave      = regexp.MustCompile(`\[Dragonwilds\]\s+Player left:\s+(.+?)(?:\s+\(online:\s*\d+/\d+\))?$`)
	reDWLogNetPlayerDisc  = regexp.MustCompile(`LogNet:\s+Player\s+disconnected:\s+(.+)$`)
	reDWLogNetUserDisc    = regexp.MustCompile(`LogNet:\s+(.+?)\s+disconnected(?:\s+by\s+.+|\s+due\s+to\s+.+|\s*)$`)
	reDWLogNetCloseBunch  = regexp.MustCompile(`LogNet:\s+UChannel::Close:\s+Sending CloseBunch\b(.*)$`)
	reDWCloseBunchChIndex = regexp.MustCompile(`ChIndex\s*(?:==|:)\s*(\d+)`)
)

func (t *DragonwildsLogTracker) ensureStateLocked(instanceID string) *dragonwildsState {
	st, ok := t.instances[instanceID]
	if !ok {
		st = &dragonwildsState{
			players: make(map[string]int64),
		}
		t.instances[instanceID] = st
	}
	return st
}

// IngestLine parses a single container stdout line for player join/leave events.
func (t *DragonwildsLogTracker) IngestLine(instanceID, line string) {
	if t == nil || instanceID == "" {
		return
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}

	var joinedName, leftName string
	var anonymousLeave bool
	switch {
	case reDWLogNetJoin.MatchString(trimmed):
		joinedName = strings.TrimSpace(reDWLogNetJoin.FindStringSubmatch(trimmed)[1])
	case reDWBracketJoin.MatchString(trimmed):
		joinedName = strings.TrimSpace(reDWBracketJoin.FindStringSubmatch(trimmed)[1])
	case reDWLogNetLeave.MatchString(trimmed):
		leftName = strings.TrimSpace(reDWLogNetLeave.FindStringSubmatch(trimmed)[1])
	case reDWBracketLeave.MatchString(trimmed):
		leftName = strings.TrimSpace(reDWBracketLeave.FindStringSubmatch(trimmed)[1])
	case reDWLogNetPlayerDisc.MatchString(trimmed):
		leftName = strings.TrimSpace(reDWLogNetPlayerDisc.FindStringSubmatch(trimmed)[1])
	case reDWLogNetCloseBunch.MatchString(trimmed):
		rest := reDWLogNetCloseBunch.FindStringSubmatch(trimmed)[1]
		// In UE5, ChIndex 0 is the Control channel closed on client disconnect;
		// non-zero channels are actor channels and do not indicate player departure.
		if m := reDWCloseBunchChIndex.FindStringSubmatch(rest); len(m) == 2 && m[1] != "0" {
			return
		}
		anonymousLeave = true
	case reDWLogNetUserDisc.MatchString(trimmed):
		candidate := strings.TrimSpace(reDWLogNetUserDisc.FindStringSubmatch(trimmed)[1])
		if strings.HasPrefix(candidate, "UChannel::") || strings.HasPrefix(candidate, "UNetConnection::") {
			return
		}
		leftName = candidate
	default:
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.ensureStateLocked(instanceID)
	if joinedName != "" {
		if _, exists := st.players[joinedName]; !exists {
			st.nextSeq++
			st.players[joinedName] = st.nextSeq
		}
	}
	if leftName != "" {
		delete(st.players, leftName)
	}
	if anonymousLeave && len(st.players) > 0 {
		var oldestName string
		var oldestSeq int64
		first := true
		for name, seq := range st.players {
			if first || seq < oldestSeq || (seq == oldestSeq && name < oldestName) {
				oldestName = name
				oldestSeq = seq
				first = false
			}
		}
		if !first {
			delete(st.players, oldestName)
		}
	}
}

// Reset clears all tracked player state and manual overrides for an instance.
func (t *DragonwildsLogTracker) Reset(instanceID string) {
	if t == nil || instanceID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.instances, instanceID)
}

// SetManualCount overrides the reported online player count for an instance.
func (t *DragonwildsLogTracker) SetManualCount(instanceID string, count int) {
	if t == nil || instanceID == "" {
		return
	}
	if count < 0 {
		count = 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.ensureStateLocked(instanceID)
	val := count
	st.manualOverride = &val
}

// ClearManualCount restores automatic log-parsed player counting for an instance.
func (t *DragonwildsLogTracker) ClearManualCount(instanceID string) {
	if t == nil || instanceID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if st, ok := t.instances[instanceID]; ok {
		st.manualOverride = nil
	}
}

// QueryPlayers returns the manual override count if set, or the unique players
// observed in ingested log lines.
func (t *DragonwildsLogTracker) QueryPlayers(_ context.Context, target core.QueryTarget) (*core.PlayerStatus, error) {
	var maxPlayers int
	if maxStr := strings.TrimSpace(target.Meta["max_players"]); maxStr != "" {
		if m, err := strconv.Atoi(maxStr); err == nil && m >= 0 {
			maxPlayers = m
		}
	}

	t.mu.RLock()
	defer t.mu.RUnlock()

	st, ok := t.instances[target.InstanceID]
	if !ok {
		return &core.PlayerStatus{
			Online:      0,
			Max:         maxPlayers,
			Source:      "log-parser",
			CollectedAt: time.Now().UTC(),
		}, nil
	}

	if st.manualOverride != nil {
		return &core.PlayerStatus{
			Online:      *st.manualOverride,
			Max:         maxPlayers,
			Source:      "manual",
			CollectedAt: time.Now().UTC(),
		}, nil
	}

	names := make([]string, 0, len(st.players))
	for name := range st.players {
		names = append(names, name)
	}
	sort.Strings(names)

	players := make([]core.PlayerInfo, 0, len(names))
	for _, name := range names {
		players = append(players, core.PlayerInfo{Name: name})
	}

	return &core.PlayerStatus{
		Online:      len(players),
		Max:         maxPlayers,
		Players:     players,
		Source:      "log-parser",
		CollectedAt: time.Now().UTC(),
	}, nil
}
