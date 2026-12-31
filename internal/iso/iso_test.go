package iso

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/usb"
	"gopkg.in/yaml.v3"
)

func TestRenderUserDataAndMetaData(t *testing.T) {
	cfg := BuildConfig{
		Hostname:           "homelab-01",
		Username:           "admin",
		SSHAuthorizedKey:   "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey user@dev",
		RealmkeepBinaryURL: "https://github.com/Ehan1213/realmkeep/releases/latest/download/realmkeep-linux-amd64",
		ExportedYAML:       []byte("version: 1\nhost:\n  name: homelab-01\n"),
		UbuntuMirror:       "http://mirror.example.com/ubuntu",
	}

	metaRaw, err := RenderMetaData(cfg)
	if err != nil {
		t.Fatalf("RenderMetaData: %v", err)
	}
	var meta map[string]string
	if err := yaml.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatalf("unmarshal meta-data: %v", err)
	}
	if meta["local-hostname"] != "homelab-01" || meta["instance-id"] != "realmkeep-homelab-01" {
		t.Fatalf("unexpected meta-data: %+v", meta)
	}

	userRaw, err := RenderUserData(cfg)
	if err != nil {
		t.Fatalf("RenderUserData: %v", err)
	}
	if !strings.HasPrefix(string(userRaw), "#cloud-config\n") {
		t.Fatalf("expected #cloud-config header, got:\n%s", string(userRaw))
	}

	var parsed map[string]any
	if err := yaml.Unmarshal(userRaw, &parsed); err != nil {
		t.Fatalf("user-data is invalid YAML: %v\n%s", err, string(userRaw))
	}
	ai, ok := parsed["autoinstall"].(map[string]any)
	if !ok {
		t.Fatalf("missing autoinstall section in user-data")
	}
	if ai["version"] != 1 {
		t.Fatalf("unexpected autoinstall version: %v", ai["version"])
	}

	userStr := string(userRaw)
	for _, want := range []string{
		"realmkeep.service",
		"realmkeep-banner.service",
		"/etc/realmkeep/realmkeep.yaml",
		"/srv/realmkeep/games",
		"ufw default deny incoming",
		"get.docker.com",
		"http://mirror.example.com/ubuntu",
	} {
		if !strings.Contains(userStr, want) {
			t.Fatalf("user-data missing %q", want)
		}
	}

	re := regexp.MustCompile(`echo ([A-Za-z0-9+/=]+) \| base64 -d > /etc/systemd/system/realmkeep\.service`)
	match := re.FindStringSubmatch(userStr)
	if len(match) != 2 {
		t.Fatalf("user-data missing base64-encoded realmkeep.service unit")
	}
	unitBytes, err := base64.StdEncoding.DecodeString(match[1])
	if err != nil {
		t.Fatalf("decode realmkeep.service unit: %v", err)
	}
	unitStr := string(unitBytes)
	if !strings.Contains(unitStr, "--data-dir /srv/realmkeep ") {
		t.Fatalf("realmkeep.service unit missing standardized --data-dir /srv/realmkeep:\n%s", unitStr)
	}
	if strings.Contains(unitStr, "--data-dir /srv/realmkeep/data") {
		t.Fatalf("realmkeep.service unit must not use /srv/realmkeep/data:\n%s", unitStr)
	}
}

func TestWriteCIDATAISOReadbackAndDeterminism(t *testing.T) {
	cfg := BuildConfig{
		Hostname:           "seed-node",
		Username:           "realmkeep",
		SSHAuthorizedKey:   "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISeedKey op@host",
		RealmkeepBinaryURL: "https://example.invalid/realmkeep",
		ExportedYAML:       []byte("version: 1\n"),
		NetworkYAML:        []byte("version: 2\nethernets:\n  eth0:\n    dhcp4: true\n"),
	}

	files, err := BuildCIDATAFiles(cfg)
	if err != nil {
		t.Fatalf("BuildCIDATAFiles: %v", err)
	}
	files["empty-marker"] = []byte{}
	files["large-blob.bin"] = bytes.Repeat([]byte("REALMKEEP-ISO-TEST-"), 300) // > 2 sectors

	var isoA, isoB bytes.Buffer
	if err := WriteCIDATAISO(&isoA, files); err != nil {
		t.Fatalf("WriteCIDATAISO A: %v", err)
	}
	if err := WriteCIDATAISO(&isoB, files); err != nil {
		t.Fatalf("WriteCIDATAISO B: %v", err)
	}

	if isoA.Len()%sectorSize != 0 {
		t.Fatalf("ISO length %d is not a multiple of %d", isoA.Len(), sectorSize)
	}
	if sha256.Sum256(isoA.Bytes()) != sha256.Sum256(isoB.Bytes()) {
		t.Fatalf("WriteCIDATAISO is not deterministic across repeated calls")
	}

	parsed, err := parseISO9660ForTest(isoA.Bytes())
	if err != nil {
		t.Fatalf("parseISO9660ForTest: %v", err)
	}

	if parsed.volumeID != "CIDATA" {
		t.Fatalf("Volume ID = %q, want %q", parsed.volumeID, "CIDATA")
	}
	if parsed.logicalBlockSize != sectorSize {
		t.Fatalf("Logical block size = %d, want %d", parsed.logicalBlockSize, sectorSize)
	}
	if parsed.volumeSpaceSectors*sectorSize != uint32(isoA.Len()) {
		t.Fatalf("Volume space size %d sectors != image bytes %d", parsed.volumeSpaceSectors, isoA.Len())
	}
	if len(parsed.files) != len(files) {
		t.Fatalf("read back %d files, want %d", len(parsed.files), len(files))
	}

	for name, wantBytes := range files {
		gotBytes, ok := parsed.files[name]
		if !ok {
			t.Fatalf("missing Rock Ridge file %q in parsed ISO", name)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("file %q mismatch: got %d bytes, want %d bytes", name, len(gotBytes), len(wantBytes))
		}
	}
}

func TestWriteCIDATAISOStaticBinaryAndValidation(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "realmkeep")
	binContent := []byte("#!/bin/sh\necho realmkeep\n")
	if err := os.WriteFile(binPath, binContent, 0o755); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	err := BuildCIDATAISO(&buf, BuildConfig{
		Hostname:         "static-host",
		StaticBinaryPath: binPath,
	})
	if err != nil {
		t.Fatalf("BuildCIDATAISO: %v", err)
	}

	parsed, err := parseISO9660ForTest(buf.Bytes())
	if err != nil {
		t.Fatalf("parseISO9660ForTest: %v", err)
	}
	if !bytes.Equal(parsed.files["realmkeep"], binContent) {
		t.Fatalf("static binary content mismatch in ISO")
	}
	userDataStr := string(parsed.files["user-data"])
	for _, want := range []string{
		"mkdir -p /mnt/cidata",
		"mount -o ro /dev/disk/by-label/CIDATA /mnt/cidata",
		"cp /mnt/cidata/realmkeep /target/usr/local/bin/realmkeep",
		"chmod 0755 /target/usr/local/bin/realmkeep",
		"umount /mnt/cidata",
	} {
		if !strings.Contains(userDataStr, want) {
			t.Fatalf("expected user-data to contain %q", want)
		}
	}

	// Reject invalid filenames.
	err = WriteCIDATAISO(&bytes.Buffer{}, map[string][]byte{"../evil": []byte("x")})
	if !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for bad filename, got %v", err)
	}
}

func TestWriteCIDATAISOManyFilesSpansMultipleDirSectors(t *testing.T) {
	files := make(map[string][]byte)
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("config-file-%02d.yaml", i)
		files[name] = []byte(fmt.Sprintf("index: %d\n", i))
	}

	var buf bytes.Buffer
	if err := WriteCIDATAISO(&buf, files); err != nil {
		t.Fatalf("WriteCIDATAISO: %v", err)
	}

	parsed, err := parseISO9660ForTest(buf.Bytes())
	if err != nil {
		t.Fatalf("parseISO9660ForTest: %v", err)
	}
	if len(parsed.files) != 40 {
		t.Fatalf("got %d files, want 40", len(parsed.files))
	}
	for name, want := range files {
		if !bytes.Equal(parsed.files[name], want) {
			t.Fatalf("content mismatch for %s", name)
		}
	}
}

func TestWriteCIDATAISOLongFilenamesAndExportedYAML(t *testing.T) {
	// Boundary: 140-char filename + colliding 8.3 prefix + ExportedYAML with special chars.
	long140 := strings.Repeat("a", 135) + ".yaml"
	long139 := strings.Repeat("a", 134) + ".yaml"
	long141 := strings.Repeat("b", 136) + ".yaml"

	if err := WriteCIDATAISO(&bytes.Buffer{}, map[string][]byte{
		long141: []byte("too long"),
	}); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for 141-char filename, got %v", err)
	}

	cfg := BuildConfig{
		Hostname:         "long-name-host",
		Username:         "op'user",
		SSHAuthorizedKey: "ssh-ed25519 AAAAKey op@host",
		ExportedYAML:     []byte("schema_version: 1\nhost:\n  name: 'quotes & lines'\n"),
	}
	files, err := BuildCIDATAFiles(cfg)
	if err != nil {
		t.Fatalf("BuildCIDATAFiles: %v", err)
	}
	files[long140] = []byte("payload-140")
	files[long139] = []byte("payload-139")

	var buf bytes.Buffer
	if err := WriteCIDATAISO(&buf, files); err != nil {
		t.Fatalf("WriteCIDATAISO with 140-char filename: %v", err)
	}
	parsed, err := parseISO9660ForTest(buf.Bytes())
	if err != nil {
		t.Fatalf("parseISO9660ForTest: %v", err)
	}
	if !bytes.Equal(parsed.files[long140], []byte("payload-140")) || !bytes.Equal(parsed.files[long139], []byte("payload-139")) {
		t.Fatalf("long filename readback mismatch")
	}
	if !strings.Contains(string(parsed.files["user-data"]), "/etc/realmkeep/realmkeep.yaml") {
		t.Fatalf("expected ExportedYAML command in user-data")
	}
}

func TestRenderUserDataAvahiAndDefaultURL(t *testing.T) {
	userRaw, err := RenderUserData(BuildConfig{
		Hostname: "lan-box",
	})
	if err != nil {
		t.Fatalf("RenderUserData: %v", err)
	}
	userStr := string(userRaw)

	for _, want := range []string{
		"avahi-daemon",
		"curtin in-target -- ufw allow 5353/udp",
		"curtin in-target -- systemctl enable avahi-daemon",
		DefaultReleaseBinaryURL,
	} {
		if !strings.Contains(userStr, want) {
			t.Fatalf("user-data missing %q:\n%s", want, userStr)
		}
	}

	var parsed map[string]any
	if err := yaml.Unmarshal(userRaw, &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	ai := parsed["autoinstall"].(map[string]any)
	pkgs := ai["packages"].([]any)
	foundAvahi := false
	for _, p := range pkgs {
		if p == "avahi-daemon" {
			foundAvahi = true
			break
		}
	}
	if !foundAvahi {
		t.Fatalf("avahi-daemon not found in autoinstall.packages: %v", pkgs)
	}
}

func TestRenderUserDataBundleInCDROM(t *testing.T) {
	userRaw, err := RenderUserData(BuildConfig{
		Hostname:         "aio-host",
		StaticBinaryPath: "/tmp/realmkeep",
		BundleInCDROM:    true,
	})
	if err != nil {
		t.Fatalf("RenderUserData: %v", err)
	}
	userStr := string(userRaw)

	if !strings.Contains(userStr, "cp /cdrom/nocloud/realmkeep /target/usr/local/bin/realmkeep") {
		t.Fatalf("expected /cdrom/nocloud/realmkeep copy command, got:\n%s", userStr)
	}
	if !strings.Contains(userStr, "chmod 0755 /target/usr/local/bin/realmkeep") {
		t.Fatalf("expected chmod 0755 command, got:\n%s", userStr)
	}
	if strings.Contains(userStr, "/dev/disk/by-label/CIDATA") {
		t.Fatalf("BundleInCDROM mode must not mount /dev/disk/by-label/CIDATA:\n%s", userStr)
	}
	if strings.Contains(userStr, DefaultReleaseBinaryURL) {
		t.Fatalf("BundleInCDROM mode with StaticBinaryPath must not use DefaultReleaseBinaryURL:\n%s", userStr)
	}
}

func TestPatchGrubCfgForAutoinstall(t *testing.T) {
	ubuntuGrub := `set timeout=30

loadfont unicode

set menu_color_normal=white/black
set menu_color_highlight=black/light-gray

menuentry "Try or Install Ubuntu Server" {
	set gfxpayload=keep
	linux	/casper/vmlinuz  ---
	initrd	/casper/initrd
}
menuentry "Ubuntu Server with the HWE kernel" {
	set gfxpayload=keep
	linux	/casper/hwe-vmlinuz  ---
	initrd	/casper/hwe-initrd
}
menuentry "Ubuntu Server (safe graphics)" {
	set gfxpayload=keep
	linux	/casper/vmlinuz nomodeset  ---
	initrd	/casper/initrd
}
`
	got := PatchGrubCfgForAutoinstall(ubuntuGrub)
	if !strings.Contains(got, "set timeout=3\n") || strings.Contains(got, "set timeout=30") {
		t.Fatalf("expected set timeout=3 replacement, got:\n%s", got)
	}
	wantLine := `linux	/casper/vmlinuz  autoinstall "ds=nocloud;s=/cdrom/nocloud/" ---`
	if !strings.Contains(got, wantLine) {
		t.Fatalf("expected patched first linux line %q, got:\n%s", wantLine, got)
	}
	if strings.Count(got, "autoinstall") != 1 {
		t.Fatalf("expected autoinstall to be injected once, got %d:\n%s", strings.Count(got, "autoinstall"), got)
	}

	// Idempotent on second pass.
	gotAgain := PatchGrubCfgForAutoinstall(got)
	if gotAgain != got {
		t.Fatalf("PatchGrubCfgForAutoinstall is not idempotent:\nfirst:\n%s\nsecond:\n%s", got, gotAgain)
	}

	// Prepends timeout when missing.
	noTimeout := "menuentry \"Try or Install Ubuntu Server\" {\n\tlinux /casper/vmlinuz ---\n}\n"
	patchedNoTimeout := PatchGrubCfgForAutoinstall(noTimeout)
	if !strings.HasPrefix(patchedNoTimeout, "set timeout=3\n") {
		t.Fatalf("expected prepended set timeout=3, got:\n%s", patchedNoTimeout)
	}
	if !strings.Contains(patchedNoTimeout, `autoinstall "ds=nocloud;s=/cdrom/nocloud/" ---`) {
		t.Fatalf("expected autoinstall parameter before ---, got:\n%s", patchedNoTimeout)
	}
}

func TestRenderUserDataHDDFallbackAndWiFiSupport(t *testing.T) {
	userRaw, err := RenderUserData(BuildConfig{
		Hostname: "old-pc",
	})
	if err != nil {
		t.Fatalf("RenderUserData: %v", err)
	}
	if !strings.HasPrefix(string(userRaw), "#cloud-config\n") {
		t.Fatalf("expected #cloud-config header")
	}

	var parsed map[string]any
	if err := yaml.Unmarshal(userRaw, &parsed); err != nil {
		t.Fatalf("rendered user-data is invalid YAML: %v\n%s", err, string(userRaw))
	}

	// Verify bootcmd HDD-only fallback logic.
	bootCmds, ok := parsed["bootcmd"].([]any)
	if !ok || len(bootCmds) == 0 {
		t.Fatalf("missing top-level bootcmd in user-data: %#v", parsed["bootcmd"])
	}
	bootJoined := fmt.Sprint(bootCmds)
	for _, want := range []string{
		"lsblk",
		"PATH,TYPE,ROTA,TRAN",
		"/autoinstall.yaml",
		"sata-cd",
		"|| true",
	} {
		if !strings.Contains(bootJoined, want) {
			t.Fatalf("bootcmd missing %q:\n%s", want, bootJoined)
		}
	}

	ai, ok := parsed["autoinstall"].(map[string]any)
	if !ok {
		t.Fatalf("missing autoinstall section")
	}

	// Verify wpasupplicant is in autoinstall.packages.
	pkgs, ok := ai["packages"].([]any)
	if !ok {
		t.Fatalf("missing autoinstall.packages")
	}
	foundWPA := false
	for _, p := range pkgs {
		if p == "wpasupplicant" {
			foundWPA = true
			break
		}
	}
	if !foundWPA {
		t.Fatalf("wpasupplicant not found in autoinstall.packages: %v", pkgs)
	}

	// Verify early-commands contains REALMKEEP_WIFI_V1 trailer + netplan setup.
	earlyCmds, ok := ai["early-commands"].([]any)
	if !ok || len(earlyCmds) == 0 {
		t.Fatalf("missing autoinstall.early-commands")
	}
	earlyJoined := fmt.Sprint(earlyCmds)
	for _, want := range []string{
		"REALMKEEP_WIFI_V1",
		"/etc/netplan/90-realmkeep-wifi.yaml",
		"/cdrom/nocloud/network-config",
		"netplan",
		"wl*",
		"sha256",
		"|| true",
	} {
		if !strings.Contains(earlyJoined, want) {
			t.Fatalf("early-commands missing %q:\n%s", want, earlyJoined)
		}
	}

	// Verify late-commands persists /etc/netplan/90-realmkeep-wifi.yaml to /target.
	lateCmds, ok := ai["late-commands"].([]any)
	if !ok || len(lateCmds) == 0 {
		t.Fatalf("missing autoinstall.late-commands")
	}
	lateJoined := fmt.Sprint(lateCmds)
	for _, want := range []string{
		"/etc/netplan/90-realmkeep-wifi.yaml",
		"/target/etc/netplan/90-realmkeep-wifi.yaml",
		"0600",
		"|| true",
	} {
		if !strings.Contains(lateJoined, want) {
			t.Fatalf("late-commands missing %q:\n%s", want, lateJoined)
		}
	}
}

func TestBuildCIDATAFilesWithWiFiOptions(t *testing.T) {
	files, err := BuildCIDATAFiles(BuildConfig{
		Hostname:     "wifi-node",
		WiFiSSID:     "HomeNet-5G",
		WiFiPassword: "super-secret-pass",
	})
	if err != nil {
		t.Fatalf("BuildCIDATAFiles: %v", err)
	}
	netRaw, ok := files["network-config"]
	if !ok {
		t.Fatalf("expected network-config to be generated when WiFiSSID is set")
	}

	var netDoc map[string]any
	if err := yaml.Unmarshal(netRaw, &netDoc); err != nil {
		t.Fatalf("network-config is invalid YAML: %v\n%s", err, string(netRaw))
	}
	if netDoc["version"] != 2 {
		t.Fatalf("unexpected network-config version: %v", netDoc["version"])
	}
	wifis, ok := netDoc["wifis"].(map[string]any)
	if !ok {
		t.Fatalf("missing wifis section in network-config: %s", string(netRaw))
	}
	allWifi, ok := wifis["all-wifi"].(map[string]any)
	if !ok {
		t.Fatalf("missing all-wifi entry in wifis")
	}
	aps, ok := allWifi["access-points"].(map[string]any)
	if !ok {
		t.Fatalf("missing access-points in all-wifi")
	}
	apCfg, ok := aps["HomeNet-5G"].(map[string]any)
	if !ok || apCfg["password"] != "super-secret-pass" {
		t.Fatalf("unexpected access-point config: %#v", aps)
	}

	if _, err := RenderWiFiNetworkConfig("   ", "pw"); !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for blank WiFiSSID, got %v", err)
	}
}

func TestRenderUserDataInstallConfigSupport(t *testing.T) {
	userRaw, err := RenderUserData(BuildConfig{
		Hostname: "realmkeep",
	})
	if err != nil {
		t.Fatalf("RenderUserData: %v", err)
	}

	var parsed map[string]any
	if err := yaml.Unmarshal(userRaw, &parsed); err != nil {
		t.Fatalf("rendered user-data is invalid YAML: %v\n%s", err, string(userRaw))
	}

	bootCmds, ok := parsed["bootcmd"].([]any)
	if !ok || len(bootCmds) < 2 {
		t.Fatalf("expected at least 2 bootcmd entries (installConfigBootCmd + hddFallbackBootCmd), got %#v", parsed["bootcmd"])
	}
	firstBoot := fmt.Sprint(bootCmds[0])
	secondBoot := fmt.Sprint(bootCmds[1])
	for _, want := range []string{
		"REALMKEEP_CONFIG_V1",
		"TRAILER_SHIFT = 4096",
		"/run/realmkeep-install-config.json",
		"hdd_only",
		"storage_mode",
		"backup_schedule_enabled",
		"/etc/hostname",
		"|| true",
	} {
		if !strings.Contains(firstBoot, want) {
			t.Fatalf("first bootcmd missing %q:\n%s", want, firstBoot)
		}
	}
	if !strings.Contains(secondBoot, "PATH,TYPE,ROTA,TRAN") {
		t.Fatalf("expected second bootcmd to be hddFallbackBootCmd, got:\n%s", secondBoot)
	}

	ai := parsed["autoinstall"].(map[string]any)
	lateCmds, ok := ai["late-commands"].([]any)
	if !ok || len(lateCmds) == 0 {
		t.Fatalf("missing autoinstall.late-commands")
	}
	lateJoined := fmt.Sprint(lateCmds)
	for _, want := range []string{
		"/run/realmkeep-install-config.json",
		"/target/etc/realmkeep/install-config.json",
		"chown realmkeep:realmkeep /etc/realmkeep/install-config.json",
		"0600",
	} {
		if !strings.Contains(lateJoined, want) {
			t.Fatalf("late-commands missing %q:\n%s", want, lateJoined)
		}
	}
	// Autoinstall must never download or install skills/.
	for _, forbidden := range []string{"realmkeep-skills", "skills.tar.gz", "/skills"} {
		if strings.Contains(lateJoined, forbidden) {
			t.Fatalf("late-commands must not download or install skills (found %q):\n%s", forbidden, lateJoined)
		}
	}
}

func TestRenderUserDataBuildTimeInstallConfig(t *testing.T) {
	backupsOff := false
	cfg := BuildConfig{
		InstallConfig: &usb.InstallConfig{
			Hostname:              "gamebox-01",
			StorageMode:           usb.StorageHDDOnly,
			MCPInstallMode:        usb.MCPInstallReadOnly,
			BackupScheduleEnabled: &backupsOff,
		},
	}

	metaRaw, err := RenderMetaData(cfg)
	if err != nil {
		t.Fatalf("RenderMetaData: %v", err)
	}
	var meta map[string]string
	if err := yaml.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatalf("unmarshal meta-data: %v", err)
	}
	if meta["local-hostname"] != "gamebox-01" || meta["instance-id"] != "realmkeep-gamebox-01" {
		t.Fatalf("unexpected meta-data with InstallConfig hostname: %+v", meta)
	}

	userRaw, err := RenderUserData(cfg)
	if err != nil {
		t.Fatalf("RenderUserData: %v", err)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(userRaw, &parsed); err != nil {
		t.Fatalf("invalid YAML: %v", err)
	}
	ai := parsed["autoinstall"].(map[string]any)
	ident := ai["identity"].(map[string]any)
	if ident["hostname"] != "gamebox-01" {
		t.Fatalf("identity.hostname = %v, want gamebox-01", ident["hostname"])
	}
	layout := ai["storage"].(map[string]any)["layout"].(map[string]any)
	if _, hasMatch := layout["match"]; hasMatch {
		t.Fatalf("expected storage.layout.match to be omitted for StorageHDDOnly, got %#v", layout)
	}

	userStr := string(userRaw)
	re := regexp.MustCompile(`if \[ ! -f /etc/realmkeep/install-config\.json \]; then echo ([A-Za-z0-9+/=]+) \| base64 -d > /etc/realmkeep/install-config\.json`)
	match := re.FindStringSubmatch(userStr)
	if len(match) != 2 {
		t.Fatalf("missing build-time install-config.json fallback in late-commands:\n%s", userStr)
	}
	decoded, err := base64.StdEncoding.DecodeString(match[1])
	if err != nil {
		t.Fatalf("base64 decode build-time install-config.json: %v", err)
	}
	var gotCfg usb.InstallConfig
	if err := json.Unmarshal(decoded, &gotCfg); err != nil {
		t.Fatalf("unmarshal build-time install-config.json: %v", err)
	}
	if gotCfg.Hostname != "gamebox-01" || gotCfg.StorageMode != usb.StorageHDDOnly || gotCfg.MCPInstallMode != usb.MCPInstallReadOnly || gotCfg.BackupScheduleEnabled == nil || *gotCfg.BackupScheduleEnabled {
		t.Fatalf("unexpected decoded build-time InstallConfig: %+v", gotCfg)
	}

	// Reject invalid InstallConfig.
	_, err = RenderUserData(BuildConfig{
		InstallConfig: &usb.InstallConfig{Hostname: "INVALID_HOST"},
	})
	if !errors.Is(err, core.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid InstallConfig, got %v", err)
	}
}

func TestInstallConfigBootCmdExecution(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	if err := exec.Command("python3", "-c", "import yaml").Run(); err != nil {
		t.Skip("PyYAML not available in python3")
	}

	// Render a standard user-data (auto storage with match.ssd: true, hostname: realmkeep).
	userRaw, err := RenderUserData(BuildConfig{Hostname: "realmkeep"})
	if err != nil {
		t.Fatalf("RenderUserData: %v", err)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(userRaw, &parsed); err != nil {
		t.Fatalf("unmarshal user-data: %v", err)
	}
	bootCmds := parsed["bootcmd"].([]any)
	cmdStr, ok := bootCmds[0].(string)
	if !ok {
		t.Fatalf("bootcmd[0] is not a string: %T", bootCmds[0])
	}

	// Build a real base ISO9660 image with a valid PVD.
	var baseISO bytes.Buffer
	if err := BuildCIDATAISO(&baseISO, BuildConfig{Hostname: "realmkeep"}); err != nil {
		t.Fatalf("BuildCIDATAISO: %v", err)
	}
	isoBytes := baseISO.Bytes()

	buildDiskImage := func(t *testing.T, trailer []byte) string {
		t.Helper()
		imgPath := filepath.Join(t.TempDir(), "usb.img")
		if trailer == nil {
			if err := os.WriteFile(imgPath, isoBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			return imgPath
		}
		cfgOff := usb.InstallConfigTrailerOffset(int64(len(isoBytes)))
		buf := make([]byte, cfgOff+int64(len(trailer)))
		copy(buf, isoBytes)
		// Also place a Wi-Fi trailer in the Wi-Fi slot to verify coexistence.
		wifiTrailer, err := usb.EncodeWiFiTrailer(usb.WiFiConfig{SSID: "LabWiFi", Password: "secret"})
		if err != nil {
			t.Fatal(err)
		}
		copy(buf[usb.WiFiTrailerOffset(int64(len(isoBytes))):], wifiTrailer)
		copy(buf[cfgOff:], trailer)
		if err := os.WriteFile(imgPath, buf, 0o600); err != nil {
			t.Fatal(err)
		}
		return imgPath
	}

	runBootCmd := func(t *testing.T, imgPath string) (outJSONPath, autoinstallPath, etcHostnamePath string) {
		t.Helper()
		dir := t.TempDir()
		outJSONPath = filepath.Join(dir, "realmkeep-install-config.json")
		autoinstallPath = filepath.Join(dir, "autoinstall.yaml")
		etcHostnamePath = filepath.Join(dir, "hostname")
		if err := os.WriteFile(autoinstallPath, userRaw, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(etcHostnamePath, []byte("realmkeep\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", cmdStr)
		cmd.Env = append(os.Environ(),
			"REALMKEEP_SCAN_DEVICE="+imgPath,
			"REALMKEEP_AUTOINSTALL_PATHS="+autoinstallPath,
			"REALMKEEP_ETC_HOSTNAME="+etcHostnamePath,
			"REALMKEEP_INSTALL_CONFIG_OUT="+outJSONPath,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("installConfigBootCmd failed: %v\noutput: %s", err, string(out))
		}
		return outJSONPath, autoinstallPath, etcHostnamePath
	}

	t.Run("hdd_only_and_hostname_and_backups_false", func(t *testing.T) {
		backupsOff := false
		wantCfg := usb.InstallConfig{
			Hostname:              "retro-pc",
			StorageMode:           usb.StorageHDDOnly,
			MCPInstallMode:        usb.MCPInstallOperator,
			BackupScheduleEnabled: &backupsOff,
		}
		trailer, err := usb.EncodeInstallConfigTrailer(wantCfg)
		if err != nil {
			t.Fatalf("EncodeInstallConfigTrailer: %v", err)
		}
		imgPath := buildDiskImage(t, trailer)
		outJSONPath, autoinstallPath, etcHostnamePath := runBootCmd(t, imgPath)

		info, err := os.Stat(outJSONPath)
		if err != nil {
			t.Fatalf("expected %s to exist: %v", outJSONPath, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("install-config.json mode = %o, want 0600", perm)
		}
		rawJSON, err := os.ReadFile(outJSONPath)
		if err != nil {
			t.Fatal(err)
		}
		var rawMap map[string]any
		if err := json.Unmarshal(rawJSON, &rawMap); err != nil {
			t.Fatalf("invalid JSON written to %s: %v", outJSONPath, err)
		}
		if _, hasSHA := rawMap["sha256"]; hasSHA {
			t.Fatalf("install-config.json should not include trailer sha256 wrapper: %s", string(rawJSON))
		}
		var gotCfg usb.InstallConfig
		if err := json.Unmarshal(rawJSON, &gotCfg); err != nil {
			t.Fatalf("unmarshal InstallConfig: %v", err)
		}
		if gotCfg.Hostname != wantCfg.Hostname || gotCfg.StorageMode != wantCfg.StorageMode || gotCfg.MCPInstallMode != wantCfg.MCPInstallMode || gotCfg.BackupScheduleEnabled == nil || *gotCfg.BackupScheduleEnabled != false {
			t.Fatalf("got InstallConfig %+v, want %+v", gotCfg, wantCfg)
		}

		patchedRaw, err := os.ReadFile(autoinstallPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(patchedRaw), "#cloud-config\n") {
			t.Fatalf("patched autoinstall.yaml lost #cloud-config header")
		}
		var patched map[string]any
		if err := yaml.Unmarshal(patchedRaw, &patched); err != nil {
			t.Fatalf("patched autoinstall.yaml is invalid YAML: %v", err)
		}
		ai := patched["autoinstall"].(map[string]any)
		if gotHost := ai["identity"].(map[string]any)["hostname"]; gotHost != "retro-pc" {
			t.Fatalf("patched identity.hostname = %v, want retro-pc", gotHost)
		}
		layout := ai["storage"].(map[string]any)["layout"].(map[string]any)
		if _, hasMatch := layout["match"]; hasMatch {
			t.Fatalf("expected storage.layout.match to be stripped for hdd_only, got %#v", layout)
		}

		hostBytes, err := os.ReadFile(etcHostnamePath)
		if err != nil {
			t.Fatal(err)
		}
		if string(hostBytes) != "retro-pc\n" {
			t.Fatalf("/etc/hostname = %q, want %q", string(hostBytes), "retro-pc\n")
		}
	})

	t.Run("auto_storage_preserves_ssd_match", func(t *testing.T) {
		backupsOn := true
		wantCfg := usb.InstallConfig{
			Hostname:              "ssd-box",
			StorageMode:           usb.StorageAuto,
			MCPInstallMode:        usb.MCPInstallReadOnly,
			BackupScheduleEnabled: &backupsOn,
		}
		trailer, err := usb.EncodeInstallConfigTrailer(wantCfg)
		if err != nil {
			t.Fatalf("EncodeInstallConfigTrailer: %v", err)
		}
		imgPath := buildDiskImage(t, trailer)
		outJSONPath, autoinstallPath, _ := runBootCmd(t, imgPath)

		if _, err := os.Stat(outJSONPath); err != nil {
			t.Fatalf("expected %s to exist: %v", outJSONPath, err)
		}
		patchedRaw, err := os.ReadFile(autoinstallPath)
		if err != nil {
			t.Fatal(err)
		}
		var patched map[string]any
		if err := yaml.Unmarshal(patchedRaw, &patched); err != nil {
			t.Fatalf("patched autoinstall.yaml is invalid YAML: %v", err)
		}
		ai := patched["autoinstall"].(map[string]any)
		if gotHost := ai["identity"].(map[string]any)["hostname"]; gotHost != "ssd-box" {
			t.Fatalf("patched identity.hostname = %v, want ssd-box", gotHost)
		}
		match := ai["storage"].(map[string]any)["layout"].(map[string]any)["match"].(map[string]any)
		if match["ssd"] != true {
			t.Fatalf("expected storage.layout.match.ssd to remain true for auto storage, got %#v", match)
		}
	})

	t.Run("tampered_checksum_rejected", func(t *testing.T) {
		trailer, err := usb.EncodeInstallConfigTrailer(usb.InstallConfig{
			Hostname:    "tampered-pc",
			StorageMode: usb.StorageHDDOnly,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Tamper with hostname in JSON without updating sha256.
		tampered := bytes.Replace(trailer, []byte("tampered-pc"), []byte("tampered-xx"), 1)
		imgPath := buildDiskImage(t, tampered)
		outJSONPath, autoinstallPath, etcHostnamePath := runBootCmd(t, imgPath)

		if _, err := os.Stat(outJSONPath); !os.IsNotExist(err) {
			t.Fatalf("expected tampered trailer to be rejected, but %s was created", outJSONPath)
		}
		gotAI, err := os.ReadFile(autoinstallPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotAI, userRaw) {
			t.Fatalf("autoinstall.yaml should not be modified for tampered trailer")
		}
		gotHost, err := os.ReadFile(etcHostnamePath)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotHost) != "realmkeep\n" {
			t.Fatalf("/etc/hostname should not be modified for tampered trailer, got %q", string(gotHost))
		}
	})

	t.Run("no_trailer_exits_cleanly", func(t *testing.T) {
		imgPath := buildDiskImage(t, nil)
		outJSONPath, autoinstallPath, etcHostnamePath := runBootCmd(t, imgPath)

		if _, err := os.Stat(outJSONPath); !os.IsNotExist(err) {
			t.Fatalf("expected no %s when no trailer is present", outJSONPath)
		}
		gotAI, err := os.ReadFile(autoinstallPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotAI, userRaw) {
			t.Fatalf("autoinstall.yaml should remain untouched when no trailer is present")
		}
		gotHost, err := os.ReadFile(etcHostnamePath)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotHost) != "realmkeep\n" {
			t.Fatalf("/etc/hostname should remain untouched when no trailer is present, got %q", string(gotHost))
		}
	})
}

type parsedISO struct {
	volumeID           string
	logicalBlockSize   uint16
	volumeSpaceSectors uint32
	files              map[string][]byte
}

// parseISO9660ForTest independently parses the ECMA-119 PVD, VDST, L/M path tables,
// root directory entries, and Rock Ridge PX/NM fields to verify byte-exact readback.
func parseISO9660ForTest(iso []byte) (*parsedISO, error) {
	if len(iso) < (rootDirSector+1)*sectorSize {
		return nil, fmt.Errorf("iso too small: %d bytes", len(iso))
	}

	pvd := iso[pvdSector*sectorSize : (pvdSector+1)*sectorSize]
	if pvd[0] != 0x01 || string(pvd[1:6]) != "CD001" || pvd[6] != 0x01 {
		return nil, fmt.Errorf("invalid PVD header")
	}

	vdst := iso[vdstSector*sectorSize : (vdstSector+1)*sectorSize]
	if vdst[0] != 0xFF || string(vdst[1:6]) != "CD001" || vdst[6] != 0x01 {
		return nil, fmt.Errorf("invalid VDST header")
	}

	volID := strings.TrimRight(string(pvd[40:72]), " ")
	volSpace := binary.LittleEndian.Uint32(pvd[80:84])
	if binary.BigEndian.Uint32(pvd[84:88]) != volSpace {
		return nil, fmt.Errorf("PVD volume space both-endian mismatch")
	}
	blkSize := binary.LittleEndian.Uint16(pvd[128:130])
	if binary.BigEndian.Uint16(pvd[130:132]) != blkSize {
		return nil, fmt.Errorf("PVD logical block size both-endian mismatch")
	}

	ptSize := binary.LittleEndian.Uint32(pvd[132:136])
	lptLBA := binary.LittleEndian.Uint32(pvd[140:144])
	mptLBA := binary.BigEndian.Uint32(pvd[148:152])
	if ptSize < 10 {
		return nil, fmt.Errorf("unexpected path table size %d", ptSize)
	}

	lpt := iso[int(lptLBA)*sectorSize : (int(lptLBA)+1)*sectorSize]
	mpt := iso[int(mptLBA)*sectorSize : (int(mptLBA)+1)*sectorSize]
	lRoot := binary.LittleEndian.Uint32(lpt[2:6])
	mRoot := binary.BigEndian.Uint32(mpt[2:6])
	if lRoot != mRoot {
		return nil, fmt.Errorf("L-path root LBA %d != M-path root LBA %d", lRoot, mRoot)
	}

	pvdRoot := pvd[156:190]
	rootLBA := binary.LittleEndian.Uint32(pvdRoot[2:6])
	rootSize := binary.LittleEndian.Uint32(pvdRoot[10:14])
	if rootLBA != lRoot {
		return nil, fmt.Errorf("PVD root LBA %d != path table root LBA %d", rootLBA, lRoot)
	}

	rootStart := int(rootLBA) * sectorSize
	rootEnd := rootStart + int(rootSize)
	if rootEnd > len(iso) {
		return nil, fmt.Errorf("root directory extends past ISO end")
	}

	rootBytes := iso[rootStart:rootEnd]
	files := make(map[string][]byte)
	sawSP := false

	offset := 0
	for offset < len(rootBytes) {
		recLen := int(rootBytes[offset])
		if recLen == 0 {
			// Skip zero padding to next sector boundary.
			nextSector := ((offset / sectorSize) + 1) * sectorSize
			offset = nextSector
			continue
		}
		if offset+recLen > len(rootBytes) {
			return nil, fmt.Errorf("directory record overflows root directory")
		}
		rec := rootBytes[offset : offset+recLen]
		offset += recLen

		fileLBA := binary.LittleEndian.Uint32(rec[2:6])
		fileSize := binary.LittleEndian.Uint32(rec[10:14])
		flags := rec[25]
		fiLen := int(rec[32])
		fileID := rec[33 : 33+fiLen]

		suStart := 33 + fiLen
		if fiLen%2 == 0 {
			suStart++
		}
		su := rec[suStart:]

		var rrName string
		sawPX := false
		for i := 0; i+4 <= len(su); {
			sig := string(su[i : i+2])
			slen := int(su[i+2])
			if slen < 4 || i+slen > len(su) {
				break
			}
			field := su[i : i+slen]
			switch sig {
			case "SP":
				if slen >= 7 && field[4] == 0xBE && field[5] == 0xEF {
					sawSP = true
				}
			case "PX":
				if slen == 44 {
					sawPX = true
				}
			case "NM":
				if slen >= 5 {
					rrName += string(field[5:])
				}
			}
			i += slen
		}

		// Directory entries "." and ".." have fileID 0x00 and 0x01.
		if flags&0x02 != 0 {
			if len(fileID) == 1 && (fileID[0] == 0x00 || fileID[0] == 0x01) {
				if !sawPX {
					return nil, fmt.Errorf("directory entry %x missing Rock Ridge PX", fileID)
				}
				continue
			}
		}

		if !sawPX {
			return nil, fmt.Errorf("file %q missing Rock Ridge PX field", string(fileID))
		}
		if rrName == "" {
			return nil, fmt.Errorf("file %q missing Rock Ridge NM field", string(fileID))
		}

		if fileSize == 0 {
			files[rrName] = []byte{}
			continue
		}
		dataStart := int(fileLBA) * sectorSize
		dataEnd := dataStart + int(fileSize)
		if dataEnd > len(iso) {
			return nil, fmt.Errorf("file %q data extent (%d..%d) exceeds ISO size %d", rrName, dataStart, dataEnd, len(iso))
		}
		files[rrName] = append([]byte(nil), iso[dataStart:dataEnd]...)
	}

	if !sawSP {
		return nil, fmt.Errorf("root '.' entry missing SUSP SP signature")
	}

	return &parsedISO{
		volumeID:           volID,
		logicalBlockSize:   blkSize,
		volumeSpaceSectors: volSpace,
		files:              files,
	}, nil
}
