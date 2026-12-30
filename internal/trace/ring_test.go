package trace

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

func TestTraceLevelRank(t *testing.T) {
	t.Parallel()

	cases := []struct {
		level core.TraceLevel
		want  int
	}{
		{core.TraceLevelDebug, 0},
		{core.TraceLevelInfo, 1},
		{core.TraceLevelWarn, 2},
		{core.TraceLevelError, 3},
		{core.TraceLevel("DEBUG"), 0},
		{core.TraceLevel("WARNING"), 2},
		{core.TraceLevel(""), 1},
	}
	for _, tc := range cases {
		if got := core.TraceLevelRank(tc.level); got != tc.want {
			t.Errorf("TraceLevelRank(%q) = %d, want %d", tc.level, got, tc.want)
		}
	}
}

func TestRingStoreWraparoundAndDefaults(t *testing.T) {
	t.Parallel()

	rs := NewRingStore(5, nil, false)
	for i := 1; i <= 8; i++ {
		rs.Record(core.TraceEvent{
			Source:  "discord",
			Event:   fmt.Sprintf("evt.%d", i),
			Message: fmt.Sprintf("msg %d", i),
		})
	}

	got := rs.List(core.TraceFilter{})
	if len(got) != 5 {
		t.Fatalf("len(List) = %d, want 5", len(got))
	}

	// Expect chronological oldest-to-newest of the last 5 events (IDs 4..8).
	for i, ev := range got {
		wantID := int64(i + 4)
		if ev.ID != wantID {
			t.Errorf("got[%d].ID = %d, want %d", i, ev.ID, wantID)
		}
		if ev.Level != core.TraceLevelInfo {
			t.Errorf("got[%d].Level = %q, want %q", i, ev.Level, core.TraceLevelInfo)
		}
		if ev.Timestamp.IsZero() || ev.Timestamp.Location() != time.UTC {
			t.Errorf("got[%d].Timestamp = %v, want non-zero UTC", i, ev.Timestamp)
		}
	}

	// Clear drops buffered items but preserves monotonically increasing IDs.
	rs.Clear()
	if empty := rs.List(core.TraceFilter{}); len(empty) != 0 {
		t.Fatalf("len(List) after Clear = %d, want 0", len(empty))
	}
	rs.Record(core.TraceEvent{Source: "web", Event: "after.clear", Message: "fresh"})
	after := rs.List(core.TraceFilter{})
	if len(after) != 1 || after[0].ID != 9 {
		t.Fatalf("after Clear got %+v, want single event with ID 9", after)
	}
}

func TestRingStoreDefaultCapacityAndLimit(t *testing.T) {
	t.Parallel()

	rs := NewRingStore(0, nil, false)
	for i := 1; i <= 250; i++ {
		rs.Record(core.TraceEvent{
			Source:  "lifecycle",
			Event:   "step",
			Message: fmt.Sprintf("step %d", i),
		})
	}

	// Default limit is 200 when Limit <= 0, returning the most recent 200 in chronological order.
	got := rs.List(core.TraceFilter{})
	if len(got) != core.DefaultTraceLimit {
		t.Fatalf("len(List default limit) = %d, want %d", len(got), core.DefaultTraceLimit)
	}
	if got[0].ID != 51 || got[len(got)-1].ID != 250 {
		t.Fatalf("ID range = [%d..%d], want [51..250]", got[0].ID, got[len(got)-1].ID)
	}

	// Explicit larger limit returns all 250.
	all := rs.List(core.TraceFilter{Limit: 500})
	if len(all) != 250 {
		t.Fatalf("len(List limit=500) = %d, want 250", len(all))
	}
}

func TestRingStoreFiltering(t *testing.T) {
	t.Parallel()

	rs := NewRingStore(50, nil, true)
	events := []core.TraceEvent{
		{Source: "discord", Event: "gateway.ready", Level: core.TraceLevelInfo, TraceID: "tr-1", InstanceID: "inst-a", Message: "ready"},
		{Source: "discord", Event: "interaction.received", Level: core.TraceLevelDebug, TraceID: "tr-2", InstanceID: "inst-a", Message: "slash"},
		{Source: "discord", Event: "interaction.ack", Level: core.TraceLevelWarn, TraceID: "tr-2", InstanceID: "inst-a", Message: "slow ack"},
		{Source: "web", Event: "http.request", Level: core.TraceLevelError, TraceID: "tr-3", InstanceID: "inst-b", Message: "500"},
		{Source: "lifecycle", Event: "instance.start", Level: core.TraceLevelInfo, TraceID: "tr-2", InstanceID: "inst-b", Message: "started"},
	}
	for _, ev := range events {
		rs.Record(ev)
	}

	// Source filter (case-insensitive)
	got := rs.List(core.TraceFilter{Source: "DISCORD"})
	if len(got) != 3 {
		t.Fatalf("source=DISCORD len = %d, want 3", len(got))
	}

	// Event substring filter (case-insensitive)
	got = rs.List(core.TraceFilter{Event: "INTERACTION"})
	if len(got) != 2 || got[0].Event != "interaction.received" || got[1].Event != "interaction.ack" {
		t.Fatalf("event=INTERACTION got %+v", got)
	}

	// MinLevel filter
	got = rs.List(core.TraceFilter{MinLevel: core.TraceLevelWarn})
	if len(got) != 2 || got[0].Level != core.TraceLevelWarn || got[1].Level != core.TraceLevelError {
		t.Fatalf("min_level=warn got %+v", got)
	}

	// TraceID filter
	got = rs.List(core.TraceFilter{TraceID: "tr-2"})
	if len(got) != 3 {
		t.Fatalf("trace_id=tr-2 len = %d, want 3", len(got))
	}

	// InstanceID filter + Limit
	got = rs.List(core.TraceFilter{InstanceID: "inst-a", Limit: 2})
	if len(got) != 2 || got[0].Event != "interaction.received" || got[1].Event != "interaction.ack" {
		t.Fatalf("instance_id=inst-a limit=2 got %+v", got)
	}

	// Combined filters
	got = rs.List(core.TraceFilter{
		Source:     "discord",
		TraceID:    "tr-2",
		InstanceID: "inst-a",
		MinLevel:   core.TraceLevelInfo,
	})
	if len(got) != 1 || got[0].Event != "interaction.ack" {
		t.Fatalf("combined filter got %+v, want interaction.ack", got)
	}
}

func TestRingStoreVerboseToggleAndSlogMirror(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	// Standard LevelInfo handler like cmd/realmkeep/main.go
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	rs := NewRingStore(50, logger, false)

	if rs.Verbose() {
		t.Fatalf("Verbose() = true, want false")
	}

	// Debug event is dropped when verbose == false; info/warn/error are kept.
	rs.Record(core.TraceEvent{Source: "discord", Event: "debug.hidden", Level: core.TraceLevelDebug, Message: "should be dropped"})
	rs.Record(core.TraceEvent{Source: "discord", Event: "info.kept", Level: core.TraceLevelInfo, Message: "kept info"})
	rs.Record(core.TraceEvent{Source: "discord", Event: "warn.kept", Level: core.TraceLevelWarn, Message: "kept warn"})
	rs.Record(core.TraceEvent{Source: "discord", Event: "error.kept", Level: core.TraceLevelError, Message: "kept error"})

	got := rs.List(core.TraceFilter{})
	if len(got) != 3 {
		t.Fatalf("len(List) with verbose=false = %d, want 3", len(got))
	}
	if strings.Contains(logBuf.String(), "should be dropped") {
		t.Fatalf("slog output unexpectedly contained dropped debug event: %s", logBuf.String())
	}

	// Toggle verbose on: debug events are now captured and mirrored to slog.
	rs.SetVerbose(true)
	if !rs.Verbose() {
		t.Fatalf("Verbose() = false after SetVerbose(true)")
	}
	rs.Record(core.TraceEvent{
		Source:  "discord",
		Event:   "debug.captured",
		Level:   core.TraceLevelDebug,
		TraceID: "tr-dbg",
		Message: "visible debug trace",
		Fields:  map[string]string{"guild_id": "12345"},
	})

	got = rs.List(core.TraceFilter{})
	if len(got) != 4 || got[3].Event != "debug.captured" {
		t.Fatalf("expected debug.captured in list, got %+v", got)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "visible debug trace") || !strings.Contains(logged, "trace_level=debug") {
		t.Fatalf("expected debug trace mirrored to slog, got: %s", logged)
	}
}

func TestRingStoreSecretRedactionAndMutationSafety(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rs := NewRingStore(20, logger, true)

	subCh, cancel := rs.Subscribe(core.TraceFilter{})
	defer cancel()

	callerFields := map[string]string{
		"bot_token":        "MTIzNDU2Nzg5.Gh1234.abcdef1234567890",
		"DB_Password":      "hunter2",
		"WebhookSecret":    "whsec_supersecret",
		"tailscale_auth_key": "tskey-auth-12345",
		"Authorization":    "Bearer eyJhbGciOi.payload.sig",
		"note":             "header Bearer super-secret-jwt and Bot MTIz.abc.xyz",
		"safe_key":         "Bot ready.",
	}

	rs.Record(core.TraceEvent{
		Source:  "discord",
		Event:   "gateway.connect",
		Level:   core.TraceLevelInfo,
		Message: "failed auth with Bot MTIzNDU2Nzg5.Gh1234.abcdef1234567890 and Bearer eyJhbGciOiJIUzI1NiJ9.foo.bar",
		Error:   `Authorization: Bot supersecretvalue; Bearer tok_987654`,
		Fields:  callerFields,
	})

	// Mutate caller's map after Record to ensure store copied it.
	callerFields["safe_key"] = "mutated-by-caller"
	callerFields["injected"] = "should-not-appear"

	// Check List output.
	got := rs.List(core.TraceFilter{})
	if len(got) != 1 {
		t.Fatalf("len(List) = %d, want 1", len(got))
	}
	ev := got[0]

	for _, key := range []string{"bot_token", "DB_Password", "WebhookSecret", "tailscale_auth_key", "Authorization"} {
		if ev.Fields[key] != "<REDACTED>" {
			t.Errorf("Fields[%q] = %q, want <REDACTED>", key, ev.Fields[key])
		}
	}
	if ev.Fields["safe_key"] != "Bot ready." {
		t.Errorf("Fields[safe_key] = %q, want %q", ev.Fields["safe_key"], "Bot ready.")
	}
	if _, exists := ev.Fields["injected"]; exists {
		t.Errorf("caller map mutation leaked into stored event")
	}
	if strings.Contains(ev.Fields["note"], "super-secret-jwt") || strings.Contains(ev.Fields["note"], "MTIz.abc.xyz") {
		t.Errorf("Fields[note] was not redacted: %q", ev.Fields["note"])
	}

	// Ensure no secret value appears anywhere in Message, Error, JSON, subscriber output, or slog output.
	rawJSON, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("json.Marshal(ev) failed: %v", err)
	}
	select {
	case subEv := <-subCh:
		// Mutate subscriber copy to confirm isolation from stored copy.
		subEv.Fields["safe_key"] = "mutated-by-sub"
		subJSON, _ := json.Marshal(subEv)
		checkNoSecrets(t, "subscriber", string(subJSON))
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for subscriber event")
	}

	checkNoSecrets(t, "json", string(rawJSON))
	checkNoSecrets(t, "slog", logBuf.String())

	// Normal English "Bot connected" should not be falsely redacted.
	rs.Record(core.TraceEvent{
		Source:  "discord",
		Event:   "gateway.ready",
		Message: "Bot connected to guild",
	})
	latest := rs.List(core.TraceFilter{Limit: 1})
	if len(latest) != 1 || latest[0].Message != "Bot connected to guild" {
		t.Fatalf("normal message falsely altered: %+v", latest)
	}

	// Verify List output was unaffected by subscriber mutation.
	recheck := rs.List(core.TraceFilter{Event: "gateway.connect"})
	if len(recheck) != 1 || recheck[0].Fields["safe_key"] != "Bot ready." {
		t.Fatalf("stored event mutated by subscriber: %+v", recheck)
	}
}

func checkNoSecrets(t *testing.T, label, payload string) {
	t.Helper()
	leaks := []string{
		"MTIzNDU2Nzg5",
		"Gh1234",
		"abcdef1234567890",
		"hunter2",
		"whsec_supersecret",
		"tskey-auth-12345",
		"eyJhbGciOi",
		"super-secret-jwt",
		"MTIz.abc.xyz",
		"supersecretvalue",
		"tok_987654",
	}
	for _, secret := range leaks {
		if strings.Contains(payload, secret) {
			t.Errorf("%s leaked secret %q in payload: %s", label, secret, payload)
		}
	}
}

func TestRingStoreSubscribeSlowConsumerAndIdempotentCancel(t *testing.T) {
	t.Parallel()

	rs := NewRingStore(200, nil, false)
	ch, cancel := rs.Subscribe(core.TraceFilter{Source: "discord"})

	// Emit more events than the subscriber buffer (64) without reading; Record must never block.
	for i := 0; i < 150; i++ {
		rs.Record(core.TraceEvent{
			Source:  "discord",
			Event:   "burst",
			Message: fmt.Sprintf("burst %d", i),
		})
	}
	// Non-matching source should not enter subscriber channel.
	rs.Record(core.TraceEvent{Source: "web", Event: "ignored", Message: "web"})

	if gotLen := len(ch); gotLen != subscriberBufSize {
		t.Fatalf("len(subCh) = %d, want %d", gotLen, subscriberBufSize)
	}

	// Cancel multiple times must be safe and close channel.
	cancel()
	cancel()

	// Drain remaining buffered items, then observe closed channel.
	drained := 0
	for range ch {
		drained++
	}
	if drained != subscriberBufSize {
		t.Fatalf("drained = %d, want %d", drained, subscriberBufSize)
	}
}

func TestRingStoreConcurrentAccess(t *testing.T) {
	t.Parallel()

	rs := NewRingStore(128, nil, true)

	var writersWG, readersWG sync.WaitGroup
	stop := make(chan struct{})

	// Concurrent writers.
	for w := 0; w < 6; w++ {
		writersWG.Add(1)
		go func(worker int) {
			defer writersWG.Done()
			for i := 0; i < 200; i++ {
				rs.Record(core.TraceEvent{
					Source:     "discord",
					Event:      "interaction.received",
					Level:      core.TraceLevelDebug,
					TraceID:    fmt.Sprintf("tr-%d-%d", worker, i),
					InstanceID: fmt.Sprintf("inst-%d", worker%3),
					Message:    fmt.Sprintf("worker %d iter %d", worker, i),
					Fields: map[string]string{
						"worker":    fmt.Sprintf("%d", worker),
						"bot_token": "secret-token-value",
					},
				})
			}
		}(w)
	}

	// Concurrent readers & verbose togglers.
	for r := 0; r < 4; r++ {
		readersWG.Add(1)
		go func(id int) {
			defer readersWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
					items := rs.List(core.TraceFilter{Limit: 50})
					for _, item := range items {
						if item.Fields != nil {
							item.Fields["mutated"] = "reader"
						}
					}
					rs.SetVerbose(id%2 == 0)
					_ = rs.Verbose()
				}
			}
		}(r)
	}

	// Concurrent subscribers joining and leaving.
	for s := 0; s < 4; s++ {
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			for i := 0; i < 25; i++ {
				ch, cancel := rs.Subscribe(core.TraceFilter{Source: "discord"})
				select {
				case ev, ok := <-ch:
					if ok && ev.Fields != nil {
						ev.Fields["mutated"] = "sub"
					}
				default:
				}
				cancel()
				cancel()
			}
		}()
	}

	writersWG.Wait()
	close(stop)
	readersWG.Wait()
}

type stubCoreStore struct {
	core.Store
}

func TestServiceTraceWiring(t *testing.T) {
	t.Parallel()

	// Without TraceStore configured: all methods are safe no-ops / nil / closed channel.
	svcNil, err := core.NewService(core.Dependencies{Store: stubCoreStore{}})
	if err != nil {
		t.Fatalf("NewService(nil TraceStore) error = %v", err)
	}
	if svcNil.TraceStore() != nil {
		t.Fatalf("TraceStore() = %v, want nil", svcNil.TraceStore())
	}
	if svcNil.VerboseTracing() {
		t.Fatalf("VerboseTracing() = true, want false")
	}
	svcNil.SetVerboseTracing(true)
	svcNil.RecordTrace(core.TraceEvent{Source: "web", Event: "noop", Message: "ignored"})
	if got := svcNil.ListTraces(core.TraceFilter{}); got != nil {
		t.Fatalf("ListTraces() with nil store = %v, want nil", got)
	}
	nilCh, nilCancel := svcNil.SubscribeTraces(core.TraceFilter{})
	nilCancel()
	if _, open := <-nilCh; open {
		t.Fatalf("SubscribeTraces() with nil store returned open channel")
	}

	// With RingStore wired into core.Service.
	rs := NewRingStore(32, nil, false)
	svc, err := core.NewService(core.Dependencies{
		Store:      stubCoreStore{},
		TraceStore: rs,
	})
	if err != nil {
		t.Fatalf("NewService(with TraceStore) error = %v", err)
	}
	if svc.TraceStore() != rs {
		t.Fatalf("TraceStore() did not return configured RingStore")
	}

	subCh, cancel := svc.SubscribeTraces(core.TraceFilter{Source: "discord"})
	defer cancel()

	svc.RecordTrace(core.TraceEvent{Source: "discord", Event: "debug.ignored", Level: core.TraceLevelDebug, Message: "hidden"})
	svc.SetVerboseTracing(true)
	if !svc.VerboseTracing() {
		t.Fatalf("VerboseTracing() = false after SetVerboseTracing(true)")
	}
	svc.RecordTrace(core.TraceEvent{Source: "discord", Event: "debug.seen", Level: core.TraceLevelDebug, Message: "visible"})

	got := svc.ListTraces(core.TraceFilter{})
	if len(got) != 1 || got[0].Event != "debug.seen" {
		t.Fatalf("ListTraces() = %+v, want single debug.seen event", got)
	}
	select {
	case ev := <-subCh:
		if ev.Event != "debug.seen" {
			t.Fatalf("subscribed event = %q, want debug.seen", ev.Event)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for subscribed trace event")
	}
}
