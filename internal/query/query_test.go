package query

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

func TestMinecraftClient_SLP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	errCh := make(chan error, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			errCh <- acceptErr
			return
		}
		defer conn.Close()

		br := bufio.NewReader(conn)
		// Read Handshake frame.
		hsLen, err := readVarInt(br)
		if err != nil {
			errCh <- fmt.Errorf("read handshake len: %w", err)
			return
		}
		hsBuf := make([]byte, hsLen)
		if _, err := io.ReadFull(br, hsBuf); err != nil {
			errCh <- fmt.Errorf("read handshake body: %w", err)
			return
		}
		hsReader := bytes.NewReader(hsBuf)
		pktID, err := readVarInt(hsReader)
		if err != nil || pktID != 0x00 {
			errCh <- fmt.Errorf("unexpected handshake pktID=%d err=%v", pktID, err)
			return
		}
		if _, err := readVarInt(hsReader); err != nil { // protocol version
			errCh <- err
			return
		}
		addrLen, err := readVarInt(hsReader)
		if err != nil {
			errCh <- err
			return
		}
		addrBytes := make([]byte, addrLen)
		if _, err := io.ReadFull(hsReader, addrBytes); err != nil {
			errCh <- err
			return
		}
		var port uint16
		if err := binary.Read(hsReader, binary.BigEndian, &port); err != nil {
			errCh <- err
			return
		}
		nextState, err := readVarInt(hsReader)
		if err != nil || nextState != 1 {
			errCh <- fmt.Errorf("unexpected nextState=%d err=%v", nextState, err)
			return
		}

		// Read Status Request frame.
		reqLen, err := readVarInt(br)
		if err != nil || reqLen != 1 {
			errCh <- fmt.Errorf("unexpected status req len=%d err=%v", reqLen, err)
			return
		}
		reqID, err := readVarInt(br)
		if err != nil || reqID != 0x00 {
			errCh <- fmt.Errorf("unexpected status req id=%d err=%v", reqID, err)
			return
		}

		// Write Status Response frame.
		statusJSON := `{"version":{"name":"Paper 1.21.4","protocol":769},"players":{"max":20,"online":2,"sample":[{"name":"Steve","id":"uuid-1"},{"name":"Alex","id":"uuid-2"}]},"description":{"text":"Realmkeep ","extra":[{"text":"SMP"}]}}`
		var body bytes.Buffer
		writeVarInt(&body, 0x00)
		writeMCString(&body, statusJSON)

		var frame bytes.Buffer
		writeVarInt(&frame, body.Len())
		frame.Write(body.Bytes())
		_, err = conn.Write(frame.Bytes())
		errCh <- err
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	client := &MinecraftClient{Timeout: 2 * time.Second}
	status, err := client.QueryPlayers(context.Background(), core.QueryTarget{
		InstanceID: "mc-1",
		GameID:     "minecraft",
		Address:    "127.0.0.1",
		Port:       tcpAddr.Port,
	})
	if err != nil {
		t.Fatalf("QueryPlayers SLP: %v", err)
	}
	if srvErr := <-errCh; srvErr != nil {
		t.Fatalf("mock SLP server error: %v", srvErr)
	}

	if status.Source != "slp" {
		t.Fatalf("expected source slp, got %q", status.Source)
	}
	if status.Online != 2 || status.Max != 20 {
		t.Fatalf("unexpected counts: online=%d max=%d", status.Online, status.Max)
	}
	if status.Version != "Paper 1.21.4" {
		t.Fatalf("unexpected version: %q", status.Version)
	}
	if status.ServerName != "Realmkeep SMP" {
		t.Fatalf("unexpected server name: %q", status.ServerName)
	}
	if len(status.Players) != 2 || status.Players[0].Name != "Steve" || status.Players[1].Name != "Alex" {
		t.Fatalf("unexpected players: %+v", status.Players)
	}
}

func startMockRCONServer(t *testing.T, expectedPassword, listReply string) (int, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen rcon: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				authPkt, err := readRCONPacket(c)
				if err != nil || authPkt.Type != rconTypeAuth {
					return
				}
				if authPkt.Body != expectedPassword {
					_ = writeRCONPacket(c, -1, rconTypeAuthResponse, "")
					return
				}
				// Mimic real Minecraft RCON sending an empty response value before auth response.
				_ = writeRCONPacket(c, authPkt.ID, rconTypeResponseValue, "")
				_ = writeRCONPacket(c, authPkt.ID, rconTypeAuthResponse, "")

				cmdPkt, err := readRCONPacket(c)
				if err != nil || cmdPkt.Type != rconTypeExecCommand {
					return
				}
				if cmdPkt.Body == "list" {
					_ = writeRCONPacket(c, cmdPkt.ID, rconTypeResponseValue, listReply)
				} else {
					_ = writeRCONPacket(c, cmdPkt.ID, rconTypeResponseValue, "unknown command")
				}
			}(conn)
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	return port, func() {
		_ = ln.Close()
		<-done
	}
}

func TestMinecraftClient_RCONFallbackAndPreferRCON(t *testing.T) {
	rconPort, cleanup := startMockRCONServer(t, "secret-rcon", "There are 2 of a max of 20 players online: Alice, Bob")
	defer cleanup()

	// Pick an unused closed port for SLP so SLP fails and triggers RCON fallback.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen closed probe: %v", err)
	}
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()

	client := &MinecraftClient{Timeout: 2 * time.Second}
	status, err := client.QueryPlayers(context.Background(), core.QueryTarget{
		InstanceID: "mc-rcon",
		GameID:     "minecraft",
		Address:    "127.0.0.1",
		Port:       closedPort,
		Password:   "secret-rcon",
		Meta: map[string]string{
			"rcon_port": strconv.Itoa(rconPort),
		},
	})
	if err != nil {
		t.Fatalf("QueryPlayers RCON fallback: %v", err)
	}
	if status.Source != "rcon" {
		t.Fatalf("expected source rcon, got %q", status.Source)
	}
	if status.Online != 2 || status.Max != 20 {
		t.Fatalf("unexpected RCON counts: online=%d max=%d", status.Online, status.Max)
	}
	if len(status.Players) != 2 || status.Players[0].Name != "Alice" || status.Players[1].Name != "Bob" {
		t.Fatalf("unexpected RCON players: %+v", status.Players)
	}

	// Verify prefer_rcon works directly and rejects wrong password.
	_, err = client.QueryPlayers(context.Background(), core.QueryTarget{
		InstanceID: "mc-rcon",
		GameID:     "minecraft",
		Address:    "127.0.0.1",
		Password:   "wrong-password",
		Meta: map[string]string{
			"rcon_port":   strconv.Itoa(rconPort),
			"prefer_rcon": "true",
		},
	})
	if err == nil {
		t.Fatal("expected RCON auth error on wrong password")
	}
}

func TestPalworldClient_RESTAndBasicAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "admin" || pass != "pal-secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="Palworld"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/api/players":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"players":[{"name":"PalTamer","playerId":"uid_1","ping":22.4},{"name":"Builder","userId":"steam_2","ping":35.8}]}`))
		case "/v1/api/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"v0.4.11","servername":"Realmkeep Palworld","maxplayers":16}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}

	router := NewRouter()
	status, err := router.QueryPlayers(context.Background(), core.QueryTarget{
		InstanceID: "pal-1",
		GameID:     "palworld",
		Address:    u.Hostname(),
		Port:       port,
		Password:   "pal-secret",
	})
	if err != nil {
		t.Fatalf("QueryPlayers palworld: %v", err)
	}
	if status.Source != "rest" {
		t.Fatalf("expected source rest, got %q", status.Source)
	}
	if status.Online != 2 || status.Max != 16 {
		t.Fatalf("unexpected counts: online=%d max=%d", status.Online, status.Max)
	}
	if status.Version != "v0.4.11" || status.ServerName != "Realmkeep Palworld" {
		t.Fatalf("unexpected info: version=%q name=%q", status.Version, status.ServerName)
	}
	if len(status.Players) != 2 || status.Players[0].Name != "PalTamer" || status.Players[1].ID != "steam_2" {
		t.Fatalf("unexpected players: %+v", status.Players)
	}

	// Verify dummy game also routes through PalworldClient.
	dummyStatus, err := router.QueryPlayers(context.Background(), core.QueryTarget{
		InstanceID: "dummy-1",
		GameID:     "dummy",
		Address:    u.Hostname(),
		Port:       port,
		Password:   "pal-secret",
	})
	if err != nil || dummyStatus.Online != 2 {
		t.Fatalf("expected dummy game REST query to succeed, got status=%+v err=%v", dummyStatus, err)
	}

	// Verify bad credentials fail.
	_, err = router.QueryPlayers(context.Background(), core.QueryTarget{
		InstanceID: "pal-1",
		GameID:     "palworld",
		Address:    u.Hostname(),
		Port:       port,
		Password:   "wrong",
	})
	if err == nil {
		t.Fatal("expected HTTP 401 error for invalid Basic Auth password")
	}
}

func TestDragonwildsLogTracker_FormatsDedupAndManualOverride(t *testing.T) {
	router := NewRouter()
	ctx := context.Background()

	// Format 1 + Format 2 emitted for the same player (as dummy-game does) should deduplicate to 1.
	router.IngestLine("dw-1", "2026-12-30T00:00:01Z LogNet: Join succeeded: RuneKnight")
	router.IngestLine("dw-1", "2026-12-30T00:00:01Z [Dragonwilds] Player joined: RuneKnight (online: 1/8)")
	router.IngestLine("dw-1", "[Dragonwilds] Player joined: WizardTwo (online: 2/8)")
	// Separate instance must remain isolated.
	router.IngestLine("dw-2", "LogNet: Join succeeded: OtherPlayer")

	st1, err := router.QueryPlayers(ctx, core.QueryTarget{
		InstanceID: "dw-1",
		GameID:     "dragonwilds",
		Meta:       map[string]string{"max_players": "8"},
	})
	if err != nil {
		t.Fatalf("QueryPlayers dw-1: %v", err)
	}
	if st1.Source != "log-parser" || st1.Online != 2 || st1.Max != 8 {
		t.Fatalf("unexpected dw-1 status: %+v", st1)
	}
	if len(st1.Players) != 2 || st1.Players[0].Name != "RuneKnight" || st1.Players[1].Name != "WizardTwo" {
		t.Fatalf("unexpected dw-1 players: %+v", st1.Players)
	}

	// Both leave formats for RuneKnight should cleanly remove once.
	router.IngestLine("dw-1", "2026-12-30T00:01:00Z LogNet: UChannel::Close: Player RuneKnight disconnected")
	router.IngestLine("dw-1", "2026-12-30T00:01:00Z [Dragonwilds] Player left: RuneKnight (online: 1/8)")

	st1, err = router.QueryPlayers(ctx, core.QueryTarget{InstanceID: "dw-1", GameID: "dragonwilds"})
	if err != nil {
		t.Fatalf("QueryPlayers dw-1 after leave: %v", err)
	}
	if st1.Online != 1 || st1.Players[0].Name != "WizardTwo" {
		t.Fatalf("expected 1 player (WizardTwo), got %+v", st1)
	}

	// Manual override and reset.
	router.SetManualCount("dw-1", 5)
	stManual, err := router.QueryPlayers(ctx, core.QueryTarget{InstanceID: "dw-1", GameID: "dragonwilds"})
	if err != nil {
		t.Fatalf("QueryPlayers manual: %v", err)
	}
	if stManual.Source != "manual" || stManual.Online != 5 {
		t.Fatalf("expected manual count 5, got %+v", stManual)
	}

	router.ClearManualCount("dw-1")
	stCleared, err := router.QueryPlayers(ctx, core.QueryTarget{InstanceID: "dw-1", GameID: "dragonwilds"})
	if err != nil {
		t.Fatalf("QueryPlayers after clear: %v", err)
	}
	if stCleared.Source != "log-parser" || stCleared.Online != 1 {
		t.Fatalf("expected restored log-parser count 1, got %+v", stCleared)
	}

	// Concurrent stress test for -race verification.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("Worker-%d", id)
			router.IngestLine("dw-race", "LogNet: Join succeeded: "+name)
			_, _ = router.QueryPlayers(ctx, core.QueryTarget{InstanceID: "dw-race", GameID: "dragonwilds"})
			router.IngestLine("dw-race", "LogNet: UChannel::Close: Player "+name+" disconnected")
		}(i)
	}
	wg.Wait()

	// Unknown game returns ErrNotImplemented.
	_, err = router.QueryPlayers(ctx, core.QueryTarget{InstanceID: "x", GameID: "unknown-game"})
	if !errors.Is(err, core.ErrNotImplemented) {
		t.Fatalf("expected ErrNotImplemented, got %v", err)
	}
}

func TestPalworldClient_MetricsMaxPlayersAndMetaFallback(t *testing.T) {
	serveMetrics := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "admin" || pass != "realmkeep-admin" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/api/players":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"players":[{"name":"PalOne","playerId":"p1","ping":12}]}`))
		case "/v1/api/info":
			// Real Palworld /v1/api/info omits maxplayers.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"v0.4.14","servername":"Real Palworld"}`))
		case "/v1/api/metrics":
			if !serveMetrics {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"serverfps":60,"currentplayernum":1,"maxplayernum":32}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	port, _ := strconv.Atoi(u.Port())

	router := NewRouter()
	st, err := router.QueryPlayers(context.Background(), core.QueryTarget{
		InstanceID: "pal-metrics",
		GameID:     "palworld",
		Address:    u.Hostname(),
		Port:       port,
		Password:   "realmkeep-admin",
		Meta:       map[string]string{"max_players": "16"},
	})
	if err != nil {
		t.Fatalf("QueryPlayers palworld with metrics: %v", err)
	}
	if st.Online != 1 || st.Max != 32 {
		t.Fatalf("expected online=1 max=32 from /v1/api/metrics, got online=%d max=%d", st.Online, st.Max)
	}

	// When /v1/api/metrics is unavailable, fall back to meta["max_players"].
	serveMetrics = false
	stFallback, err := router.QueryPlayers(context.Background(), core.QueryTarget{
		InstanceID: "pal-metrics",
		GameID:     "palworld",
		Address:    u.Hostname(),
		Port:       port,
		Password:   "realmkeep-admin",
		Meta:       map[string]string{"max_players": "16"},
	})
	if err != nil {
		t.Fatalf("QueryPlayers palworld fallback: %v", err)
	}
	if stFallback.Online != 1 || stFallback.Max != 16 {
		t.Fatalf("expected online=1 max=16 from meta fallback, got online=%d max=%d", stFallback.Online, stFallback.Max)
	}
}

func TestDragonwildsLogTracker_UE5DisconnectsAndReset(t *testing.T) {
	router := NewRouter()
	ctx := context.Background()

	router.IngestLine("dw-ue5", "[2026.01.01-12.00.00:000][1]LogNet: Join succeeded: Alice")
	router.IngestLine("dw-ue5", "[2026.01.01-12.00.05:000][2]LogNet: Join succeeded: Bob")

	// Actor channel close (ChIndex == 2) must NOT decrement players.
	router.IngestLine("dw-ue5", "[2026.01.01-12.00.10:000][3]LogNet: UChannel::Close: Sending CloseBunch. ChIndex == 2. Name: [UChannel] ChIndex: 2")
	st, err := router.QueryPlayers(ctx, core.QueryTarget{InstanceID: "dw-ue5", GameID: "dragonwilds"})
	if err != nil || st.Online != 2 {
		t.Fatalf("expected 2 players after non-control ChIndex close, got %+v err=%v", st, err)
	}

	// Real UE5 user-choice disconnect removes Alice by name.
	router.IngestLine("dw-ue5", "[2026.01.01-12.01.00:000][4]LogNet: Alice disconnected by user choice")
	st, err = router.QueryPlayers(ctx, core.QueryTarget{InstanceID: "dw-ue5", GameID: "dragonwilds"})
	if err != nil || st.Online != 1 || st.Players[0].Name != "Bob" {
		t.Fatalf("expected 1 player (Bob) after Alice user-choice disconnect, got %+v err=%v", st, err)
	}

	// Real UE5 control channel CloseBunch (ChIndex == 0) removes remaining player.
	router.IngestLine("dw-ue5", "[2026.01.01-12.02.00:000][5]LogNet: UChannel::Close: Sending CloseBunch. ChIndex == 0. Name: [UChannel] ChIndex: 0, Closing: 0 [UNetConnection] RemoteAddr: 1.2.3.4:5555")
	st, err = router.QueryPlayers(ctx, core.QueryTarget{InstanceID: "dw-ue5", GameID: "dragonwilds"})
	if err != nil || st.Online != 0 {
		t.Fatalf("expected 0 players after ChIndex 0 CloseBunch, got %+v err=%v", st, err)
	}

	// Reset clears both tracked players and manual overrides.
	router.IngestLine("dw-ue5", "LogNet: Join succeeded: Charlie")
	router.SetManualCount("dw-ue5", 4)
	router.Reset("dw-ue5")
	st, err = router.QueryPlayers(ctx, core.QueryTarget{InstanceID: "dw-ue5", GameID: "dragonwilds"})
	if err != nil || st.Online != 0 || st.Source != "log-parser" {
		t.Fatalf("expected clean 0 log-parser state after Reset, got %+v err=%v", st, err)
	}
}

func TestMinecraftClient_RCONUnrecognizedListOutputReturnsError(t *testing.T) {
	rconPort, cleanup := startMockRCONServer(t, "mc-pass", "EssentialsX online: [Admin] Steve")
	defer cleanup()

	client := &MinecraftClient{Timeout: 2 * time.Second}
	_, err := client.QueryPlayers(context.Background(), core.QueryTarget{
		InstanceID: "mc-plugin",
		GameID:     "minecraft",
		Address:    "127.0.0.1",
		Password:   "mc-pass",
		Meta: map[string]string{
			"rcon_port":   strconv.Itoa(rconPort),
			"prefer_rcon": "true",
		},
	})
	if err == nil {
		t.Fatal("expected error for unrecognized minecraft list output instead of silent 0 players")
	}

	// Colorized standard list output still parses cleanly.
	rconPort2, cleanup2 := startMockRCONServer(t, "mc-pass", "§aThere are 1 of a max of 20 players online: §fSteve")
	defer cleanup2()
	st, err := client.QueryPlayers(context.Background(), core.QueryTarget{
		InstanceID: "mc-color",
		GameID:     "minecraft",
		Address:    "127.0.0.1",
		Password:   "mc-pass",
		Meta: map[string]string{
			"rcon_port":   strconv.Itoa(rconPort2),
			"prefer_rcon": "true",
		},
	})
	if err != nil {
		t.Fatalf("expected colorized list output to parse, got err=%v", err)
	}
	if st.Online != 1 || st.Max != 20 || len(st.Players) != 1 || st.Players[0].Name != "Steve" {
		t.Fatalf("unexpected parsed status: %+v", st)
	}
}
