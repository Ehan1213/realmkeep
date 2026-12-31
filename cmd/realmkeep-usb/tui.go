package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/progress"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/Ehan1213/realmkeep/internal/usb"
)

type tuiOptions struct {
	ISOPath        string
	PrebuiltURL    string
	Hostname       string
	StorageMode    usb.StorageMode
	MCPInstallMode usb.MCPInstallMode
	DailyBackups   bool
	VerifyFlash    bool
	NoWait         bool
	WiFiSSID       string
	WiFiPass       string
}

type tuiScreen int

const (
	screenPrivilege tuiScreen = iota
	screenNetwork
	screenConfig
	screenDrivePicker
	screenConfirm
	screenProgress
	screenWaiting
)

// Async Tea messages.
type (
	elevateResultMsg struct {
		launched bool
		err      error
	}
	drivesLoadedMsg struct {
		drives []usb.Drive
		err    error
	}
	pipelineStatusMsg struct {
		phase  string
		detail string
	}
	pipelineProgressMsg struct {
		progress usb.Progress
	}
	pipelineDoneMsg struct {
		result *usb.FlashResult
		err    error
	}
	healthPollTickMsg struct{}
	healthCheckMsg    struct {
		online bool
	}
	browserOpenMsg struct {
		err error
	}
)

var (
	styleTitle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#7C3AED"))

	styleSubtitle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#94A3B8"))

	styleStep = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#38BDF8"))

	styleBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("#475569")).
			Padding(1, 2)

	styleWarnBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("#EF4444")).
			Padding(1, 2)

	styleSuccess = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#22C55E"))

	styleWarn = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#F59E0B"))

	styleDanger = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#EF4444"))

	styleSelected = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#38BDF8"))

	styleMuted = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#64748B"))
)

type usbTUIModel struct {
	ctx    context.Context
	cancel context.CancelFunc
	opts   tuiOptions

	screen tuiScreen
	width  int

	// Screen 1: Privilege check
	elevated         bool
	elevateErr       error
	elevatedRelaunch bool

	// Screen 2: Network setup
	networkChoice  int // 0 = Ethernet, 1 = Wi-Fi
	networkEditing bool
	wifiFocus      int // 0 = SSID, 1 = Password
	ssidInput      textinput.Model
	passInput      textinput.Model
	networkErr     string
	wifi           *usb.WiFiConfig

	// Screen 3: Configure Your Server
	configCursor   int // 0 = Hostname, 1 = Storage, 2 = MCP/Skills, 3 = Daily Backups
	hostnameInput  textinput.Model
	storageIdx     int // 0 = Auto, 1 = HDD only
	mcpIdx         int // 0 = Skip, 1 = Advisor (Read-Only), 2 = Operator
	backupsEnabled bool
	configErr      string
	installConfig  *usb.InstallConfig

	// Screen 4: USB drive picker
	scanning      bool
	drives        []usb.Drive
	drivesErr     error
	driveCursor   int
	selectedDrive *usb.Drive

	// Screen 5: Erase confirmation
	confirmInput textinput.Model
	confirmErr   string

	// Screen 6: Download -> Flash -> Verify
	progressCh  chan tea.Msg
	progressBar progress.Model
	flashPhase  string
	flashDetail string
	bytesDone   int64
	totalBytes  int64
	percent     float64
	bytesPerSec float64
	flashResult *usb.FlashResult
	flashErr    error

	// Screen 7: Waiting for Old PC
	spinner      spinner.Model
	dashboardURL string
	healthzURL   string
	serverOnline bool
	browserErr   error
	pollCount    int
}

func runTUI(ctx context.Context, opts tuiOptions) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	m := newUSBTUIModel(runCtx, cancel, opts)
	p := tea.NewProgram(m, tea.WithContext(runCtx), tea.WithAltScreen())
	finalModel, err := p.Run()
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, tea.ErrInterrupted) {
			return nil
		}
		return err
	}
	if fm, ok := finalModel.(usbTUIModel); ok && fm.elevatedRelaunch {
		fmt.Println("Launched elevated Realmkeep USB Creator window.")
	}
	return nil
}

func newUSBTUIModel(ctx context.Context, cancel context.CancelFunc, opts tuiOptions) usbTUIModel {
	host := strings.ToLower(strings.TrimSpace(opts.Hostname))
	if host == "" {
		host = "realmkeep"
	}
	dashURL := fmt.Sprintf("http://%s.local:8080", host)

	hostIn := textinput.New()
	hostIn.Placeholder = "realmkeep"
	hostIn.CharLimit = 63
	hostIn.Width = 36
	hostIn.SetValue(host)

	storageIdx := 0
	if opts.StorageMode == usb.StorageHDDOnly {
		storageIdx = 1
	}
	mcpIdx := 0
	switch opts.MCPInstallMode {
	case usb.MCPInstallReadOnly:
		mcpIdx = 1
	case usb.MCPInstallOperator:
		mcpIdx = 2
	}
	backupsEnabled := opts.DailyBackups

	ssidIn := textinput.New()
	ssidIn.Placeholder = "MyHomeWiFi"
	ssidIn.CharLimit = 64
	ssidIn.Width = 36
	ssidIn.SetValue(strings.TrimSpace(opts.WiFiSSID))

	passIn := textinput.New()
	passIn.Placeholder = "(leave blank for open network)"
	passIn.EchoMode = textinput.EchoPassword
	passIn.EchoCharacter = '•'
	passIn.CharLimit = 128
	passIn.Width = 36
	passIn.SetValue(opts.WiFiPass)

	confirmIn := textinput.New()
	confirmIn.Placeholder = "yes"
	confirmIn.CharLimit = 16
	confirmIn.Width = 20

	sp := spinner.New(
		spinner.WithSpinner(spinner.Dot),
		spinner.WithStyle(lipgloss.NewStyle().Foreground(lipgloss.Color("#38BDF8"))),
	)

	prog := progress.New(
		progress.WithDefaultGradient(),
		progress.WithWidth(48),
	)

	netChoice := 0
	var wifiCfg *usb.WiFiConfig
	if strings.TrimSpace(opts.WiFiSSID) != "" {
		netChoice = 1
		wifiCfg = &usb.WiFiConfig{
			SSID:     strings.TrimSpace(opts.WiFiSSID),
			Password: opts.WiFiPass,
		}
	}

	m := usbTUIModel{
		ctx:            ctx,
		cancel:         cancel,
		opts:           opts,
		screen:         screenPrivilege,
		width:          80,
		elevated:       isElevated(),
		networkChoice:  netChoice,
		ssidInput:      ssidIn,
		passInput:      passIn,
		wifi:           wifiCfg,
		hostnameInput:  hostIn,
		storageIdx:     storageIdx,
		mcpIdx:         mcpIdx,
		backupsEnabled: backupsEnabled,
		confirmInput:   confirmIn,
		progressBar:    prog,
		spinner:        sp,
		dashboardURL:   dashURL,
		healthzURL:     dashURL + "/healthz",
	}
	m.installConfig = m.buildInstallConfig(host)
	return m
}

func (m usbTUIModel) Init() tea.Cmd {
	return m.spinner.Tick
}

func (m usbTUIModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		barW := msg.Width - 16
		if barW < 24 {
			barW = 24
		}
		if barW > 64 {
			barW = 64
		}
		m.progressBar.Width = barW
		return m, nil

	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			m.cancel()
			return m, tea.Quit
		}

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case progress.FrameMsg:
		pm, cmd := m.progressBar.Update(msg)
		if p, ok := pm.(progress.Model); ok {
			m.progressBar = p
		}
		return m, cmd
	}

	switch m.screen {
	case screenPrivilege:
		return m.updatePrivilege(msg)
	case screenNetwork:
		return m.updateNetwork(msg)
	case screenConfig:
		return m.updateConfig(msg)
	case screenDrivePicker:
		return m.updateDrivePicker(msg)
	case screenConfirm:
		return m.updateConfirm(msg)
	case screenProgress:
		return m.updateProgress(msg)
	case screenWaiting:
		return m.updateWaiting(msg)
	default:
		return m, nil
	}
}

// --- Screen 1: Privilege check ---

func (m usbTUIModel) updatePrivilege(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case elevateResultMsg:
		if msg.err != nil {
			m.elevateErr = msg.err
			return m, nil
		}
		if msg.launched {
			m.elevatedRelaunch = true
			return m, tea.Quit
		}
		return m, nil

	case tea.KeyMsg:
		switch msg.String() {
		case "q", "esc":
			m.cancel()
			return m, tea.Quit
		case "e", "E":
			if !m.elevated && runtime.GOOS == "windows" {
				m.elevateErr = nil
				return m, func() tea.Msg {
					launched, err := tryElevate()
					return elevateResultMsg{launched: launched, err: err}
				}
			}
		case "enter", " ":
			m.screen = screenNetwork
			return m, nil
		}
	}
	return m, nil
}

// --- Screen 2: Network setup ---

func (m usbTUIModel) updateNetwork(msg tea.Msg) (tea.Model, tea.Cmd) {
	if !m.networkEditing {
		if k, ok := msg.(tea.KeyMsg); ok {
			switch k.String() {
			case "q":
				m.cancel()
				return m, tea.Quit
			case "esc":
				m.screen = screenPrivilege
				return m, nil
			case "up", "k":
				m.networkChoice = 0
				return m, nil
			case "down", "j":
				m.networkChoice = 1
				return m, nil
			case "enter":
				if m.networkChoice == 0 {
					m.wifi = nil
					m.networkErr = ""
					m.configErr = ""
					m.screen = screenConfig
					if m.configCursor == 0 {
						return m, m.hostnameInput.Focus()
					}
					return m, nil
				}
				m.networkEditing = true
				m.wifiFocus = 0
				m.networkErr = ""
				m.passInput.Blur()
				return m, m.ssidInput.Focus()
			}
		}
		return m, nil
	}

	// Wi-Fi form editing mode.
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "esc":
			m.networkEditing = false
			m.networkErr = ""
			m.ssidInput.Blur()
			m.passInput.Blur()
			return m, nil
		case "tab", "shift+tab", "up", "down":
			if m.wifiFocus == 0 {
				m.wifiFocus = 1
				m.ssidInput.Blur()
				return m, m.passInput.Focus()
			}
			m.wifiFocus = 0
			m.passInput.Blur()
			return m, m.ssidInput.Focus()
		case "enter":
			ssid := strings.TrimSpace(m.ssidInput.Value())
			if m.wifiFocus == 0 {
				if ssid == "" {
					m.networkErr = "Wi-Fi network name (SSID) is required."
					return m, nil
				}
				m.networkErr = ""
				m.wifiFocus = 1
				m.ssidInput.Blur()
				return m, m.passInput.Focus()
			}
			if ssid == "" {
				m.networkErr = "Wi-Fi network name (SSID) is required."
				m.wifiFocus = 0
				m.passInput.Blur()
				return m, m.ssidInput.Focus()
			}
			m.wifi = &usb.WiFiConfig{
				SSID:     ssid,
				Password: m.passInput.Value(),
			}
			m.networkErr = ""
			m.networkEditing = false
			m.ssidInput.Blur()
			m.passInput.Blur()
			m.configErr = ""
			m.screen = screenConfig
			if m.configCursor == 0 {
				return m, m.hostnameInput.Focus()
			}
			return m, nil
		}
	}

	var cmd tea.Cmd
	if m.wifiFocus == 0 {
		m.ssidInput, cmd = m.ssidInput.Update(msg)
	} else {
		m.passInput, cmd = m.passInput.Update(msg)
	}
	return m, cmd
}

// --- Screen 3: Configure Your Server ---

func (m usbTUIModel) selectedStorageMode() usb.StorageMode {
	if m.storageIdx == 1 {
		return usb.StorageHDDOnly
	}
	return usb.StorageAuto
}

func (m usbTUIModel) selectedStorageLabel() string {
	if m.storageIdx == 1 {
		return "HDD only"
	}
	return "Auto (SSD first, HDD fallback)"
}

func (m usbTUIModel) selectedMCPMode() usb.MCPInstallMode {
	switch m.mcpIdx {
	case 1:
		return usb.MCPInstallReadOnly
	case 2:
		return usb.MCPInstallOperator
	default:
		return usb.MCPInstallNone
	}
}

func (m usbTUIModel) selectedMCPLabel() string {
	switch m.mcpIdx {
	case 1:
		return "Install Skills — Advisor (Read-Only)"
	case 2:
		return "Install Skills — Operator"
	default:
		return "Skip (Default)"
	}
}

func (m usbTUIModel) selectedBackupsLabel() string {
	if m.backupsEnabled {
		return "On (4:00 AM daily)"
	}
	return "Off"
}

func (m usbTUIModel) buildInstallConfig(host string) *usb.InstallConfig {
	backups := m.backupsEnabled
	return &usb.InstallConfig{
		Hostname:              host,
		StorageMode:           m.selectedStorageMode(),
		MCPInstallMode:        m.selectedMCPMode(),
		BackupScheduleEnabled: &backups,
	}
}

func (m usbTUIModel) updateConfig(msg tea.Msg) (tea.Model, tea.Cmd) {
	if k, ok := msg.(tea.KeyMsg); ok {
		key := k.String()
		switch key {
		case "esc":
			m.hostnameInput.Blur()
			m.configErr = ""
			m.screen = screenNetwork
			return m, nil

		case "up", "shift+tab":
			if m.configCursor > 0 {
				m.configCursor--
			} else if key == "shift+tab" {
				m.configCursor = 3
			}
			if m.configCursor == 0 {
				return m, m.hostnameInput.Focus()
			}
			m.hostnameInput.Blur()
			return m, nil

		case "down", "tab":
			if m.configCursor < 3 {
				m.configCursor++
			} else if key == "tab" {
				m.configCursor = 0
			}
			if m.configCursor == 0 {
				return m, m.hostnameInput.Focus()
			}
			m.hostnameInput.Blur()
			return m, nil

		case "enter":
			host := strings.ToLower(strings.TrimSpace(m.hostnameInput.Value()))
			if host == "" {
				host = "realmkeep"
			}
			if err := usb.ValidateHostname(host); err != nil {
				m.configErr = err.Error()
				m.configCursor = 0
				return m, m.hostnameInput.Focus()
			}
			m.hostnameInput.SetValue(host)
			m.hostnameInput.Blur()
			m.configErr = ""
			m.dashboardURL = fmt.Sprintf("http://%s.local:8080", host)
			m.healthzURL = m.dashboardURL + "/healthz"
			m.installConfig = m.buildInstallConfig(host)
			m.screen = screenDrivePicker
			m.scanning = true
			m.drivesErr = nil
			return m, m.scanDrivesCmd()
		}

		if m.configCursor != 0 {
			switch key {
			case "q":
				m.cancel()
				return m, tea.Quit
			case "k":
				m.configCursor--
				if m.configCursor == 0 {
					return m, m.hostnameInput.Focus()
				}
				return m, nil
			case "j":
				if m.configCursor < 3 {
					m.configCursor++
				}
				return m, nil
			case "left", "h":
				switch m.configCursor {
				case 1:
					m.storageIdx = (m.storageIdx + 1) % 2
				case 2:
					m.mcpIdx = (m.mcpIdx + 2) % 3
				case 3:
					m.backupsEnabled = !m.backupsEnabled
				}
				return m, nil
			case "right", "l", " ":
				switch m.configCursor {
				case 1:
					m.storageIdx = (m.storageIdx + 1) % 2
				case 2:
					m.mcpIdx = (m.mcpIdx + 1) % 3
				case 3:
					m.backupsEnabled = !m.backupsEnabled
				}
				return m, nil
			}
			return m, nil
		}
	}

	if m.configCursor == 0 {
		var cmd tea.Cmd
		m.hostnameInput, cmd = m.hostnameInput.Update(msg)
		m.configErr = ""
		return m, cmd
	}
	return m, nil
}

// --- Screen 4: USB drive picker ---

func (m usbTUIModel) scanDrivesCmd() tea.Cmd {
	ctx := m.ctx
	return func() tea.Msg {
		drives, err := usb.ListRemovableDrives(ctx)
		return drivesLoadedMsg{drives: drives, err: err}
	}
}

func (m usbTUIModel) updateDrivePicker(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case drivesLoadedMsg:
		m.scanning = false
		m.drives = msg.drives
		m.drivesErr = msg.err
		if m.driveCursor >= len(m.drives) {
			m.driveCursor = 0
		}
		return m, nil

	case tea.KeyMsg:
		switch msg.String() {
		case "q":
			m.cancel()
			return m, tea.Quit
		case "esc":
			m.screen = screenConfig
			if m.configCursor == 0 {
				return m, m.hostnameInput.Focus()
			}
			return m, nil
		case "r", "R":
			m.scanning = true
			m.drivesErr = nil
			return m, m.scanDrivesCmd()
		case "up", "k":
			if m.driveCursor > 0 {
				m.driveCursor--
			}
			return m, nil
		case "down", "j":
			if m.driveCursor < len(m.drives)-1 {
				m.driveCursor++
			}
			return m, nil
		case "enter":
			if !m.scanning && len(m.drives) > 0 && m.driveCursor < len(m.drives) {
				chosen := m.drives[m.driveCursor]
				m.selectedDrive = &chosen
				m.confirmErr = ""
				m.confirmInput.SetValue("")
				m.screen = screenConfirm
				return m, m.confirmInput.Focus()
			}
		}
	}
	return m, nil
}

// --- Screen 4: Erase confirmation ---

func (m usbTUIModel) updateConfirm(msg tea.Msg) (tea.Model, tea.Cmd) {
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "esc":
			m.confirmInput.Blur()
			m.confirmErr = ""
			m.screen = screenDrivePicker
			return m, nil
		case "enter":
			if strings.EqualFold(strings.TrimSpace(m.confirmInput.Value()), "yes") {
				m.confirmInput.Blur()
				m.confirmErr = ""
				m.screen = screenProgress
				return m.startFlashPipeline()
			}
			m.confirmErr = `Please type "yes" to confirm erasing the USB drive, or press Esc to go back.`
			return m, nil
		}
	}

	var cmd tea.Cmd
	m.confirmInput, cmd = m.confirmInput.Update(msg)
	return m, cmd
}

// --- Screen 5: Download -> Flash -> Verify ---

func (m usbTUIModel) startFlashPipeline() (tea.Model, tea.Cmd) {
	ch := make(chan tea.Msg, 64)
	m.progressCh = ch
	m.flashPhase = "preparing"
	m.flashDetail = "Preparing installer ISO..."
	m.bytesDone = 0
	m.totalBytes = 0
	m.percent = 0
	m.bytesPerSec = 0
	m.flashResult = nil
	m.flashErr = nil

	ctx := m.ctx
	opts := m.opts
	drive := *m.selectedDrive
	var wifiCopy *usb.WiFiConfig
	if m.wifi != nil {
		cp := *m.wifi
		wifiCopy = &cp
	}
	var installConfigCopy *usb.InstallConfig
	if m.installConfig != nil {
		cp := *m.installConfig
		if m.installConfig.BackupScheduleEnabled != nil {
			b := *m.installConfig.BackupScheduleEnabled
			cp.BackupScheduleEnabled = &b
		}
		installConfigCopy = &cp
	}

	go func() {
		defer close(ch)

		sendNonBlocking := func(ev tea.Msg) {
			select {
			case ch <- ev:
			default:
			}
		}

		isoPath := strings.TrimSpace(opts.ISOPath)
		if isoPath == "" {
			cacheDir, err := os.UserCacheDir()
			if err != nil || strings.TrimSpace(cacheDir) == "" {
				cacheDir = os.TempDir()
			}
			isoPath = filepath.Join(cacheDir, "realmkeep", "realmkeep-installer.iso")
			ch <- pipelineStatusMsg{
				phase:  "preparing",
				detail: "Checking Realmkeep installer ISO manifest...",
			}
			cached, err := usb.DownloadPrebuiltISOFn(ctx, opts.PrebuiltURL, isoPath, func(p usb.Progress) {
				sendNonBlocking(pipelineProgressMsg{progress: p})
			})
			if err != nil {
				ch <- pipelineDoneMsg{err: fmt.Errorf("download installer ISO: %w", err)}
				return
			}
			if cached {
				detail := "Using verified cached ISO"
				if st, statErr := os.Stat(isoPath); statErr == nil {
					detail = fmt.Sprintf("Using verified cached ISO (%s)", usb.FormatSize(uint64(st.Size())))
				}
				ch <- pipelineStatusMsg{
					phase:  "cached",
					detail: detail,
				}
			}
		} else {
			ch <- pipelineStatusMsg{
				phase:  "local_iso",
				detail: fmt.Sprintf("Using local ISO: %s", filepath.Base(isoPath)),
			}
		}

		ch <- pipelineStatusMsg{
			phase:  "writing",
			detail: fmt.Sprintf("Flashing to %s...", drive.DevicePath),
		}
		res, err := usb.FlashISO(ctx, usb.FlashOptions{
			ISOPath:       isoPath,
			DevicePath:    drive.DevicePath,
			Verify:        opts.VerifyFlash,
			WiFi:          wifiCopy,
			InstallConfig: installConfigCopy,
			ProgressFn: func(p usb.Progress) {
				sendNonBlocking(pipelineProgressMsg{progress: p})
			},
		})
		ch <- pipelineDoneMsg{result: res, err: err}
	}()

	return m, waitForPipelineMsg(ch)
}

func waitForPipelineMsg(ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

func (m usbTUIModel) updateProgress(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case pipelineStatusMsg:
		m.flashPhase = msg.phase
		m.flashDetail = msg.detail
		return m, waitForPipelineMsg(m.progressCh)

	case pipelineProgressMsg:
		p := msg.progress
		m.flashPhase = p.Phase
		m.bytesDone = p.BytesDone
		m.totalBytes = p.TotalBytes
		m.percent = p.Percent
		m.bytesPerSec = p.BytesPerSec
		return m, waitForPipelineMsg(m.progressCh)

	case pipelineDoneMsg:
		m.flashResult = msg.result
		m.flashErr = msg.err
		if msg.err != nil {
			return m, nil
		}
		m.percent = 100
		if m.opts.NoWait {
			m.flashPhase = "done"
			return m, nil
		}
		m.screen = screenWaiting
		return m, m.checkHealthCmd()

	case tea.KeyMsg:
		if m.flashErr != nil {
			switch msg.String() {
			case "r", "R":
				return m.startFlashPipeline()
			case "q", "esc":
				m.cancel()
				return m, tea.Quit
			}
		} else if m.flashResult != nil && m.opts.NoWait {
			switch msg.String() {
			case "enter", "q", "esc":
				return m, tea.Quit
			}
		}
	}
	return m, nil
}

// --- Screen 6: Waiting for Old PC ---

func (m usbTUIModel) checkHealthCmd() tea.Cmd {
	ctx := m.ctx
	url := m.healthzURL
	return func() tea.Msg {
		client := &http.Client{Timeout: 2500 * time.Millisecond}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return healthCheckMsg{online: false}
		}
		resp, err := client.Do(req)
		if err != nil {
			return healthCheckMsg{online: false}
		}
		_ = resp.Body.Close()
		return healthCheckMsg{online: resp.StatusCode == http.StatusOK}
	}
}

func scheduleHealthPollCmd() tea.Cmd {
	return tea.Tick(3*time.Second, func(time.Time) tea.Msg {
		return healthPollTickMsg{}
	})
}

func (m usbTUIModel) openBrowserCmd() tea.Cmd {
	url := m.dashboardURL
	return func() tea.Msg {
		return browserOpenMsg{err: usb.OpenBrowserURL(url)}
	}
}

func (m usbTUIModel) updateWaiting(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case healthCheckMsg:
		m.pollCount++
		if msg.online {
			m.serverOnline = true
			return m, m.openBrowserCmd()
		}
		return m, scheduleHealthPollCmd()

	case healthPollTickMsg:
		if m.serverOnline {
			return m, nil
		}
		return m, m.checkHealthCmd()

	case browserOpenMsg:
		m.browserErr = msg.err
		return m, nil

	case tea.KeyMsg:
		switch msg.String() {
		case "o", "O":
			if m.serverOnline {
				return m, m.openBrowserCmd()
			}
		case "q", "esc":
			m.cancel()
			return m, tea.Quit
		case "enter":
			if m.serverOnline {
				return m, tea.Quit
			}
		}
	}
	return m, nil
}

// --- Views ---

func (m usbTUIModel) View() string {
	var b strings.Builder

	b.WriteString("\n")
	b.WriteString("  " + styleTitle.Render("Realmkeep USB Creator") + "\n")
	b.WriteString("  " + styleSubtitle.Render("Turn an old PC into a dedicated game server in ~10 minutes.") + "\n\n")

	stepNames := []string{
		"Step 1 of 7 — Privileges",
		"Step 2 of 7 — Network Setup",
		"Step 3 of 7 — Configure Your Server",
		"Step 4 of 7 — Select USB Drive",
		"Step 5 of 7 — Confirm Erase",
		"Step 6 of 7 — Flash & Verify",
		"Step 7 of 7 — Boot Your Old PC",
	}
	b.WriteString("  " + styleStep.Render(stepNames[m.screen]) + "\n\n")

	var body string
	switch m.screen {
	case screenPrivilege:
		body = m.viewPrivilege()
	case screenNetwork:
		body = m.viewNetwork()
	case screenConfig:
		body = m.viewConfig()
	case screenDrivePicker:
		body = m.viewDrivePicker()
	case screenConfirm:
		body = m.viewConfirm()
	case screenProgress:
		body = m.viewProgress()
	case screenWaiting:
		body = m.viewWaiting()
	}

	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(body))
	b.WriteString("\n")
	return b.String()
}

func (m usbTUIModel) viewPrivilege() string {
	var b strings.Builder
	if m.elevated {
		b.WriteString(styleSuccess.Render("✓ Running with elevated privileges (Administrator / root)") + "\n\n")
		b.WriteString("You are ready to detect and flash removable USB drives.\n\n")
		b.WriteString(styleMuted.Render("[Enter] Continue   •   [q] Quit"))
	} else if runtime.GOOS == "windows" {
		b.WriteString(styleWarn.Render("! Administrator privileges recommended") + "\n\n")
		b.WriteString("Writing directly to a USB drive on Windows requires Administrator access.\n")
		if m.elevateErr != nil {
			b.WriteString("\n" + styleDanger.Render(fmt.Sprintf("Elevation failed: %v", m.elevateErr)) + "\n")
		}
		b.WriteString("\n" + styleSelected.Render("[e] Relaunch as Administrator (UAC)") + "\n")
		b.WriteString(styleMuted.Render("[Enter] Continue anyway   •   [q] Quit"))
	} else {
		b.WriteString(styleWarn.Render("! Not running as root") + "\n\n")
		b.WriteString("Flashing a raw USB block device usually requires root privileges.\n")
		b.WriteString("Recommended: re-run with " + styleSelected.Render("sudo realmkeep-usb") + "\n\n")
		b.WriteString(styleMuted.Render("[Enter] Continue anyway   •   [q] Quit"))
	}
	return styleBox.Render(b.String())
}

func (m usbTUIModel) viewNetwork() string {
	var b strings.Builder
	b.WriteString("How will your old PC connect to the internet?\n\n")

	opt0 := "  Ethernet (Recommended) — Plug in a cable for zero-config setup"
	opt1 := "  Wi-Fi — Embed network credentials into the USB installer"
	if m.networkChoice == 0 {
		opt0 = styleSelected.Render("▸ Ethernet (Recommended)") + styleMuted.Render(" — Plug in a cable for zero-config setup")
	} else {
		opt1 = styleSelected.Render("▸ Wi-Fi") + styleMuted.Render(" — Embed network credentials into the USB installer")
	}
	b.WriteString(opt0 + "\n")
	b.WriteString(opt1 + "\n")

	if m.networkEditing {
		b.WriteString("\n")
		ssidLabel := "  Wi-Fi Name (SSID):"
		passLabel := "  Password:         "
		if m.wifiFocus == 0 {
			ssidLabel = styleSelected.Render("▸ Wi-Fi Name (SSID):")
		} else {
			passLabel = styleSelected.Render("▸ Password:         ")
		}
		b.WriteString(ssidLabel + " " + m.ssidInput.View() + "\n")
		b.WriteString(passLabel + " " + m.passInput.View() + "\n")
		if m.networkErr != "" {
			b.WriteString("\n" + styleDanger.Render(m.networkErr) + "\n")
		}
		b.WriteString("\n" + styleMuted.Render("[Tab] Switch field   •   [Enter] Continue   •   [Esc] Back"))
	} else {
		b.WriteString("\n" + styleMuted.Render("[↑/↓] Choose   •   [Enter] Select   •   [Esc] Back   •   [q] Quit"))
	}
	return styleBox.Render(b.String())
}

func (m usbTUIModel) viewConfig() string {
	var b strings.Builder
	b.WriteString("Customize your server before flashing the USB installer:\n\n")

	rowPrefix := func(idx int, label string) string {
		if m.configCursor == idx {
			return styleSelected.Render("▸ " + label)
		}
		return "  " + label
	}

	// Row 0: Name your server
	previewHost := strings.ToLower(strings.TrimSpace(m.hostnameInput.Value()))
	if previewHost == "" {
		previewHost = "realmkeep"
	}
	b.WriteString(rowPrefix(0, "Name your server:         ") + " " + m.hostnameInput.View() + "\n")
	b.WriteString("                            " + styleMuted.Render(fmt.Sprintf("URL: http://%s.local:8080", previewHost)) + "\n\n")

	// Row 1: Storage
	storageVal := "[ " + m.selectedStorageLabel() + " ]"
	if m.configCursor == 1 {
		storageVal = styleSelected.Render(storageVal)
	}
	b.WriteString(rowPrefix(1, "Storage:                  ") + " " + storageVal + "\n")

	// Row 2: AI Management (MCP + Skills)
	mcpVal := "[ " + m.selectedMCPLabel() + " ]"
	if m.configCursor == 2 {
		mcpVal = styleSelected.Render(mcpVal)
	}
	b.WriteString(rowPrefix(2, "AI Management (MCP+Skills):") + " " + mcpVal + "\n")

	// Row 3: Automated Daily Backups
	backupsVal := "[ " + m.selectedBackupsLabel() + " ]"
	if m.configCursor == 3 {
		backupsVal = styleSelected.Render(backupsVal)
	}
	b.WriteString(rowPrefix(3, "Automated Daily Backups:  ") + " " + backupsVal + "\n")

	if m.configErr != "" {
		b.WriteString("\n" + styleDanger.Render(m.configErr) + "\n")
	}
	b.WriteString("\n" + styleMuted.Render("[↑/↓] Move   •   [←/→ / Space] Change option   •   [Enter] Continue   •   [Esc] Back"))
	return styleBox.Render(b.String())
}

func (m usbTUIModel) viewDrivePicker() string {
	var b strings.Builder
	if m.scanning {
		b.WriteString(m.spinner.View() + " Scanning for removable USB drives...\n")
		return styleBox.Render(b.String())
	}
	if m.drivesErr != nil {
		b.WriteString(styleDanger.Render(fmt.Sprintf("Failed to list USB drives: %v", m.drivesErr)) + "\n\n")
		b.WriteString(styleMuted.Render("[r] Retry   •   [Esc] Back   •   [q] Quit"))
		return styleBox.Render(b.String())
	}
	if len(m.drives) == 0 {
		b.WriteString(styleWarn.Render("No removable USB drives detected.") + "\n\n")
		b.WriteString("Plug in a USB flash drive (8 GB or larger) and press 'r' to refresh.\n")
		b.WriteString("Internal OS disks are automatically hidden for safety.\n\n")
		b.WriteString(styleMuted.Render("[r] Refresh   •   [Esc] Back   •   [q] Quit"))
		return styleBox.Render(b.String())
	}

	b.WriteString("Select the removable USB drive to flash:\n\n")
	for i, d := range m.drives {
		line := d.Label()
		if i == m.driveCursor {
			b.WriteString(styleSelected.Render("▸ "+line) + "\n")
		} else {
			b.WriteString("  " + line + "\n")
		}
	}
	b.WriteString("\n" + styleMuted.Render("[↑/↓] Move   •   [Enter] Select   •   [r] Refresh   •   [Esc] Back"))
	return styleBox.Render(b.String())
}

func (m usbTUIModel) viewConfirm() string {
	var b strings.Builder
	b.WriteString(styleDanger.Render("WARNING: ALL DATA ON THIS USB DRIVE WILL BE PERMANENTLY ERASED!") + "\n\n")
	if m.selectedDrive != nil {
		b.WriteString(fmt.Sprintf("  Drive:    %s\n", m.selectedDrive.Label()))
		if m.selectedDrive.SizeBytes > 0 {
			b.WriteString(fmt.Sprintf("  Capacity: %s\n", usb.FormatSize(m.selectedDrive.SizeBytes)))
		}
	}
	if m.wifi != nil {
		b.WriteString(fmt.Sprintf("  Network:  Wi-Fi (%s)\n", m.wifi.SSID))
	} else {
		b.WriteString("  Network:  Ethernet\n")
	}
	if m.installConfig != nil {
		b.WriteString(fmt.Sprintf("  Server:   %s (%s)\n", m.installConfig.Hostname, m.dashboardURL))
		b.WriteString(fmt.Sprintf("  Storage:  %s\n", m.selectedStorageLabel()))
		b.WriteString(fmt.Sprintf("  AI / MCP: %s\n", m.selectedMCPLabel()))
		b.WriteString(fmt.Sprintf("  Backups:  %s\n", m.selectedBackupsLabel()))
	}
	if m.opts.VerifyFlash {
		b.WriteString("  Verify:   SHA-256 readback verification enabled\n")
	}

	b.WriteString("\nType " + styleDanger.Render("yes") + " and press Enter to begin flashing:\n\n")
	b.WriteString("  " + m.confirmInput.View() + "\n")
	if m.confirmErr != "" {
		b.WriteString("\n" + styleWarn.Render(m.confirmErr) + "\n")
	}
	b.WriteString("\n" + styleMuted.Render("[Enter] Start flashing   •   [Esc] Go back"))
	return styleWarnBox.Render(b.String())
}

func (m usbTUIModel) viewProgress() string {
	var b strings.Builder

	if m.flashErr != nil {
		b.WriteString(styleDanger.Render("✗ Flashing failed") + "\n\n")
		b.WriteString(fmt.Sprintf("  %v\n\n", m.flashErr))
		b.WriteString(styleMuted.Render("[r] Retry   •   [q] Quit"))
		return styleWarnBox.Render(b.String())
	}

	if m.flashResult != nil && m.opts.NoWait {
		b.WriteString(styleSuccess.Render("✓ USB drive flashed successfully!") + "\n\n")
		b.WriteString(fmt.Sprintf("  Device:  %s\n", m.flashResult.DevicePath))
		b.WriteString(fmt.Sprintf("  Written: %s in %s\n", usb.FormatSize(uint64(m.flashResult.BytesWritten)), m.flashResult.Duration.Round(time.Second)))
		if m.flashResult.Verified {
			b.WriteString(fmt.Sprintf("  SHA-256: %s (verified)\n", shortHash(m.flashResult.SHA256)))
		}
		if m.flashResult.WiFiWritten && m.wifi != nil {
			b.WriteString(styleSuccess.Render(fmt.Sprintf("  Wi-Fi:   ✓ Config for %q appended & verified\n", m.wifi.SSID)))
		}
		if m.flashResult.InstallConfigWritten && m.installConfig != nil {
			b.WriteString(styleSuccess.Render(fmt.Sprintf("  Config:  ✓ Server config (%s) appended & verified\n", m.installConfig.Hostname)))
		}
		b.WriteString("\nSafe to unplug your USB drive now.\n\n")
		b.WriteString(styleMuted.Render("[Enter / q] Exit"))
		return styleBox.Render(b.String())
	}

	phaseTitle := "Preparing..."
	switch m.flashPhase {
	case "preparing":
		if m.flashDetail != "" {
			phaseTitle = m.flashDetail
		}
	case "downloading":
		phaseTitle = "Downloading Realmkeep Installer ISO"
	case "cached", "local_iso":
		phaseTitle = m.flashDetail
	case "writing":
		phaseTitle = "Writing ISO to USB Drive"
	case "verifying":
		phaseTitle = "Verifying Written Data (SHA-256)"
	}

	b.WriteString(m.spinner.View() + " " + styleSelected.Render(phaseTitle) + "\n\n")

	pct := m.percent / 100.0
	if pct < 0 {
		pct = 0
	}
	if pct > 1 {
		pct = 1
	}
	b.WriteString("  " + m.progressBar.ViewAs(pct) + "\n\n")

	mbPerSec := m.bytesPerSec / (1000.0 * 1000.0)
	if m.totalBytes > 0 {
		b.WriteString(fmt.Sprintf("  %s / %s   •   %.1f MB/s\n",
			usb.FormatSize(uint64(m.bytesDone)),
			usb.FormatSize(uint64(m.totalBytes)),
			mbPerSec,
		))
	} else if m.bytesDone > 0 {
		b.WriteString(fmt.Sprintf("  %s   •   %.1f MB/s\n",
			usb.FormatSize(uint64(m.bytesDone)),
			mbPerSec,
		))
	}

	if m.wifi != nil {
		b.WriteString("\n" + styleMuted.Render(fmt.Sprintf("  Wi-Fi: %q trailer will be written & verified at 1 MiB boundary", m.wifi.SSID)) + "\n")
	}
	if m.opts.VerifyFlash {
		b.WriteString(styleMuted.Render("  Verify: Full SHA-256 readback check after write") + "\n")
	}
	b.WriteString("\n" + styleMuted.Render("Do not unplug the USB drive until complete.   •   [Ctrl+C] Cancel"))
	return styleBox.Render(b.String())
}

func (m usbTUIModel) viewWaiting() string {
	var b strings.Builder

	if m.flashResult != nil {
		summary := fmt.Sprintf("✓ USB flashed (%s in %s)",
			usb.FormatSize(uint64(m.flashResult.BytesWritten)),
			m.flashResult.Duration.Round(time.Second),
		)
		if m.flashResult.Verified {
			summary += fmt.Sprintf(" — SHA-256 %s verified", shortHash(m.flashResult.SHA256))
		}
		b.WriteString(styleSuccess.Render(summary) + "\n")
		if m.flashResult.WiFiWritten && m.wifi != nil {
			b.WriteString(styleSuccess.Render(fmt.Sprintf("✓ Wi-Fi config for %q appended to USB", m.wifi.SSID)) + "\n")
		}
		if m.flashResult.InstallConfigWritten && m.installConfig != nil {
			b.WriteString(styleSuccess.Render(fmt.Sprintf("✓ Server config (%s) appended to USB", m.installConfig.Hostname)) + "\n")
		}
		b.WriteString("\n")
	}

	b.WriteString(styleSelected.Render("Next steps:") + "\n")
	b.WriteString("  1. Unplug the USB drive from this computer.\n")
	if m.wifi != nil {
		b.WriteString("  2. Plug the USB drive into your old PC.\n")
	} else {
		b.WriteString("  2. Plug the USB drive and an Ethernet cable into your old PC.\n")
	}
	b.WriteString("  3. Power on the old PC & open its boot menu to boot from USB.\n")
	b.WriteString(styleMuted.Render("     Dell/Lenovo: F12 · HP: F9/Esc · ASUS/MSI/Gigabyte: F8/F11/F12 · Disable Secure Boot if USB won't boot") + "\n")
	b.WriteString("  4. Wait ~10 minutes — Ubuntu, Docker, and Realmkeep install automatically.\n\n")

	if m.serverOnline {
		b.WriteString(styleSuccess.Render("✓ Realmkeep is online at "+m.dashboardURL+"!") + "\n")
		if m.browserErr != nil {
			b.WriteString(styleWarn.Render(fmt.Sprintf("  Could not auto-open browser (%v). Open %s manually.", m.browserErr, m.dashboardURL)) + "\n")
		} else {
			b.WriteString("  Opened in your default browser.\n")
		}
		b.WriteString("\n" + styleMuted.Render("[o] Open browser again   •   [Enter / q] Exit"))
	} else {
		b.WriteString(fmt.Sprintf("%s Waiting for %s ...\n", m.spinner.View(), m.healthzURL))
		b.WriteString(styleMuted.Render("  Checking every 3 seconds — your browser will open automatically when ready.\n"))
		b.WriteString(styleMuted.Render(fmt.Sprintf("  If %s doesn't open automatically, check the old PC's monitor for its http://192.168.x.x:8080 LAN IP.\n", m.dashboardURL)))
		b.WriteString("\n" + styleMuted.Render("[q] Exit (you can open "+m.dashboardURL+" later)"))
	}

	return styleBox.Render(b.String())
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}
