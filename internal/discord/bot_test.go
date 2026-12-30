package discord_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Ehan1213/realmkeep/internal/backup"
	"github.com/Ehan1213/realmkeep/internal/catalog"
	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/diagnose"
	"github.com/Ehan1213/realmkeep/internal/discord"
	"github.com/Ehan1213/realmkeep/internal/store"
	"github.com/Ehan1213/realmkeep/internal/trace"
	"github.com/bwmarrin/discordgo"
)

// --- Fake Discord Session ---

type interactionResponseRecord struct {
	Interaction *discordgo.Interaction
	Resp        *discordgo.InteractionResponse
}

type followupRecord struct {
	Interaction *discordgo.Interaction
	Wait        bool
	Data        *discordgo.WebhookParams
}

type sentMessageRecord struct {
	ChannelID string
	Data      *discordgo.MessageSend
}

type editedMessageRecord struct {
	Edit *discordgo.MessageEdit
}

type fakeSession struct {
	mu sync.Mutex

	opened bool
	closed bool

	registeredGuildID  string
	registeredCommands []*discordgo.ApplicationCommand
	handlers           []interface{}

	responses []interactionResponseRecord
	followups []followupRecord
	sentMsgs  []sentMessageRecord
	edited    []editedMessageRecord
	pinned    []string
	channel   map[string][]*discordgo.Message
	nextMsgID int
	pinErr    error
	sendErr   error

	onOpen                func() error
	onInteractionRespond  func(interaction *discordgo.Interaction, resp *discordgo.InteractionResponse) error
	onFollowupCreate      func(interaction *discordgo.Interaction, data *discordgo.WebhookParams) error
	removedHandlerCounter int
}

var _ discord.Session = (*fakeSession)(nil)

func newFakeSession() *fakeSession {
	return &fakeSession{
		channel: make(map[string][]*discordgo.Message),
	}
}

func (f *fakeSession) Open() error {
	f.mu.Lock()
	hook := f.onOpen
	f.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = true
	return nil
}

func (f *fakeSession) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeSession) ApplicationCommandBulkOverwrite(_ string, guildID string, commands []*discordgo.ApplicationCommand, _ ...discordgo.RequestOption) ([]*discordgo.ApplicationCommand, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registeredGuildID = guildID
	f.registeredCommands = append([]*discordgo.ApplicationCommand(nil), commands...)
	return commands, nil
}

func (f *fakeSession) InteractionRespond(interaction *discordgo.Interaction, resp *discordgo.InteractionResponse, _ ...discordgo.RequestOption) error {
	f.mu.Lock()
	hook := f.onInteractionRespond
	f.responses = append(f.responses, interactionResponseRecord{Interaction: interaction, Resp: resp})
	f.mu.Unlock()
	if hook != nil {
		return hook(interaction, resp)
	}
	return nil
}

func (f *fakeSession) FollowupMessageCreate(interaction *discordgo.Interaction, wait bool, data *discordgo.WebhookParams, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	hook := f.onFollowupCreate
	f.followups = append(f.followups, followupRecord{Interaction: interaction, Wait: wait, Data: data})
	f.mu.Unlock()
	if hook != nil {
		if err := hook(interaction, data); err != nil {
			return nil, err
		}
	}
	return &discordgo.Message{ID: "followup-1"}, nil
}

func (f *fakeSession) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return nil, f.sendErr
	}
	f.nextMsgID++
	msgID := "msg-" + string(rune('0'+f.nextMsgID))
	f.sentMsgs = append(f.sentMsgs, sentMessageRecord{ChannelID: channelID, Data: data})
	msg := &discordgo.Message{
		ID:         msgID,
		ChannelID:  channelID,
		Content:    data.Content,
		Embeds:     data.Embeds,
		Components: data.Components,
	}
	f.channel[channelID] = append(f.channel[channelID], msg)
	return msg, nil
}

func (f *fakeSession) ChannelMessageEditComplex(m *discordgo.MessageEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edited = append(f.edited, editedMessageRecord{Edit: m})
	msgs := f.channel[m.Channel]
	for _, existing := range msgs {
		if existing.ID == m.ID {
			if m.Embeds != nil {
				existing.Embeds = *m.Embeds
			}
			if m.Components != nil {
				existing.Components = *m.Components
			}
			return existing, nil
		}
	}
	return nil, errors.New("message not found")
}

func (f *fakeSession) ChannelMessagePin(channelID, messageID string, _ ...discordgo.RequestOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pinErr != nil {
		return f.pinErr
	}
	f.pinned = append(f.pinned, channelID+":"+messageID)
	for _, m := range f.channel[channelID] {
		if m.ID == messageID {
			m.Pinned = true
		}
	}
	return nil
}

func (f *fakeSession) ChannelMessages(channelID string, _ int, _, _, _ string, _ ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*discordgo.Message(nil), f.channel[channelID]...), nil
}

func (f *fakeSession) AddHandler(handler interface{}) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers = append(f.handlers, handler)
	return func() {
		f.mu.Lock()
		f.removedHandlerCounter++
		f.mu.Unlock()
	}
}

func (f *fakeSession) dispatchGatewayEvent(ev interface{}) {
	f.mu.Lock()
	handlers := append([]interface{}(nil), f.handlers...)
	f.mu.Unlock()
	for _, h := range handlers {
		switch e := ev.(type) {
		case *discordgo.Ready:
			if fn, ok := h.(func(*discordgo.Session, *discordgo.Ready)); ok {
				fn(nil, e)
			}
		case *discordgo.Connect:
			if fn, ok := h.(func(*discordgo.Session, *discordgo.Connect)); ok {
				fn(nil, e)
			}
		case *discordgo.Disconnect:
			if fn, ok := h.(func(*discordgo.Session, *discordgo.Disconnect)); ok {
				fn(nil, e)
			}
		case *discordgo.Resumed:
			if fn, ok := h.(func(*discordgo.Session, *discordgo.Resumed)); ok {
				fn(nil, e)
			}
		}
	}
}

func (f *fakeSession) dispatchInteraction(ic *discordgo.InteractionCreate) {
	f.mu.Lock()
	handlers := append([]interface{}(nil), f.handlers...)
	f.mu.Unlock()
	for _, h := range handlers {
		if fn, ok := h.(func(*discordgo.Session, *discordgo.InteractionCreate)); ok {
			fn(nil, ic)
		}
	}
}

func (f *fakeSession) lastResponse() interactionResponseRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.responses[len(f.responses)-1]
}

func (f *fakeSession) lastFollowup() followupRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.followups[len(f.followups)-1]
}

// --- Fake Docker / Query ---

type fakeContainer struct {
	info core.ContainerInfo
	logs []string
}

type fakeDocker struct {
	mu         sync.Mutex
	containers map[string]*fakeContainer
	execCmds   [][]string
	execStdout string
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		containers: make(map[string]*fakeContainer),
	}
}

func (d *fakeDocker) Deploy(_ context.Context, req core.DeployRequest) (*core.ContainerInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.MkdirAll(req.WorkDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(req.WorkDir, "compose.yml"), req.ComposeYAML, 0o640); err != nil {
		return nil, err
	}
	c := &fakeContainer{
		info: core.ContainerInfo{
			ID:          "ctr-" + req.InstanceID,
			Name:        "realmkeep-" + req.InstanceID,
			ImageDigest: "sha256:" + strings.Repeat("b", 64),
			State:       "created",
			Health:      "none",
		},
	}
	d.containers[req.InstanceID] = c
	cp := c.info
	return &cp, nil
}

func (d *fakeDocker) Start(_ context.Context, instanceID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.containers[instanceID]
	if !ok {
		return core.ErrNotFound
	}
	c.info.State = "running"
	c.info.ExitCode = 0
	c.info.Health = "healthy"
	c.info.StartedAt = time.Now().UTC()
	return nil
}

func (d *fakeDocker) Stop(_ context.Context, instanceID string, _ time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.containers[instanceID]
	if !ok {
		return core.ErrNotFound
	}
	c.info.State = "exited"
	c.info.ExitCode = 0
	c.info.Health = "none"
	return nil
}

func (d *fakeDocker) Restart(ctx context.Context, instanceID string, timeout time.Duration) error {
	if err := d.Stop(ctx, instanceID, timeout); err != nil {
		return err
	}
	return d.Start(ctx, instanceID)
}

func (d *fakeDocker) Remove(_ context.Context, instanceID string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.containers, instanceID)
	return nil
}

func (d *fakeDocker) Inspect(_ context.Context, instanceID string) (*core.ContainerInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.containers[instanceID]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := c.info
	return &cp, nil
}

func (d *fakeDocker) Stats(_ context.Context, _ string) (*core.ContainerStats, error) {
	return &core.ContainerStats{CPUPercent: 12.5, MemoryUsageMB: 1024, MemoryLimitMB: 4096}, nil
}

func (d *fakeDocker) Logs(_ context.Context, instanceID string, _ core.LogOptions) (io.ReadCloser, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.containers[instanceID]
	if !ok {
		return nil, core.ErrNotFound
	}
	return io.NopCloser(strings.NewReader(strings.Join(c.logs, "\n"))), nil
}

func (d *fakeDocker) Exec(_ context.Context, _ string, cmd []string) (*core.ExecResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.execCmds = append(d.execCmds, append([]string(nil), cmd...))
	out := "Executed: " + strings.Join(cmd, " ")
	if d.execStdout != "" {
		out = d.execStdout
	}
	return &core.ExecResult{
		ExitCode: 0,
		Stdout:   out,
	}, nil
}

func (d *fakeDocker) PullImage(_ context.Context, _ string) (string, error) {
	return "sha256:" + strings.Repeat("c", 64), nil
}

type fakeQuery struct {
	mu      sync.Mutex
	players map[string]core.PlayerStatus
	onQuery func(ctx context.Context, target core.QueryTarget)
}

func newFakeQuery() *fakeQuery {
	return &fakeQuery{
		players: make(map[string]core.PlayerStatus),
	}
}

func (q *fakeQuery) setPlayers(instanceID string, online, max int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.players[instanceID] = core.PlayerStatus{
		Online:      online,
		Max:         max,
		Source:      "slp",
		CollectedAt: time.Now().UTC(),
	}
}

func (q *fakeQuery) QueryPlayers(ctx context.Context, target core.QueryTarget) (*core.PlayerStatus, error) {
	q.mu.Lock()
	hook := q.onQuery
	q.mu.Unlock()
	if hook != nil {
		hook(ctx, target)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if ps, ok := q.players[target.InstanceID]; ok {
		cp := ps
		return &cp, nil
	}
	return &core.PlayerStatus{Online: 0, Max: 20, Source: "slp", CollectedAt: time.Now().UTC()}, nil
}

// --- Test Harness ---

type testEnv struct {
	ctx    context.Context
	cancel context.CancelFunc
	store  *store.SQLiteStore
	traces *trace.RingStore
	svc    *core.Service
	docker *fakeDocker
	query  *fakeQuery
	sess   *fakeSession
	cfg    discord.BotConfig
	bot    *discord.Bot
}

func newTestEnv(t *testing.T, ramTotalMB int64) *testEnv {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cat, err := catalog.NewRegistry()
	if err != nil {
		t.Fatalf("load catalog: %v", err)
	}

	tmpDir := t.TempDir()
	bkpDest := &backup.LocalDestination{
		BaseDir: filepath.Join(tmpDir, "backups"),
		DiskSpaceFunc: func(string) (uint64, uint64, error) {
			return 100 << 30, 80 << 30, nil
		},
		ChownFunc: func(string, int, int) error { return nil },
	}

	dk := newFakeDocker()
	q := newFakeQuery()
	tr := trace.NewRingStore(500, nil, true)

	svc, err := core.NewService(core.Dependencies{
		Store:           st,
		Docker:          dk,
		Query:           q,
		BackupDest:      bkpDest,
		Catalog:         cat,
		Translator:      diagnose.NewTranslator(),
		TraceStore:      tr,
		StartupTimeout:  5 * time.Second,
		HealthPollEvery: 5 * time.Millisecond,
		ChownFunc:       func(string, int, int) error { return nil },
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	profJSON, _ := json.Marshal(core.HostProfile{
		Hostname:   "realmhost",
		RAMTotalMB: ramTotalMB,
		Interfaces: []core.NetworkInterface{
			{Name: "eth0", IsUp: true, Addresses: []string{"192.168.1.50/24"}},
		},
	})

	err = svc.RegisterHost(ctx, core.Actor{Type: core.ActorSystem, ID: "test"}, &core.Host{
		ID:          "local",
		Name:        "Local Homelab",
		Hostname:    "realmhost",
		RAMTotalMB:  ramTotalMB,
		DataPath:    filepath.Join(tmpDir, "games"),
		BackupPath:  filepath.Join(tmpDir, "backups"),
		IsLocal:     true,
		ProfileJSON: string(profJSON),
	})
	if err != nil {
		t.Fatalf("register host: %v", err)
	}

	cfg := discord.BotConfig{
		Enabled:             true,
		Token:               "Bot test-token",
		GuildID:             "guild-1",
		StatusChannelID:     "chan-status",
		AdminAlertChannelID: "chan-alerts",
		PlayerRoleID:        "role-player",
		AdminRoleID:         "role-admin",
	}
	sess := newFakeSession()
	bot := discord.NewBotWithSession(cfg, svc, sess)
	svc.ReplaceNotifier(bot)

	return &testEnv{
		ctx:    ctx,
		cancel: cancel,
		store:  st,
		traces: tr,
		svc:    svc,
		docker: dk,
		query:  q,
		sess:   sess,
		cfg:    cfg,
		bot:    bot,
	}
}

func makeMember(userID string, roles ...string) *discordgo.Member {
	return &discordgo.Member{
		User:  &discordgo.User{ID: userID, Username: userID},
		Roles: roles,
	}
}

func slashInteraction(name string, member *discordgo.Member, opts ...*discordgo.ApplicationCommandInteractionDataOption) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			ID:     "int-" + name,
			Type:   discordgo.InteractionApplicationCommand,
			Member: member,
			Data: discordgo.ApplicationCommandInteractionData{
				Name:    name,
				Options: opts,
			},
		},
	}
}

func buttonInteraction(customID string, member *discordgo.Member) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{
		Interaction: &discordgo.Interaction{
			ID:     "int-btn-" + customID,
			Type:   discordgo.InteractionMessageComponent,
			Member: member,
			Data: discordgo.MessageComponentInteractionData{
				CustomID:      customID,
				ComponentType: discordgo.ButtonComponent,
			},
		},
	}
}

func strOpt(name, val string) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{
		Name:  name,
		Type:  discordgo.ApplicationCommandOptionString,
		Value: val,
	}
}

func boolOpt(name string, val bool) *discordgo.ApplicationCommandInteractionDataOption {
	return &discordgo.ApplicationCommandInteractionDataOption{
		Name:  name,
		Type:  discordgo.ApplicationCommandOptionBoolean,
		Value: val,
	}
}

// --- Tests ---

func TestBotDisabledAndUnstartedBehavior(t *testing.T) {
	disabled := discord.NewBot(discord.BotConfig{Enabled: false})
	if disabled.Name() != "discord" {
		t.Fatalf("expected Name() == discord, got %q", disabled.Name())
	}
	if err := disabled.Start(context.Background()); err != nil {
		t.Fatalf("disabled Start returned error: %v", err)
	}
	if err := disabled.Send(context.Background(), core.NotificationEvent{Type: "rollback_alert"}); err != nil {
		t.Fatalf("disabled Send returned error: %v", err)
	}

	unstarted := discord.NewBot(discord.BotConfig{
		Enabled:             true,
		AdminAlertChannelID: "chan-alerts",
	})
	if err := unstarted.Send(context.Background(), core.NotificationEvent{Type: "rollback_alert"}); err == nil {
		t.Fatal("expected error from enabled bot Send when session is not started")
	}
}

func TestBotStartRegisters8SlashCommandsAndPinnedStatusEmbed(t *testing.T) {
	env := newTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorCLI, ID: "setup"}

	mc, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-main",
		GameID:           "minecraft",
		DisplayName:      "Survival SMP",
		RAMReservationMB: 4096,
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy mc: %v", err)
	}
	mc.CurrentVersion = "1.21.4"
	mc.AvailableVersion = "1.21.5"
	mc.UpdateAvailable = true
	if err := env.store.UpdateInstance(env.ctx, mc); err != nil {
		t.Fatalf("update mc flags: %v", err)
	}
	env.query.setPlayers(mc.ID, 3, 20)

	_, _, err = env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "dw-realm",
		GameID:           "dragonwilds",
		DisplayName:      "Dragonwilds Co-op",
		RAMReservationMB: 2048,
		Config:           map[string]string{"OWNER_ID": "76561198000000001"},
		StartAfterDeploy: false,
	})
	if err != nil {
		t.Fatalf("deploy dw: %v", err)
	}

	env.bot.SetRefreshInterval(50 * time.Millisecond)
	if err := env.bot.Start(env.ctx); err != nil {
		t.Fatalf("bot start: %v", err)
	}
	t.Cleanup(func() { _ = env.bot.Stop() })

	// Verify all 8 slash commands were registered.
	env.sess.mu.Lock()
	cmds := append([]*discordgo.ApplicationCommand(nil), env.sess.registeredCommands...)
	guildID := env.sess.registeredGuildID
	opened := env.sess.opened
	pinned := append([]string(nil), env.sess.pinned...)
	sentMsgs := append([]sentMessageRecord(nil), env.sess.sentMsgs...)
	env.sess.mu.Unlock()

	if !opened {
		t.Fatal("expected session Open() to be called")
	}
	if guildID != "guild-1" {
		t.Fatalf("expected guild_id guild-1, got %q", guildID)
	}
	if len(cmds) != 8 {
		t.Fatalf("expected 8 slash commands, got %d", len(cmds))
	}
	wantCmds := map[string]bool{
		"status": true, "join": true, "start": true, "stop": true,
		"restart": true, "backup": true, "update": true, "rcon": true,
	}
	for _, c := range cmds {
		delete(wantCmds, c.Name)
	}
	if len(wantCmds) != 0 {
		t.Fatalf("missing slash commands: %v", wantCmds)
	}

	// Verify initial status embed was sent and pinned.
	if len(sentMsgs) != 1 || sentMsgs[0].ChannelID != "chan-status" {
		t.Fatalf("expected 1 status message in chan-status, got %d", len(sentMsgs))
	}
	if len(pinned) != 1 {
		t.Fatalf("expected 1 pinned status message, got %v", pinned)
	}
	emb := sentMsgs[0].Data.Embeds[0]
	if !strings.Contains(emb.Description, "4096 / 14336 MB") {
		t.Fatalf("expected RAM headroom '4096 / 14336 MB' in embed description, got %q", emb.Description)
	}
	if len(emb.Fields) != 2 {
		t.Fatalf("expected 2 instance fields, got %d", len(emb.Fields))
	}

	var foundMC, foundDW bool
	for _, f := range emb.Fields {
		if strings.Contains(f.Name, "mc-main") {
			foundMC = true
			if !strings.Contains(f.Name, "Update Available") && !strings.Contains(f.Value, "Update Available") {
				t.Fatalf("expected Update Available badge on mc-main field: %+v", f)
			}
			if !strings.Contains(f.Value, "3/20") || !strings.Contains(f.Value, "Online") {
				t.Fatalf("expected online 3/20 status on mc-main field: %q", f.Value)
			}
		}
		if strings.Contains(f.Name, "dw-realm") {
			foundDW = true
			if !strings.Contains(f.Value, "Sleeping") {
				t.Fatalf("expected Sleeping status on dw-realm field: %q", f.Value)
			}
		}
	}
	if !foundMC || !foundDW {
		t.Fatalf("missing instance fields (mc=%v dw=%v)", foundMC, foundDW)
	}

	// Verify interactive buttons on action rows.
	var customIDs []string
	for _, comp := range sentMsgs[0].Data.Components {
		row, ok := comp.(discordgo.ActionsRow)
		if !ok {
			t.Fatalf("expected ActionsRow component, got %T", comp)
		}
		for _, inner := range row.Components {
			btn, ok := inner.(discordgo.Button)
			if !ok {
				t.Fatalf("expected Button component, got %T", inner)
			}
			customIDs = append(customIDs, btn.CustomID)
		}
	}
	joinedIDs := strings.Join(customIDs, ",")
	for _, want := range []string{"rk:wake:mc-main", "rk:join:mc-main", "rk:wake:dw-realm", "rk:join:dw-realm"} {
		if !strings.Contains(joinedIDs, want) {
			t.Fatalf("missing button custom_id %q in %q", want, joinedIDs)
		}
	}

	// Wait for at least one periodic refresh edit without sending duplicate messages.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		env.sess.mu.Lock()
		editCount := len(env.sess.edited)
		sendCount := len(env.sess.sentMsgs)
		env.sess.mu.Unlock()
		if editCount >= 1 {
			if sendCount != 1 {
				t.Fatalf("expected periodic refresh to edit existing message, got %d sends", sendCount)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for periodic status embed edit")
}

func TestWakeButtonWithRAMEvictionAndEphemeralJoinCard(t *testing.T) {
	// 8192 MB total -> 1536 MB OS reserve -> 6656 MB usable RAM.
	env := newTestEnv(t, 8192)
	actor := core.Actor{Type: core.ActorCLI, ID: "setup"}

	// Set DDNS domain for Join Info card.
	if err := env.svc.SetSetting(env.ctx, actor, core.Setting{
		Key:   "network.ddns_domain",
		Value: "play.realmkeep.example",
	}); err != nil {
		t.Fatalf("set ddns: %v", err)
	}

	// Idle 0-player Minecraft server using 4096 MB.
	mc, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-idle",
		GameID:           "minecraft",
		DisplayName:      "Idle SMP",
		RAMReservationMB: 4096,
		Config:           map[string]string{"MODPACK": "https://modrinth.com/modpack/fabric-plus"},
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy mc-idle: %v", err)
	}
	mc.CurrentVersion = "1.21.4"
	_ = env.store.UpdateInstance(env.ctx, mc)
	env.query.setPlayers(mc.ID, 0, 20)

	// Stopped Dragonwilds server needing 4096 MB (4096 + 4096 > 6656 -> must evict mc-idle).
	dw, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "dw-coop",
		GameID:           "dragonwilds",
		DisplayName:      "Ashenfalls Co-op",
		RAMReservationMB: 4096,
		Config: map[string]string{
			"OWNER_ID":         "76561198000000001",
			"DefaultWorldName": "Ashenfalls",
		},
		StartAfterDeploy: false,
	})
	if err != nil {
		t.Fatalf("deploy dw-coop: %v", err)
	}
	dw.CurrentVersion = "0.8.1"
	_ = env.store.UpdateInstance(env.ctx, dw)

	if err := env.bot.Start(env.ctx); err != nil {
		t.Fatalf("bot start: %v", err)
	}
	t.Cleanup(func() { _ = env.bot.Stop() })

	player := makeMember("player-1", "role-player")

	// 1. Click [▶ Wake Server] for dw-coop.
	env.sess.dispatchInteraction(buttonInteraction("rk:wake:dw-coop", player))

	resp := env.sess.lastResponse()
	if resp.Resp.Type != discordgo.InteractionResponseDeferredChannelMessageWithSource {
		t.Fatalf("expected deferred interaction response, got %v", resp.Resp.Type)
	}
	followup := env.sess.lastFollowup()
	if followup.Data.Flags&discordgo.MessageFlagsEphemeral == 0 {
		t.Fatal("expected ephemeral followup for wake button")
	}
	if !strings.Contains(followup.Data.Content, "Ashenfalls Co-op") || !strings.Contains(followup.Data.Content, "mc-idle") {
		t.Fatalf("expected wake + eviction feedback in followup, got %q", followup.Data.Content)
	}

	gotDW, err := env.store.GetInstance(env.ctx, dw.ID)
	if err != nil || gotDW.Status != core.StatusRunning {
		t.Fatalf("expected dw-coop running after wake, got %v (err=%v)", gotDW, err)
	}
	gotMC, err := env.store.GetInstance(env.ctx, mc.ID)
	if err != nil || gotMC.Status != core.StatusStopped {
		t.Fatalf("expected mc-idle stopped after eviction, got %v (err=%v)", gotMC, err)
	}

	// 2. Click [📋 Join Info] on Dragonwilds -> verify immediate deferred ephemeral ACK + ephemeral Join Card followup.
	env.sess.dispatchInteraction(buttonInteraction("rk:join:dw-coop", player))
	joinResp := env.sess.lastResponse()
	if joinResp.Resp.Type != discordgo.InteractionResponseDeferredChannelMessageWithSource {
		t.Fatalf("expected deferred join response, got %v", joinResp.Resp.Type)
	}
	if joinResp.Resp.Data.Flags&discordgo.MessageFlagsEphemeral == 0 {
		t.Fatal("expected ephemeral deferred Join Info ACK")
	}
	joinFollowup := env.sess.lastFollowup()
	if joinFollowup.Data.Flags&discordgo.MessageFlagsEphemeral == 0 {
		t.Fatal("expected ephemeral Join Info followup")
	}
	if len(joinFollowup.Data.Embeds) == 0 {
		t.Fatal("expected Join Card embed in followup")
	}
	joinEmbed := joinFollowup.Data.Embeds[0]
	var joinText strings.Builder
	joinText.WriteString(joinEmbed.Title + "\n")
	for _, f := range joinEmbed.Fields {
		joinText.WriteString(f.Name + ": " + f.Value + "\n")
	}
	gotJoin := joinText.String()
	for _, want := range []string{"Ashenfalls Co-op", "play.realmkeep.example:7777", "0.8.1", "Dragonwilds", "Ashenfalls"} {
		if !strings.Contains(gotJoin, want) {
			t.Fatalf("expected %q in Dragonwilds Join Card, got:\n%s", want, gotJoin)
		}
	}

	// 3. Slash /join on Minecraft -> verify deferred ephemeral ACK + MODPACK URL in followup embed.
	env.sess.dispatchInteraction(slashInteraction("join", player, strOpt("server", "mc-idle")))
	mcJoinResp := env.sess.lastResponse()
	if mcJoinResp.Resp.Type != discordgo.InteractionResponseDeferredChannelMessageWithSource {
		t.Fatalf("expected deferred /join response, got %v", mcJoinResp.Resp.Type)
	}
	if mcJoinResp.Resp.Data.Flags&discordgo.MessageFlagsEphemeral == 0 {
		t.Fatal("expected ephemeral deferred /join ACK")
	}
	mcJoinFollowup := env.sess.lastFollowup()
	if mcJoinFollowup.Data.Flags&discordgo.MessageFlagsEphemeral == 0 {
		t.Fatal("expected ephemeral /join followup")
	}
	if len(mcJoinFollowup.Data.Embeds) == 0 {
		t.Fatal("expected Minecraft Join Card embed in followup")
	}
	var mcJoinText strings.Builder
	for _, f := range mcJoinFollowup.Data.Embeds[0].Fields {
		mcJoinText.WriteString(f.Name + ": " + f.Value + "\n")
	}
	if !strings.Contains(mcJoinText.String(), "https://modrinth.com/modpack/fabric-plus") {
		t.Fatalf("expected MODPACK URL in Minecraft Join Card, got:\n%s", mcJoinText.String())
	}
	if !strings.Contains(mcJoinText.String(), "play.realmkeep.example:25565") {
		t.Fatalf("expected DDNS:25565 in Minecraft Join Card, got:\n%s", mcJoinText.String())
	}
}

func TestRBACEnforcementPlayerVsAdmin(t *testing.T) {
	env := newTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorCLI, ID: "setup"}

	mc, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-rbac",
		GameID:           "minecraft",
		DisplayName:      "RBAC SMP",
		RAMReservationMB: 4096,
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy mc-rbac: %v", err)
	}

	if err := env.bot.Start(env.ctx); err != nil {
		t.Fatalf("bot start: %v", err)
	}
	t.Cleanup(func() { _ = env.bot.Stop() })

	outsider := makeMember("outsider-1", "some-other-role")
	player := makeMember("player-1", "role-player")
	admin := makeMember("admin-1", "role-admin")

	// Outsider denied on /status and buttons.
	env.sess.dispatchInteraction(slashInteraction("status", outsider))
	r := env.sess.lastResponse()
	if r.Resp.Data.Flags&discordgo.MessageFlagsEphemeral == 0 || !strings.Contains(r.Resp.Data.Content, "Permission denied") {
		t.Fatalf("expected ephemeral permission denied for outsider /status, got %+v", r.Resp.Data)
	}

	// @Player denied on admin-only commands: /restart, /backup, /update, /rcon, /stop force:true.
	adminOnly := []*discordgo.InteractionCreate{
		slashInteraction("restart", player, strOpt("server", "mc-rbac")),
		slashInteraction("backup", player, strOpt("server", "mc-rbac")),
		slashInteraction("update", player, strOpt("server", "mc-rbac")),
		slashInteraction("rcon", player, strOpt("server", "mc-rbac"), strOpt("command", "list")),
		slashInteraction("stop", player, strOpt("server", "mc-rbac"), boolOpt("force", true)),
	}
	for _, ic := range adminOnly {
		env.sess.dispatchInteraction(ic)
		resp := env.sess.lastResponse()
		if resp.Resp.Type != discordgo.InteractionResponseChannelMessageWithSource {
			t.Fatalf("expected immediate permission denied for %s, got %v", ic.ApplicationCommandData().Name, resp.Resp.Type)
		}
		if resp.Resp.Data.Flags&discordgo.MessageFlagsEphemeral == 0 {
			t.Fatalf("expected ephemeral flag on denied %s", ic.ApplicationCommandData().Name)
		}
		if !strings.Contains(resp.Resp.Data.Content, "Permission denied") {
			t.Fatalf("expected permission denied text on %s, got %q", ic.ApplicationCommandData().Name, resp.Resp.Data.Content)
		}
	}

	// @Player blocked from /stop when players are online (> 0).
	env.query.setPlayers(mc.ID, 2, 20)
	env.sess.dispatchInteraction(slashInteraction("stop", player, strOpt("server", "mc-rbac")))
	stopFail := env.sess.lastFollowup()
	if !strings.Contains(stopFail.Data.Content, "players are online") {
		t.Fatalf("expected players-online denial for @Player /stop, got %q", stopFail.Data.Content)
	}
	gotMC, _ := env.store.GetInstance(env.ctx, mc.ID)
	if gotMC.Status != core.StatusRunning {
		t.Fatalf("expected mc-rbac still running after denied stop, got %s", gotMC.Status)
	}

	// @Admin CAN force-stop even with players online.
	env.sess.dispatchInteraction(slashInteraction("stop", admin, strOpt("server", "mc-rbac"), boolOpt("force", true)))
	forceResp := env.sess.lastFollowup()
	if !strings.Contains(forceResp.Data.Content, "Stopped") {
		t.Fatalf("expected @Admin force stop success, got %q", forceResp.Data.Content)
	}
	gotMC, _ = env.store.GetInstance(env.ctx, mc.ID)
	if gotMC.Status != core.StatusStopped {
		t.Fatalf("expected mc-rbac stopped after admin force stop, got %s", gotMC.Status)
	}

	// @Player CAN /start and then /stop when 0 players are online.
	env.sess.dispatchInteraction(slashInteraction("start", player, strOpt("server", "mc-rbac")))
	gotMC, _ = env.store.GetInstance(env.ctx, mc.ID)
	if gotMC.Status != core.StatusRunning {
		t.Fatalf("expected mc-rbac running after @Player /start, got %s", gotMC.Status)
	}

	env.query.setPlayers(mc.ID, 0, 20)
	env.sess.dispatchInteraction(slashInteraction("stop", player, strOpt("server", "mc-rbac")))
	stopOK := env.sess.lastFollowup()
	if !strings.Contains(stopOK.Data.Content, "Stopped") {
		t.Fatalf("expected @Player /stop with 0 players to succeed, got %q", stopOK.Data.Content)
	}

	// @Admin CAN run /restart, /backup, /update, /rcon.
	env.sess.dispatchInteraction(slashInteraction("start", admin, strOpt("server", "mc-rbac")))
	env.sess.dispatchInteraction(slashInteraction("restart", admin, strOpt("server", "mc-rbac")))
	if !strings.Contains(env.sess.lastFollowup().Data.Content, "Restarted") {
		t.Fatalf("expected @Admin /restart success, got %q", env.sess.lastFollowup().Data.Content)
	}

	env.sess.dispatchInteraction(slashInteraction("backup", admin, strOpt("server", "mc-rbac"), strOpt("tag", "pre-event")))
	if !strings.Contains(env.sess.lastFollowup().Data.Content, "Created backup") {
		t.Fatalf("expected @Admin /backup success, got %q", env.sess.lastFollowup().Data.Content)
	}

	env.sess.dispatchInteraction(slashInteraction("update", admin, strOpt("server", "mc-rbac")))
	if !strings.Contains(env.sess.lastFollowup().Data.Content, "Updated") {
		t.Fatalf("expected @Admin /update success, got %q", env.sess.lastFollowup().Data.Content)
	}

	env.sess.dispatchInteraction(slashInteraction("rcon", admin, strOpt("server", "mc-rbac"), strOpt("command", "say hello")))
	rconFollowup := env.sess.lastFollowup()
	if !strings.Contains(rconFollowup.Data.Content, "RCON result") {
		t.Fatalf("expected @Admin /rcon success, got %q", rconFollowup.Data.Content)
	}

	// Verify audit trail recorded ActorDiscord entries.
	audits, err := env.svc.ListAudit(env.ctx, 50)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	var discordAuditCount int
	for _, a := range audits {
		if a.ActorType == core.ActorDiscord {
			discordAuditCount++
		}
	}
	if discordAuditCount == 0 {
		t.Fatal("expected audit_log entries with actor_type=discord")
	}
}

func TestNotifierSendAlerts(t *testing.T) {
	env := newTestEnv(t, 16384)

	diag := &core.CrashDiagnosis{
		Code:       "OOM_KILLED",
		Title:      "Server ran out of memory (exit 137)",
		Summary:    "The Linux kernel terminated the server due to memory exhaustion.",
		Suggestion: "Increase RAM limit or stop an idle server.",
		ExitCode:   137,
		LogTail:    []string{"[ERROR] OutOfMemoryError: Java heap space", "Killed process 42"},
	}

	if err := env.bot.Send(env.ctx, core.NotificationEvent{
		Type:       "rollback_alert",
		Severity:   core.SeverityCritical,
		HostID:     "local",
		InstanceID: "inst-1",
		Title:      "Auto-rollback triggered for mc-main",
		Message:    "Update failed on mc-main; rolled back to checkpoint bkp-1.",
		Diagnosis:  diag,
		Fields:     map[string]string{"slug": "mc-main", "checkpoint_id": "bkp-1"},
	}); err != nil {
		t.Fatalf("send rollback_alert: %v", err)
	}

	if err := env.bot.Send(env.ctx, core.NotificationEvent{
		Type:     "disk_warning",
		Severity: core.SeverityWarning,
		Title:    "Disk headroom warning",
		Message:  "Volume /srv/realmkeep is 88.2% full.",
		Fields:   map[string]string{"used_percent": "88.2"},
	}); err != nil {
		t.Fatalf("send disk_warning: %v", err)
	}

	if err := env.bot.Send(env.ctx, core.NotificationEvent{
		Type:     "update_available",
		Severity: core.SeverityInfo,
		Title:    "Update available for mc-main",
		Message:  "1.21.4 -> 1.21.5",
	}); err != nil {
		t.Fatalf("send update_available: %v", err)
	}

	env.sess.mu.Lock()
	msgs := append([]sentMessageRecord(nil), env.sess.sentMsgs...)
	env.sess.mu.Unlock()

	if len(msgs) != 3 {
		t.Fatalf("expected 3 alert messages, got %d", len(msgs))
	}
	for _, m := range msgs {
		if m.ChannelID != "chan-alerts" {
			t.Fatalf("expected alert in chan-alerts, got %q", m.ChannelID)
		}
		if m.Data.Content != "<@&role-admin>" {
			t.Fatalf("expected <@&role-admin> ping, got %q", m.Data.Content)
		}
	}

	rbEmbed := msgs[0].Data.Embeds[0]
	var rbBody strings.Builder
	rbBody.WriteString(rbEmbed.Title + "\n" + rbEmbed.Description + "\n")
	for _, f := range rbEmbed.Fields {
		rbBody.WriteString(f.Name + ": " + f.Value + "\n")
	}
	gotRB := rbBody.String()
	for _, want := range []string{
		"Server ran out of memory (exit 137)",
		"memory exhaustion",
		"Increase RAM limit",
		"OutOfMemoryError: Java heap space",
	} {
		if !strings.Contains(gotRB, want) {
			t.Fatalf("expected %q in rollback alert embed, got:\n%s", want, gotRB)
		}
	}
}

func TestBotStartRefreshFailureDoesNotDeadlock(t *testing.T) {
	env := newTestEnv(t, 8192)
	env.sess.sendErr = errors.New("channel unreachable")

	done := make(chan error, 1)
	go func() {
		done <- env.bot.Start(env.ctx)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected Start to return an error when RefreshStatus fails")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Bot.Start deadlocked in Stop() waiting on unstarted refreshLoop")
	}
}

func TestBotStartIgnoresMissingPinPermissions(t *testing.T) {
	env := newTestEnv(t, 8192)
	env.sess.pinErr = errors.New(`HTTP 403 Forbidden, {"message": "Missing Permissions", "code": 50013}`)

	if err := env.bot.Start(env.ctx); err != nil {
		t.Fatalf("expected Start to succeed despite missing pin permissions, got: %v", err)
	}
	defer func() { _ = env.bot.Stop() }()
}

func TestBotRBACEdgeCases_MissingMemberAndEmptyRoleConfig(t *testing.T) {
	env := newTestEnv(t, 8192)
	actor := core.Actor{Type: core.ActorCLI, ID: "setup"}

	if _, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-edge",
		GameID:           "minecraft",
		DisplayName:      "Edge SMP",
		RAMReservationMB: 2048,
		StartAfterDeploy: false,
	}); err != nil {
		t.Fatalf("deploy mc-edge: %v", err)
	}

	// 1. Missing Member (e.g. DM interaction) must fail closed on commands & buttons.
	if err := env.bot.Start(env.ctx); err != nil {
		t.Fatalf("bot start: %v", err)
	}
	defer func() { _ = env.bot.Stop() }()

	for _, ic := range []*discordgo.InteractionCreate{
		slashInteraction("status", nil),
		slashInteraction("start", nil, strOpt("server", "mc-edge")),
		slashInteraction("stop", nil, strOpt("server", "mc-edge")),
		buttonInteraction("rk:wake:mc-edge", nil),
		buttonInteraction("rk:join:mc-edge", nil),
	} {
		env.sess.dispatchInteraction(ic)
		resp := env.sess.lastResponse()
		if resp.Resp.Data == nil || !strings.Contains(resp.Resp.Data.Content, "Permission denied") {
			t.Fatalf("expected Permission denied when Member is nil, got %+v", resp.Resp.Data)
		}
		if resp.Resp.Data.Flags&discordgo.MessageFlagsEphemeral == 0 {
			t.Fatalf("expected ephemeral denial when Member is nil")
		}
	}

	// 2. Empty role config must fail closed even if caller has arbitrary roles.
	emptyCfg := env.cfg
	emptyCfg.PlayerRoleID = ""
	emptyCfg.AdminRoleID = ""
	emptySess := newFakeSession()
	emptyBot := discord.NewBotWithSession(emptyCfg, env.svc, emptySess)
	if err := emptyBot.Start(env.ctx); err != nil {
		t.Fatalf("emptyBot start: %v", err)
	}
	defer func() { _ = emptyBot.Stop() }()

	member := makeMember("user-1", "role-player", "role-admin")
	for _, ic := range []*discordgo.InteractionCreate{
		slashInteraction("status", member),
		slashInteraction("join", member, strOpt("server", "mc-edge")),
		slashInteraction("restart", member, strOpt("server", "mc-edge")),
		buttonInteraction("rk:wake:mc-edge", member),
		buttonInteraction("rk:join:mc-edge", member),
	} {
		emptySess.dispatchInteraction(ic)
		resp := emptySess.lastResponse()
		if resp.Resp.Data == nil || !strings.Contains(resp.Resp.Data.Content, "Permission denied") {
			t.Fatalf("expected Permission denied when role IDs are empty, got %+v", resp.Resp.Data)
		}
	}
}

func TestStatusCommandDefersBeforeSlowQueryAndEmitsTraces(t *testing.T) {
	env := newTestEnv(t, 16384)
	actor := core.Actor{Type: core.ActorCLI, ID: "setup"}

	mc, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-slow",
		GameID:           "minecraft",
		DisplayName:      "Slow Query SMP",
		RAMReservationMB: 4096,
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy mc-slow: %v", err)
	}
	env.query.setPlayers(mc.ID, 5, 20)

	if err := env.bot.Start(env.ctx); err != nil {
		t.Fatalf("bot start: %v", err)
	}
	defer func() { _ = env.bot.Stop() }()

	// Clear startup traces so we inspect /status traces cleanly.
	env.traces.Clear()

	var mu sync.Mutex
	var ackTime time.Time
	var queryFinishTime time.Time
	ackSeen := make(chan struct{})

	env.sess.mu.Lock()
	env.sess.onInteractionRespond = func(_ *discordgo.Interaction, resp *discordgo.InteractionResponse) error {
		if resp != nil && resp.Type == discordgo.InteractionResponseDeferredChannelMessageWithSource {
			mu.Lock()
			ackTime = time.Now()
			mu.Unlock()
			select {
			case <-ackSeen:
			default:
				close(ackSeen)
			}
		}
		return nil
	}
	env.sess.mu.Unlock()

	env.query.mu.Lock()
	env.query.onQuery = func(ctx context.Context, _ core.QueryTarget) {
		select {
		case <-ackSeen:
		case <-time.After(1 * time.Second):
			t.Errorf("expected deferred ACK before player query started")
		}
		select {
		case <-time.After(120 * time.Millisecond):
		case <-ctx.Done():
		}
		mu.Lock()
		queryFinishTime = time.Now()
		mu.Unlock()
	}
	env.query.mu.Unlock()

	player := makeMember("player-slow", "role-player")
	ic := slashInteraction("status", player)
	ic.GuildID = "guild-1"
	ic.ChannelID = "chan-cmd"
	env.sess.dispatchInteraction(ic)

	mu.Lock()
	aTime, qTime := ackTime, queryFinishTime
	mu.Unlock()
	if aTime.IsZero() || qTime.IsZero() {
		t.Fatalf("expected both ackTime (%v) and queryFinishTime (%v) to be recorded", aTime, qTime)
	}
	if !aTime.Before(qTime) {
		t.Fatalf("expected deferred ACK (%v) before slow query finished (%v)", aTime, qTime)
	}

	resp := env.sess.lastResponse()
	if resp.Resp.Type != discordgo.InteractionResponseDeferredChannelMessageWithSource {
		t.Fatalf("expected deferred response for /status, got %v", resp.Resp.Type)
	}
	if resp.Resp.Data != nil && resp.Resp.Data.Flags != 0 {
		t.Fatalf("expected public (Flags=0) deferred ACK for /status, got %v", resp.Resp.Data.Flags)
	}

	followup := env.sess.lastFollowup()
	if followup.Data.Flags != 0 {
		t.Fatalf("expected public (Flags=0) followup for /status, got %v", followup.Data.Flags)
	}
	if len(followup.Data.Embeds) != 1 {
		t.Fatalf("expected 1 embed in /status followup, got %d", len(followup.Data.Embeds))
	}
	if len(followup.Data.Embeds[0].Fields) != 1 || !strings.Contains(followup.Data.Embeds[0].Fields[0].Value, "5/20") {
		t.Fatalf("expected 5/20 players in /status embed, got %+v", followup.Data.Embeds[0].Fields)
	}

	// Verify structured trace events recorded via automatic svc.TraceStore() wiring.
	events := env.traces.List(core.TraceFilter{TraceID: "ix-int-status"})
	seen := make(map[string]core.TraceEvent, len(events))
	for _, ev := range events {
		if ev.Source != "discord" {
			t.Fatalf("expected source=discord, got %q on event %q", ev.Source, ev.Event)
		}
		seen[ev.Event] = ev
	}
	for _, want := range []string{
		"interaction.received",
		"interaction.rbac",
		"interaction.ack",
		"interaction.handler.start",
		"status.query",
		"interaction.followup",
		"interaction.handler.done",
	} {
		if _, ok := seen[want]; !ok {
			t.Fatalf("expected trace event %q in RingStore, got events: %+v", want, events)
		}
	}
	if seen["interaction.ack"].Status != "ok" {
		t.Fatalf("expected interaction.ack status=ok, got %+v", seen["interaction.ack"])
	}
	if seen["interaction.handler.done"].DurationMs < 100 {
		t.Fatalf("expected interaction.handler.done duration_ms >= 100, got %d", seen["interaction.handler.done"].DurationMs)
	}
}

func TestInteractionPanicAndInvalidDataRecovery(t *testing.T) {
	env := newTestEnv(t, 8192)
	if err := env.bot.Start(env.ctx); err != nil {
		t.Fatalf("bot start: %v", err)
	}
	defer func() { _ = env.bot.Stop() }()

	env.traces.Clear()

	player := makeMember("player-1", "role-player")

	// 1. Nil ic.Data and mismatched data types must not panic.
	invalidInteractions := []*discordgo.InteractionCreate{
		{
			Interaction: &discordgo.Interaction{
				ID:     "nil-cmd-data",
				Type:   discordgo.InteractionApplicationCommand,
				Member: player,
				Data:   nil,
			},
		},
		{
			Interaction: &discordgo.Interaction{
				ID:     "mismatch-cmd-data",
				Type:   discordgo.InteractionApplicationCommand,
				Member: player,
				Data:   discordgo.MessageComponentInteractionData{CustomID: "rk:join:x"},
			},
		},
		{
			Interaction: &discordgo.Interaction{
				ID:     "nil-comp-data",
				Type:   discordgo.InteractionMessageComponent,
				Member: player,
				Data:   nil,
			},
		},
	}
	for _, ic := range invalidInteractions {
		env.sess.dispatchInteraction(ic)
	}
	warnEvents := env.traces.List(core.TraceFilter{MinLevel: core.TraceLevelWarn})
	if len(warnEvents) < 3 {
		t.Fatalf("expected warn traces for invalid interaction data, got %d: %+v", len(warnEvents), warnEvents)
	}

	// 2. Runtime panic inside handler is recovered cleanly and emits interaction.panic at Error level.
	env.traces.Clear()
	env.sess.mu.Lock()
	env.sess.onInteractionRespond = func(_ *discordgo.Interaction, _ *discordgo.InteractionResponse) error {
		panic("boom-simulated-handler-panic")
	}
	env.sess.mu.Unlock()

	env.sess.dispatchInteraction(slashInteraction("status", player))

	panicEvents := env.traces.List(core.TraceFilter{Event: "interaction.panic"})
	if len(panicEvents) != 1 {
		t.Fatalf("expected 1 interaction.panic trace event, got %d: %+v", len(panicEvents), panicEvents)
	}
	if panicEvents[0].Level != core.TraceLevelError {
		t.Fatalf("expected TraceLevelError for interaction.panic, got %q", panicEvents[0].Level)
	}
	if !strings.Contains(panicEvents[0].Error, "boom-simulated-handler-panic") {
		t.Fatalf("expected panic value in error field, got %q", panicEvents[0].Error)
	}
	if panicEvents[0].Fields["stack"] == "" {
		t.Fatal("expected stack trace field in interaction.panic event")
	}
}

func TestPayloadLimitsAndUTF8SafeTruncation(t *testing.T) {
	env := newTestEnv(t, 65536)
	actor := core.Actor{Type: core.ActorCLI, ID: "setup"}

	// Deploy 1 running instance for RCON > 2000 runes UTF-8 truncation test.
	mc, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-utf8",
		GameID:           "minecraft",
		DisplayName:      strings.Repeat("🔥龍", 200), // also tests embed title/field truncation
		RAMReservationMB: 2048,
		StartAfterDeploy: true,
	})
	if err != nil {
		t.Fatalf("deploy mc-utf8: %v", err)
	}

	// Create 26 additional instances directly in store (total 27 > Discord's 25-field embed limit),
	// including one with empty DisplayName and one with a very long multi-byte slug (>100 bytes).
	for i := 0; i < 26; i++ {
		slug := fmt.Sprintf("srv-%02d", i)
		displayName := fmt.Sprintf("Server %02d", i)
		if i == 0 {
			displayName = "" // empty DisplayName must still yield non-empty Name
		}
		if i == 1 {
			slug = "long-" + strings.Repeat("🔥", 40) // > 100 bytes
		}
		if err := env.store.CreateInstance(env.ctx, &core.Instance{
			ID:               fmt.Sprintf("inst-cap-%02d", i),
			HostID:           "local",
			Slug:             slug,
			GameID:           "minecraft",
			DisplayName:      displayName,
			Image:            "itzg/minecraft-server:latest",
			Status:           core.StatusStopped,
			DesiredState:     "stopped",
			RAMReservationMB: 1024,
			RAMLimitMB:       1024,
			DataDir:          "/tmp/cap",
		}); err != nil {
			t.Fatalf("create cap instance %d: %v", i, err)
		}
	}

	if err := env.bot.Start(env.ctx); err != nil {
		t.Fatalf("bot start: %v", err)
	}
	defer func() { _ = env.bot.Stop() }()

	// 1. Check status embed payload limits (<= 25 fields, valid UTF-8, non-empty names/values, CustomID <= 100 bytes).
	env.sess.mu.Lock()
	statusMsg := env.sess.sentMsgs[0]
	env.sess.mu.Unlock()

	emb := statusMsg.Data.Embeds[0]
	if len(emb.Fields) != 25 {
		t.Fatalf("expected status embed fields capped at 25, got %d", len(emb.Fields))
	}
	if utf8.RuneCountInString(emb.Description) > 4096 || !utf8.ValidString(emb.Description) {
		t.Fatalf("invalid or oversized embed description: runes=%d valid=%v", utf8.RuneCountInString(emb.Description), utf8.ValidString(emb.Description))
	}
	for i, f := range emb.Fields {
		if strings.TrimSpace(f.Name) == "" || strings.TrimSpace(f.Value) == "" {
			t.Fatalf("embed field %d has empty Name or Value: %+v", i, f)
		}
		if utf8.RuneCountInString(f.Name) > 256 || !utf8.ValidString(f.Name) {
			t.Fatalf("embed field %d invalid Name: runes=%d valid=%v", i, utf8.RuneCountInString(f.Name), utf8.ValidString(f.Name))
		}
		if utf8.RuneCountInString(f.Value) > 1024 || !utf8.ValidString(f.Value) {
			t.Fatalf("embed field %d invalid Value: runes=%d valid=%v", i, utf8.RuneCountInString(f.Value), utf8.ValidString(f.Value))
		}
	}
	for _, comp := range statusMsg.Data.Components {
		row := comp.(discordgo.ActionsRow)
		for _, inner := range row.Components {
			btn := inner.(discordgo.Button)
			if len(btn.CustomID) > 100 || !utf8.ValidString(btn.CustomID) {
				t.Fatalf("button CustomID exceeded 100 bytes or invalid UTF-8: len=%d valid=%v id=%q", len(btn.CustomID), utf8.ValidString(btn.CustomID), btn.CustomID)
			}
			if utf8.RuneCountInString(btn.Label) > 80 || !utf8.ValidString(btn.Label) {
				t.Fatalf("button Label exceeded 80 runes or invalid UTF-8: runes=%d valid=%v", utf8.RuneCountInString(btn.Label), utf8.ValidString(btn.Label))
			}
		}
	}

	// 2. Check >2000-rune UTF-8 followup content is truncated cleanly without corrupting UTF-8.
	env.docker.mu.Lock()
	env.docker.execStdout = strings.Repeat("🔥日本語テスト", 500) // > 3500 runes
	env.docker.mu.Unlock()

	admin := makeMember("admin-utf8", "role-admin")
	env.sess.dispatchInteraction(slashInteraction("rcon", admin, strOpt("server", mc.Slug), strOpt("command", "list")))

	followup := env.sess.lastFollowup()
	content := followup.Data.Content
	if utf8.RuneCountInString(content) > 2000 {
		t.Fatalf("expected followup content <= 2000 runes, got %d", utf8.RuneCountInString(content))
	}
	if !utf8.ValidString(content) {
		t.Fatal("followup content contains invalid UTF-8 after truncation")
	}
	if !strings.Contains(content, "...") {
		t.Fatalf("expected ellipsis in truncated followup content")
	}
}

func TestUntrimmedRoleIDsAndConfigNormalization(t *testing.T) {
	env := newTestEnv(t, 8192)
	actor := core.Actor{Type: core.ActorCLI, ID: "setup"}

	if _, _, err := env.svc.DeployInstance(env.ctx, actor, core.DeployInstanceRequest{
		HostID:           "local",
		Slug:             "mc-trim",
		GameID:           "minecraft",
		DisplayName:      "Trim SMP",
		RAMReservationMB: 2048,
		StartAfterDeploy: false,
	}); err != nil {
		t.Fatalf("deploy mc-trim: %v", err)
	}

	untrimmedCfg := discord.BotConfig{
		Enabled:             true,
		Token:               "  Bot test-token  ",
		GuildID:             "  guild-trim \t",
		StatusChannelID:     " chan-status-trim\n",
		AdminAlertChannelID: "\tchan-alerts-trim ",
		PlayerRoleID:        "  role-player-trim ",
		AdminRoleID:         " role-admin-trim  ",
	}
	sess := newFakeSession()
	bot := discord.NewBotWithSession(untrimmedCfg, env.svc, sess)
	if err := bot.Start(env.ctx); err != nil {
		t.Fatalf("bot start with untrimmed config: %v", err)
	}
	defer func() { _ = bot.Stop() }()

	sess.mu.Lock()
	gotGuild := sess.registeredGuildID
	gotStatusChan := sess.sentMsgs[0].ChannelID
	sess.mu.Unlock()

	if gotGuild != "guild-trim" {
		t.Fatalf("expected trimmed guild_id 'guild-trim', got %q", gotGuild)
	}
	if gotStatusChan != "chan-status-trim" {
		t.Fatalf("expected trimmed status_channel_id 'chan-status-trim', got %q", gotStatusChan)
	}

	// Player with clean role ID matches untrimmed PlayerRoleID config.
	player := makeMember("p-trim", "role-player-trim")
	sess.dispatchInteraction(slashInteraction("status", player))
	if sess.lastResponse().Resp.Type != discordgo.InteractionResponseDeferredChannelMessageWithSource {
		t.Fatalf("expected /status allowed for player with untrimmed role config, got %+v", sess.lastResponse().Resp)
	}

	// Admin with clean role ID matches untrimmed AdminRoleID config.
	admin := makeMember("a-trim", "role-admin-trim")
	sess.dispatchInteraction(slashInteraction("backup", admin, strOpt("server", "mc-trim")))
	if sess.lastResponse().Resp.Type != discordgo.InteractionResponseDeferredChannelMessageWithSource {
		t.Fatalf("expected /backup allowed for admin with untrimmed role config, got %+v", sess.lastResponse().Resp)
	}

	// Notifier Send uses trimmed AdminAlertChannelID and trimmed AdminRoleID ping.
	if err := bot.Send(env.ctx, core.NotificationEvent{
		Type:     "disk_warning",
		Severity: core.SeverityWarning,
		Title:    "Disk warning",
		Message:  "Low space",
	}); err != nil {
		t.Fatalf("bot.Send failed: %v", err)
	}
	sess.mu.Lock()
	alertMsg := sess.sentMsgs[len(sess.sentMsgs)-1]
	sess.mu.Unlock()
	if alertMsg.ChannelID != "chan-alerts-trim" {
		t.Fatalf("expected trimmed alert channel 'chan-alerts-trim', got %q", alertMsg.ChannelID)
	}
	if alertMsg.Data.Content != "<@&role-admin-trim>" {
		t.Fatalf("expected trimmed admin role ping '<@&role-admin-trim>', got %q", alertMsg.Data.Content)
	}
}

func TestGatewayLifecycleTracesAndNonBlockingStart(t *testing.T) {
	env := newTestEnv(t, 8192)
	sink := trace.NewRingStore(200, nil, true)
	env.bot.SetTraceSink(sink)

	openEntered := make(chan struct{})
	releaseOpen := make(chan struct{})
	env.sess.mu.Lock()
	env.sess.onOpen = func() error {
		close(openEntered)
		<-releaseOpen
		return nil
	}
	env.sess.mu.Unlock()

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- env.bot.Start(env.ctx)
	}()

	<-openEntered

	// While sess.Open() is blocked, HandleInteraction must NOT block waiting on Bot.mu!
	ixDone := make(chan struct{})
	go func() {
		env.bot.HandleInteraction(slashInteraction("status", makeMember("outsider", "other")))
		close(ixDone)
	}()

	select {
	case <-ixDone:
	case <-time.After(1 * time.Second):
		close(releaseOpen)
		t.Fatal("HandleInteraction blocked while Bot.Start was in sess.Open() (mutex held across network call)")
	}

	close(releaseOpen)
	if err := <-startErrCh; err != nil {
		t.Fatalf("bot start: %v", err)
	}
	if !env.bot.Started() || !env.bot.Connected() {
		t.Fatalf("expected bot Started=true Connected=true, got started=%v connected=%v", env.bot.Started(), env.bot.Connected())
	}

	// Dispatch gateway lifecycle events.
	env.sess.dispatchGatewayEvent(&discordgo.Ready{
		SessionID: "sess-123",
		User:      &discordgo.User{ID: "bot-1", Username: "RealmKeepBot"},
		Guilds:    []*discordgo.Guild{{ID: "guild-1"}},
	})
	env.sess.dispatchGatewayEvent(&discordgo.Connect{})
	env.sess.dispatchGatewayEvent(&discordgo.Disconnect{})
	if env.bot.Connected() {
		t.Fatal("expected Connected() == false after Disconnect event")
	}
	env.sess.dispatchGatewayEvent(&discordgo.Resumed{})
	if !env.bot.Connected() {
		t.Fatal("expected Connected() == true after Resumed event")
	}

	if err := env.bot.Send(env.ctx, core.NotificationEvent{
		Type:     "update_available",
		Severity: core.SeverityInfo,
		Title:    "Update ready",
		Message:  "New version available",
	}); err != nil {
		t.Fatalf("bot send: %v", err)
	}

	if err := env.bot.Stop(); err != nil {
		t.Fatalf("bot stop: %v", err)
	}
	if env.bot.Started() || env.bot.Connected() {
		t.Fatalf("expected Started=false Connected=false after Stop")
	}

	env.sess.mu.Lock()
	removedCount := env.sess.removedHandlerCounter
	env.sess.mu.Unlock()
	if removedCount < 5 {
		t.Fatalf("expected all 5 gateway/interaction handler removeFuncs called in Stop(), got %d", removedCount)
	}

	events := sink.List(core.TraceFilter{Limit: 200})
	seen := make(map[string]bool, len(events))
	for _, ev := range events {
		seen[ev.Event] = true
	}
	for _, want := range []string{
		"gateway.starting",
		"gateway.opened",
		"commands.registered",
		"status.refresh.start",
		"status.refresh.done",
		"gateway.ready",
		"gateway.connect",
		"gateway.disconnect",
		"gateway.resumed",
		"notifier.send",
		"gateway.closed",
	} {
		if !seen[want] {
			t.Fatalf("expected lifecycle trace event %q, got events: %+v", want, events)
		}
	}
}
