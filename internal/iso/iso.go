package iso

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/usb"
	"gopkg.in/yaml.v3"
)

// DefaultReleaseBinaryURL is the default download URL for the realmkeep Linux amd64 binary.
const DefaultReleaseBinaryURL = "https://github.com/Ehan1213/realmkeep/releases/latest/download/realmkeep-linux-amd64"

const (
	sectorSize        = 2048
	systemAreaSectors = 16
	pvdSector         = 16
	vdstSector        = 17
	lPathTableSector  = 18
	mPathTableSector  = 19
	rootDirSector     = 20

	volumeID = "CIDATA"
)

// BuildConfig configures Ubuntu Server LTS cloud-init autoinstall seed generation.
type BuildConfig struct {
	Hostname           string
	Username           string
	SSHAuthorizedKey   string
	RealmkeepBinaryURL string
	ExportedYAML       []byte
	NetworkYAML        []byte
	WiFiSSID           string
	WiFiPassword       string
	UbuntuMirror       string
	StaticBinaryPath   string
	BundleInCDROM      bool
	InstallConfig      *usb.InstallConfig
}

func (c BuildConfig) normalized() BuildConfig {
	out := c
	if strings.TrimSpace(out.Hostname) == "" && out.InstallConfig != nil && strings.TrimSpace(out.InstallConfig.Hostname) != "" {
		out.Hostname = strings.TrimSpace(out.InstallConfig.Hostname)
	}
	if strings.TrimSpace(out.Hostname) == "" {
		out.Hostname = "realmkeep"
	}
	if strings.TrimSpace(out.Username) == "" {
		out.Username = "realmkeep"
	}
	if strings.TrimSpace(out.StaticBinaryPath) == "" && strings.TrimSpace(out.RealmkeepBinaryURL) == "" {
		out.RealmkeepBinaryURL = DefaultReleaseBinaryURL
	}
	return out
}

// RenderMetaData renders cloud-init meta-data YAML for NoCloud CIDATA seeds.
func RenderMetaData(cfg BuildConfig) ([]byte, error) {
	c := cfg.normalized()
	doc := map[string]string{
		"instance-id":    "realmkeep-" + c.Hostname,
		"local-hostname": c.Hostname,
	}
	b, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("marshal meta-data: %w", err)
	}
	return b, nil
}

// RenderWiFiNetworkConfig renders a cloud-init / netplan v2 network-config YAML
// enabling DHCP on both Ethernet (e*) and Wi-Fi (wl*) interfaces.
func RenderWiFiNetworkConfig(ssid, password string) ([]byte, error) {
	ssid = strings.TrimSpace(ssid)
	if ssid == "" {
		return nil, fmt.Errorf("%w: wifi ssid is required", core.ErrInvalidInput)
	}
	ap := map[string]any{}
	if password != "" {
		ap["password"] = password
	}
	doc := map[string]any{
		"version": 2,
		"ethernets": map[string]any{
			"all-eth": map[string]any{
				"match":    map[string]any{"name": "e*"},
				"dhcp4":    true,
				"optional": true,
			},
		},
		"wifis": map[string]any{
			"all-wifi": map[string]any{
				"match":         map[string]any{"name": "wl*"},
				"dhcp4":         true,
				"optional":      true,
				"access-points": map[string]any{ssid: ap},
			},
		},
	}
	b, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("marshal wifi network-config: %w", err)
	}
	return b, nil
}

const installConfigBootCmd = `python3 -c 'import hashlib, json, os, re, struct, subprocess, yaml
MAGIC = b"REALMKEEP_CONFIG_V1\n"
MIB = 1048576
TRAILER_SHIFT = 4096
ALLOWED_KEYS = {"hostname", "storage_mode", "mcp_install_mode", "backup_schedule_enabled", "sha256"}
HOST_RE = re.compile(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?")

def candidate_devices():
    override = os.environ.get("REALMKEEP_SCAN_DEVICE", "").strip()
    if override:
        return [override]
    devs = []
    try:
        src = subprocess.check_output(["findmnt", "-no", "SOURCE", "/cdrom"], text=True).strip()
        if src.startswith("/dev/"):
            pk = subprocess.check_output(["lsblk", "-ndo", "PKNAME", src], text=True).strip()
            devs.append("/dev/" + pk if pk else src)
    except Exception:
        pass
    try:
        out = subprocess.check_output(["lsblk", "-ndo", "PATH,TYPE,TRAN"], text=True)
        for line in out.splitlines():
            parts = line.split()
            if len(parts) >= 3 and parts[1] == "disk" and parts[2].lower() == "usb":
                if parts[0] not in devs:
                    devs.append(parts[0])
    except Exception:
        pass
    return devs

def scan_device(dev):
    try:
        with open(dev, "rb") as f:
            f.seek(0, os.SEEK_END)
            size = f.tell()
            offsets = []
            if size >= 34816:
                f.seek(32768)
                pvd = f.read(2048)
                if len(pvd) == 2048 and pvd[0] == 1 and pvd[1:6] == b"CD001":
                    sectors = struct.unpack("<I", pvd[80:84])[0]
                    iso_end = sectors * 2048
                    aligned = ((iso_end + MIB - 1) // MIB) * MIB
                    for delta in range(-1, 17):
                        off = aligned + delta * MIB + TRAILER_SHIFT
                        if 0 <= off < size:
                            offsets.append(off)
            if size >= MIB:
                tail = (size // MIB) * MIB
                for k in range(0, 17):
                    off = tail - k * MIB + TRAILER_SHIFT
                    if 0 <= off < size and off not in offsets:
                        offsets.append(off)
            for off in offsets:
                f.seek(off)
                blk = f.read(4096)
                if not blk.startswith(MAGIC):
                    continue
                rest = blk[len(MAGIC):]
                line = rest.split(b"\n", 1)[0].split(b"\x00", 1)[0]
                try:
                    obj = json.loads(line.decode("utf-8"))
                except Exception:
                    continue
                if not isinstance(obj, dict) or not set(obj.keys()).issubset(ALLOWED_KEYS):
                    continue
                hostname = obj.get("hostname", "")
                storage_mode = obj.get("storage_mode", "")
                mcp_install_mode = obj.get("mcp_install_mode", "")
                backup_enabled = obj.get("backup_schedule_enabled", None)
                want = obj.get("sha256", "")
                if not isinstance(hostname, str) or not isinstance(storage_mode, str) or not isinstance(mcp_install_mode, str) or not isinstance(want, str):
                    continue
                if backup_enabled is not None and not isinstance(backup_enabled, bool):
                    continue
                if hostname and not HOST_RE.fullmatch(hostname):
                    continue
                if storage_mode not in ("", "auto", "hdd_only"):
                    continue
                if mcp_install_mode not in ("", "none", "readonly", "operator"):
                    continue
                canon = {}
                if hostname:
                    canon["hostname"] = hostname
                if storage_mode:
                    canon["storage_mode"] = storage_mode
                if mcp_install_mode:
                    canon["mcp_install_mode"] = mcp_install_mode
                if backup_enabled is not None:
                    canon["backup_schedule_enabled"] = backup_enabled
                canonical_bytes = json.dumps(canon, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
                got = hashlib.sha256(canonical_bytes).hexdigest()
                if got == want.strip().lower():
                    return canon
    except Exception:
        pass
    return None

found = None
for dev in candidate_devices():
    found = scan_device(dev)
    if found is not None:
        break

if found is not None:
    out_path = os.environ.get("REALMKEEP_INSTALL_CONFIG_OUT", "/run/realmkeep-install-config.json")
    fd = os.open(out_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        json.dump(found, f, sort_keys=True, separators=(",", ":"))
        f.write("\n")
    os.chmod(out_path, 0o600)

    paths_env = os.environ.get("REALMKEEP_AUTOINSTALL_PATHS", "")
    cfg_paths = [p for p in paths_env.split(":") if p] if paths_env else ["/autoinstall.yaml", "/var/lib/cloud/instance/user-data.txt"]
    for cfg_path in cfg_paths:
        if not os.path.isfile(cfg_path):
            continue
        raw = open(cfg_path, "r", encoding="utf-8").read()
        has_cc = raw.startswith("#cloud-config")
        data = yaml.safe_load(raw)
        if not isinstance(data, dict):
            continue
        ai = data.get("autoinstall") if isinstance(data.get("autoinstall"), dict) else data
        changed = False
        if found.get("storage_mode") == "hdd_only":
            layout = ai.get("storage", {}).get("layout") if isinstance(ai.get("storage"), dict) else None
            if isinstance(layout, dict) and isinstance(layout.get("match"), dict) and "ssd" in layout["match"]:
                layout["match"].pop("ssd", None)
                if not layout["match"]:
                    layout.pop("match", None)
                changed = True
        if found.get("hostname"):
            ident = ai.get("identity")
            if not isinstance(ident, dict):
                ident = {}
                ai["identity"] = ident
            if ident.get("hostname") != found["hostname"]:
                ident["hostname"] = found["hostname"]
                changed = True
        if changed:
            dumped = yaml.safe_dump(data, sort_keys=False)
            if has_cc and not dumped.startswith("#cloud-config"):
                dumped = "#cloud-config\n" + dumped
            open(cfg_path, "w", encoding="utf-8").write(dumped)

    if found.get("hostname"):
        etc_hostname = os.environ.get("REALMKEEP_ETC_HOSTNAME", "/etc/hostname")
        try:
            open(etc_hostname, "w", encoding="utf-8").write(found["hostname"] + "\n")
        except Exception:
            pass
' || true`

const hddFallbackBootCmd = `python3 -c 'import os, subprocess, yaml
out = subprocess.check_output(["lsblk", "-ndo", "PATH,TYPE,ROTA,TRAN"], text=True)
has_ssd = False
for line in out.splitlines():
    parts = line.split()
    if len(parts) < 3:
        continue
    path, dtype, rota = parts[0], parts[1], parts[2]
    tran = parts[3].lower() if len(parts) > 3 else ""
    if dtype != "disk":
        continue
    if path.startswith(("/dev/loop", "/dev/sr", "/dev/fd", "/dev/ram", "/dev/zram")):
        continue
    if tran in ("usb", "sata-cd"):
        continue
    if rota == "0":
        has_ssd = True
        break
if not has_ssd:
    for cfg_path in ("/autoinstall.yaml", "/var/lib/cloud/instance/user-data.txt"):
        if not os.path.isfile(cfg_path):
            continue
        raw = open(cfg_path, "r", encoding="utf-8").read()
        has_cc = raw.startswith("#cloud-config")
        data = yaml.safe_load(raw)
        if not isinstance(data, dict):
            continue
        ai = data.get("autoinstall") if isinstance(data.get("autoinstall"), dict) else data
        layout = ai.get("storage", {}).get("layout") if isinstance(ai.get("storage"), dict) else None
        if isinstance(layout, dict) and isinstance(layout.get("match"), dict) and "ssd" in layout["match"]:
            layout["match"].pop("ssd", None)
            if not layout["match"]:
                layout.pop("match", None)
            dumped = yaml.safe_dump(data, sort_keys=False)
            if has_cc and not dumped.startswith("#cloud-config"):
                dumped = "#cloud-config\n" + dumped
            open(cfg_path, "w", encoding="utf-8").write(dumped)
' || true`

const wifiEarlyCmd = `python3 -c 'import hashlib, json, os, struct, subprocess, yaml
MAGIC = b"REALMKEEP_WIFI_V1\n"
NETPLAN = "/etc/netplan/90-realmkeep-wifi.yaml"
MIB = 1048576

def write_netplan(doc):
    fd = os.open(NETPLAN, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        yaml.safe_dump(doc, f, sort_keys=False)
    os.chmod(NETPLAN, 0o600)
    subprocess.run(["netplan", "apply"], check=False)

def candidate_devices():
    devs = []
    try:
        src = subprocess.check_output(["findmnt", "-no", "SOURCE", "/cdrom"], text=True).strip()
        if src.startswith("/dev/"):
            pk = subprocess.check_output(["lsblk", "-ndo", "PKNAME", src], text=True).strip()
            devs.append("/dev/" + pk if pk else src)
    except Exception:
        pass
    try:
        out = subprocess.check_output(["lsblk", "-ndo", "PATH,TYPE,TRAN"], text=True)
        for line in out.splitlines():
            parts = line.split()
            if len(parts) >= 3 and parts[1] == "disk" and parts[2].lower() == "usb":
                if parts[0] not in devs:
                    devs.append(parts[0])
    except Exception:
        pass
    return devs

def scan_device(dev):
    try:
        with open(dev, "rb") as f:
            f.seek(0, os.SEEK_END)
            size = f.tell()
            offsets = []
            if size >= 34816:
                f.seek(32768)
                pvd = f.read(2048)
                if len(pvd) == 2048 and pvd[0] == 1 and pvd[1:6] == b"CD001":
                    sectors = struct.unpack("<I", pvd[80:84])[0]
                    iso_end = sectors * 2048
                    aligned = ((iso_end + MIB - 1) // MIB) * MIB
                    for delta in range(-1, 17):
                        off = aligned + delta * MIB
                        if 0 <= off < size:
                            offsets.append(off)
            if size >= MIB:
                tail = (size // MIB) * MIB
                for k in range(0, 17):
                    off = tail - k * MIB
                    if 0 <= off < size and off not in offsets:
                        offsets.append(off)
            for off in offsets:
                f.seek(off)
                blk = f.read(4096)
                if not blk.startswith(MAGIC):
                    continue
                rest = blk[len(MAGIC):]
                line = rest.split(b"\n", 1)[0].split(b"\x00", 1)[0]
                obj = json.loads(line.decode("utf-8"))
                ssid = obj.get("ssid", "")
                pw = obj.get("password", "")
                want = obj.get("sha256", "")
                if not isinstance(ssid, str) or not ssid or not isinstance(pw, str) or not isinstance(want, str):
                    continue
                got = hashlib.sha256((ssid + "\x00" + pw).encode("utf-8")).hexdigest()
                if got == want.lower():
                    return ssid, pw
    except Exception:
        pass
    return None

found = None
for dev in candidate_devices():
    found = scan_device(dev)
    if found:
        break

if found:
    ssid, pw = found
    ap = {"password": pw} if pw else {}
    write_netplan({
        "network": {
            "version": 2,
            "wifis": {
                "all-wifi": {
                    "match": {"name": "wl*"},
                    "dhcp4": True,
                    "optional": True,
                    "access-points": {ssid: ap},
                }
            },
        }
    })
elif os.path.isfile("/cdrom/nocloud/network-config"):
    raw = open("/cdrom/nocloud/network-config", "r", encoding="utf-8").read()
    data = yaml.safe_load(raw)
    if isinstance(data, dict):
        net = data.get("network") if isinstance(data.get("network"), dict) else data
        if isinstance(net, dict) and "wifis" in net:
            write_netplan(data if "network" in data else {"network": data})
' || true`

const wifiLateCmd = `sh -c 'if [ -f /etc/netplan/90-realmkeep-wifi.yaml ]; then install -m 0600 /etc/netplan/90-realmkeep-wifi.yaml /target/etc/netplan/90-realmkeep-wifi.yaml; fi' || true`

const installConfigLateCmd = `sh -c 'if [ -f /run/realmkeep-install-config.json ]; then install -m 0600 /run/realmkeep-install-config.json /target/etc/realmkeep/install-config.json && curtin in-target -- chown realmkeep:realmkeep /etc/realmkeep/install-config.json; fi' || true`

// RenderUserData renders a #cloud-config Ubuntu Autoinstall user-data YAML document.
func RenderUserData(cfg BuildConfig) ([]byte, error) {
	c := cfg.normalized()
	if c.InstallConfig != nil {
		if err := c.InstallConfig.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %v", core.ErrInvalidInput, err)
		}
	}

	bootCmds := []string{
		installConfigBootCmd,
		hddFallbackBootCmd,
	}

	earlyCmds := []string{
		wifiEarlyCmd,
	}

	lateCmds := []string{
		wifiLateCmd,
		"curtin in-target -- mkdir -p /etc/realmkeep /var/lib/realmkeep /srv/realmkeep/games /srv/realmkeep/backups",
		"curtin in-target -- bash -lc 'id -u realmkeep >/dev/null 2>&1 || useradd -m -u 1000 -s /bin/bash realmkeep'",
		"curtin in-target -- chown -R 1000:1000 /etc/realmkeep /var/lib/realmkeep /srv/realmkeep",
		installConfigLateCmd,
		"curtin in-target -- ufw default deny incoming",
		"curtin in-target -- ufw default allow outgoing",
		"curtin in-target -- ufw allow 22/tcp",
		"curtin in-target -- ufw allow 8080/tcp",
		"curtin in-target -- ufw allow 5353/udp",
		"curtin in-target -- ufw --force enable",
		"curtin in-target -- systemctl enable avahi-daemon",
		"curtin in-target -- bash -lc 'lsblk -ndo PATH,TYPE,ROTA | while read -r d t r; do if [ \"$t\" = \"disk\" ] && [ \"$r\" = \"1\" ] && [ -z \"$(lsblk -nlo FSTYPE \"$d\" | tr -d \"[:space:]\")\" ] && [ \"$(lsblk -nlo TYPE \"$d\" | grep -c part)\" -eq 0 ]; then mkfs.ext4 -F -L realmkeep-hdd \"$d\" && mkdir -p /mnt/hdd && echo \"LABEL=realmkeep-hdd /mnt/hdd ext4 defaults,nofail 0 2\" >> /etc/fstab && break; fi; done'",
		"curtin in-target -- bash -lc 'if ! command -v docker >/dev/null 2>&1; then curl -fsSL https://get.docker.com | sh; fi'",
		"curtin in-target -- systemctl enable docker",
		fmt.Sprintf("curtin in-target -- usermod -aG docker %s", shellQuote(c.Username)),
	}

	if strings.TrimSpace(c.StaticBinaryPath) != "" {
		if c.BundleInCDROM {
			lateCmds = append(lateCmds,
				"cp /cdrom/nocloud/realmkeep /target/usr/local/bin/realmkeep",
				"chmod 0755 /target/usr/local/bin/realmkeep",
			)
		} else {
			lateCmds = append(lateCmds,
				"mkdir -p /mnt/cidata",
				"mount -o ro /dev/disk/by-label/CIDATA /mnt/cidata",
				"cp /mnt/cidata/realmkeep /target/usr/local/bin/realmkeep",
				"chmod 0755 /target/usr/local/bin/realmkeep",
				"umount /mnt/cidata",
			)
		}
	} else if strings.TrimSpace(c.RealmkeepBinaryURL) != "" {
		lateCmds = append(lateCmds,
			fmt.Sprintf("curtin in-target -- curl -fsSL -o /usr/local/bin/realmkeep %s", shellQuote(c.RealmkeepBinaryURL)),
			"curtin in-target -- chmod 0755 /usr/local/bin/realmkeep",
		)
	}

	if len(c.ExportedYAML) > 0 {
		encoded := base64.StdEncoding.EncodeToString(c.ExportedYAML)
		lateCmds = append(lateCmds,
			fmt.Sprintf("curtin in-target -- bash -lc 'echo %s | base64 -d > /etc/realmkeep/realmkeep.yaml'", encoded),
			"curtin in-target -- chmod 0600 /etc/realmkeep/realmkeep.yaml",
		)
	}

	if c.InstallConfig != nil {
		cfgJSON, err := json.Marshal(c.InstallConfig)
		if err != nil {
			return nil, fmt.Errorf("marshal install config: %w", err)
		}
		encoded := base64.StdEncoding.EncodeToString(cfgJSON)
		lateCmds = append(lateCmds,
			fmt.Sprintf("curtin in-target -- bash -lc 'if [ ! -f /etc/realmkeep/install-config.json ]; then echo %s | base64 -d > /etc/realmkeep/install-config.json && chmod 0600 /etc/realmkeep/install-config.json && chown realmkeep:realmkeep /etc/realmkeep/install-config.json; fi'", encoded),
		)
	}

	serviceUnit := `[Unit]
Description=Realmkeep Game Server Appliance Daemon
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service

[Service]
Type=simple
ExecStart=/usr/local/bin/realmkeep serve --data-dir /srv/realmkeep --db /var/lib/realmkeep/realmkeep.db --listen 0.0.0.0:8080
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
`
	serviceEncoded := base64.StdEncoding.EncodeToString([]byte(serviceUnit))
	lateCmds = append(lateCmds,
		fmt.Sprintf("curtin in-target -- bash -lc 'echo %s | base64 -d > /etc/systemd/system/realmkeep.service'", serviceEncoded),
		"curtin in-target -- chmod 0644 /etc/systemd/system/realmkeep.service",
		"curtin in-target -- systemctl enable realmkeep.service",
	)

	bannerScript := `#!/usr/bin/env bash
set -u
HOST_SHORT="$(hostname -s 2>/dev/null || echo realmkeep)"
LAN_IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
{
  echo ""
  echo "================================================================"
  echo "  Realmkeep is ready!"
  echo "  Open this address from your phone or computer browser:"
  echo ""
  echo "    http://${HOST_SHORT}.local:8080"
  if [ -n "${LAN_IP}" ]; then
    echo "    http://${LAN_IP}:8080"
  fi
  echo ""
  echo "  (Plug in Ethernet if no IP address is shown above.)"
  echo "================================================================"
  echo ""
} > /etc/issue
if [ -w /dev/tty1 ]; then
  cat /etc/issue > /dev/tty1 2>/dev/null || true
fi
`
	bannerService := `[Unit]
Description=Realmkeep Console Ready Banner
After=network-online.target realmkeep.service
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=/usr/local/bin/realmkeep-banner

[Install]
WantedBy=multi-user.target
`
	bannerScriptEncoded := base64.StdEncoding.EncodeToString([]byte(bannerScript))
	bannerServiceEncoded := base64.StdEncoding.EncodeToString([]byte(bannerService))
	lateCmds = append(lateCmds,
		fmt.Sprintf("curtin in-target -- bash -lc 'echo %s | base64 -d > /usr/local/bin/realmkeep-banner'", bannerScriptEncoded),
		"curtin in-target -- chmod 0755 /usr/local/bin/realmkeep-banner",
		fmt.Sprintf("curtin in-target -- bash -lc 'echo %s | base64 -d > /etc/systemd/system/realmkeep-banner.service'", bannerServiceEncoded),
		"curtin in-target -- chmod 0644 /etc/systemd/system/realmkeep-banner.service",
		"curtin in-target -- systemctl enable realmkeep-banner.service",
	)

	sshSection := map[string]any{
		"install-server": true,
		"allow-pw":       false,
	}
	if key := strings.TrimSpace(c.SSHAuthorizedKey); key != "" {
		sshSection["authorized-keys"] = []string{key}
	}

	storageLayout := map[string]any{
		"name": "direct",
	}
	if c.InstallConfig == nil || c.InstallConfig.StorageMode != usb.StorageHDDOnly {
		storageLayout["match"] = map[string]any{
			"ssd": true,
		}
	}

	autoinstall := map[string]any{
		"version":              1,
		"interactive-sections": []string{},
		"identity": map[string]any{
			"hostname": c.Hostname,
			"username": c.Username,
			"password": "!",
		},
		"storage": map[string]any{
			"layout": storageLayout,
		},
		"ssh": sshSection,
		"packages": []string{
			"avahi-daemon",
			"ca-certificates",
			"curl",
			"gnupg",
			"iptables",
			"openssh-server",
			"smartmontools",
			"ufw",
			"wpasupplicant",
		},
		"early-commands": earlyCmds,
		"late-commands":  lateCmds,
	}

	if mirror := strings.TrimSpace(c.UbuntuMirror); mirror != "" {
		autoinstall["apt"] = map[string]any{
			"preserve_sources_list": false,
			"primary": []map[string]any{
				{
					"arches": []string{"default"},
					"uri":    mirror,
				},
			},
		}
	}

	doc := map[string]any{
		"bootcmd":     bootCmds,
		"autoinstall": autoinstall,
	}

	body, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("marshal user-data: %w", err)
	}
	return append([]byte("#cloud-config\n"), body...), nil
}

// BuildCIDATAFiles renders the seed file map for a BuildConfig.
func BuildCIDATAFiles(cfg BuildConfig) (map[string][]byte, error) {
	userData, err := RenderUserData(cfg)
	if err != nil {
		return nil, err
	}
	metaData, err := RenderMetaData(cfg)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{
		"user-data": userData,
		"meta-data": metaData,
	}
	if len(cfg.NetworkYAML) > 0 {
		files["network-config"] = append([]byte(nil), cfg.NetworkYAML...)
	} else if strings.TrimSpace(cfg.WiFiSSID) != "" {
		wifiNet, err := RenderWiFiNetworkConfig(cfg.WiFiSSID, cfg.WiFiPassword)
		if err != nil {
			return nil, err
		}
		files["network-config"] = wifiNet
	}
	if strings.TrimSpace(cfg.StaticBinaryPath) != "" {
		binBytes, err := os.ReadFile(cfg.StaticBinaryPath)
		if err != nil {
			return nil, fmt.Errorf("read static binary %q: %w", cfg.StaticBinaryPath, err)
		}
		files["realmkeep"] = binBytes
	}
	return files, nil
}

// BuildCIDATAISO renders BuildConfig seed files and writes a CIDATA ISO9660+RockRidge image to w.
func BuildCIDATAISO(w io.Writer, cfg BuildConfig) error {
	files, err := BuildCIDATAFiles(cfg)
	if err != nil {
		return err
	}
	return WriteCIDATAISO(w, files)
}

var (
	grubTimeoutRe     = regexp.MustCompile(`(?m)^set timeout=.*$`)
	grubLinuxCasperRe = regexp.MustCompile(`^\s*linux\s+/casper/vmlinuz\b`)
)

// PatchGrubCfgForAutoinstall sets a short boot timeout and injects the cloud-init
// NoCloud autoinstall kernel parameter before "---" on the first linux /casper/vmlinuz line.
// It is idempotent if autoinstall is already present on that line.
func PatchGrubCfgForAutoinstall(grubCfg string) string {
	out := grubCfg
	if grubTimeoutRe.MatchString(out) {
		out = grubTimeoutRe.ReplaceAllString(out, "set timeout=3")
	} else {
		out = "set timeout=3\n" + out
	}

	const autoinstallArg = `autoinstall "ds=nocloud;s=/cdrom/nocloud/"`
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		if !grubLinuxCasperRe.MatchString(line) {
			continue
		}
		if !strings.Contains(line, "autoinstall") {
			if idx := strings.Index(line, "---"); idx >= 0 {
				lines[i] = line[:idx] + autoinstallArg + " " + line[idx:]
			} else {
				lines[i] = strings.TrimRight(line, " \t") + " " + autoinstallArg
			}
		}
		break
	}
	return strings.Join(lines, "\n")
}

// BuildAllInOneISO remasters an Ubuntu Server LTS ISO into a single bootable unattended
// USB ISO with the NoCloud autoinstall seed embedded at /nocloud using xorriso.
func BuildAllInOneISO(ctx context.Context, ubuntuISOPath, outISOPath string, cfg BuildConfig) error {
	info, err := os.Stat(ubuntuISOPath)
	if err != nil {
		return fmt.Errorf("stat ubuntu ISO %q: %w", ubuntuISOPath, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: ubuntu ISO path %q is a directory", core.ErrInvalidInput, ubuntuISOPath)
	}

	xorrisoPath, err := exec.LookPath("xorriso")
	if err != nil {
		return fmt.Errorf("xorriso is required to build a single-USB all-in-one ISO (install with: sudo apt install xorriso)")
	}

	cfg.BundleInCDROM = true
	files, err := BuildCIDATAFiles(cfg)
	if err != nil {
		return err
	}

	tmpDir, err := os.MkdirTemp("", "realmkeep-aio-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	nocloudDir := filepath.Join(tmpDir, "nocloud")
	if err := os.MkdirAll(nocloudDir, 0o755); err != nil {
		return fmt.Errorf("create nocloud dir: %w", err)
	}
	for name, data := range files {
		perm := os.FileMode(0o644)
		if name == "realmkeep" {
			perm = 0o755
		}
		if err := os.WriteFile(filepath.Join(nocloudDir, name), data, perm); err != nil {
			return fmt.Errorf("write nocloud file %q: %w", name, err)
		}
	}

	grubPath := filepath.Join(tmpDir, "grub.cfg")
	extractCmd := exec.CommandContext(ctx, xorrisoPath,
		"-osirrox", "on",
		"-indev", ubuntuISOPath,
		"-extract", "/boot/grub/grub.cfg", grubPath,
	)
	if out, err := extractCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("extract /boot/grub/grub.cfg from %q: %w: %s", ubuntuISOPath, err, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(grubPath, 0o644); err != nil {
		return fmt.Errorf("chmod extracted grub.cfg: %w", err)
	}

	grubRaw, err := os.ReadFile(grubPath)
	if err != nil {
		return fmt.Errorf("read extracted grub.cfg: %w", err)
	}
	patchedGrub := PatchGrubCfgForAutoinstall(string(grubRaw))
	if err := os.WriteFile(grubPath, []byte(patchedGrub), 0o644); err != nil {
		return fmt.Errorf("write patched grub.cfg: %w", err)
	}

	if dir := filepath.Dir(outISOPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create output directory: %w", err)
		}
	}

	remasterCmd := exec.CommandContext(ctx, xorrisoPath,
		"-indev", ubuntuISOPath,
		"-outdev", outISOPath,
		"-boot_image", "any", "replay",
		"-map", nocloudDir, "/nocloud",
		"-update", grubPath, "/boot/grub/grub.cfg",
	)
	if out, err := remasterCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("remaster ISO with xorriso: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

type isoFileEntry struct {
	name    string
	isoName string
	data    []byte
	lba     uint32
	inode   uint32
}

// WriteCIDATAISO writes a deterministic pure-Go ISO9660 + Rock Ridge (PX + NM) image
// with Volume ID "CIDATA" containing the given flat root files.
func WriteCIDATAISO(w io.Writer, files map[string][]byte) error {
	if w == nil {
		return fmt.Errorf("%w: output writer is nil", core.ErrInvalidInput)
	}

	names := make([]string, 0, len(files))
	for name := range files {
		if err := validateISOFilename(name); err != nil {
			return err
		}
		names = append(names, name)
	}
	sort.Strings(names)

	usedISO := make(map[string]struct{}, len(names))
	entries := make([]isoFileEntry, 0, len(names))
	for i, name := range names {
		isoName := makeUniqueISOName(name, usedISO)
		usedISO[isoName] = struct{}{}
		entries = append(entries, isoFileEntry{
			name:    name,
			isoName: isoName,
			data:    files[name],
			inode:   uint32(2 + i),
		})
	}

	// Pass 1: compute root directory extent size (multiple of 2048).
	rootDirEntries := append([]isoFileEntry(nil), entries...)
	sort.Slice(rootDirEntries, func(i, j int) bool {
		return rootDirEntries[i].isoName < rootDirEntries[j].isoName
	})

	pass1Dir, err := buildRootDirectoryBytes(rootDirSector, 0, rootDirEntries)
	if err != nil {
		return err
	}
	rootDirSize := uint32(len(pass1Dir))
	rootDirSectors := rootDirSize / sectorSize

	// Assign file LBAs deterministically in sorted key order.
	nextLBA := uint32(rootDirSector) + rootDirSectors
	lbaByName := make(map[string]uint32, len(entries))
	for i := range entries {
		if len(entries[i].data) == 0 {
			entries[i].lba = 0
		} else {
			entries[i].lba = nextLBA
			nextLBA += sectorsForLen(len(entries[i].data))
		}
		lbaByName[entries[i].name] = entries[i].lba
	}
	for i := range rootDirEntries {
		rootDirEntries[i].lba = lbaByName[rootDirEntries[i].name]
	}
	totalSectors := nextLBA

	// Pass 2: build final root directory bytes with exact rootDirSize and file LBAs.
	rootDirBytes, err := buildRootDirectoryBytes(rootDirSector, rootDirSize, rootDirEntries)
	if err != nil {
		return err
	}
	if uint32(len(rootDirBytes)) != rootDirSize {
		return fmt.Errorf("internal iso layout error: root dir size changed (%d != %d)", len(rootDirBytes), rootDirSize)
	}

	lPathTable := buildPathTable(rootDirSector, binary.LittleEndian)
	mPathTable := buildPathTable(rootDirSector, binary.BigEndian)
	pvd := buildPVD(totalSectors, uint32(len(lPathTable)), rootDirSector, rootDirSize)
	vdst := buildVDST()

	// Write 16-sector zero system area.
	var zeroSector [sectorSize]byte
	for i := 0; i < systemAreaSectors; i++ {
		if _, err := w.Write(zeroSector[:]); err != nil {
			return err
		}
	}

	// Sector 16: PVD.
	if _, err := w.Write(pvd); err != nil {
		return err
	}
	// Sector 17: VDST.
	if _, err := w.Write(vdst); err != nil {
		return err
	}
	// Sector 18: L-Path Table.
	if err := writePaddedSector(w, lPathTable); err != nil {
		return err
	}
	// Sector 19: M-Path Table.
	if err := writePaddedSector(w, mPathTable); err != nil {
		return err
	}
	// Sectors 20..: Root directory.
	if _, err := w.Write(rootDirBytes); err != nil {
		return err
	}

	// File data extents in sorted key order.
	for _, entry := range entries {
		if len(entry.data) == 0 {
			continue
		}
		if _, err := w.Write(entry.data); err != nil {
			return err
		}
		if rem := len(entry.data) % sectorSize; rem != 0 {
			if _, err := w.Write(zeroSector[:sectorSize-rem]); err != nil {
				return err
			}
		}
	}

	return nil
}

func validateISOFilename(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%w: invalid iso filename %q", core.ErrInvalidInput, name)
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("%w: iso filename %q must be a flat file without path separators", core.ErrInvalidInput, name)
	}
	if len(name) > 140 {
		return fmt.Errorf("%w: iso filename %q exceeds max Rock Ridge single-record length", core.ErrInvalidInput, name)
	}
	return nil
}

func makeUniqueISOName(name string, used map[string]struct{}) string {
	base, ext, hasDot := strings.Cut(name, ".")
	cleanBase := sanitizeISOChars(base, 8)
	if cleanBase == "" {
		cleanBase = "FILE"
	}
	cleanExt := ""
	if hasDot {
		cleanExt = sanitizeISOChars(ext, 3)
	}

	candidate := formatISOName(cleanBase, cleanExt)
	if _, exists := used[candidate]; !exists {
		return candidate
	}
	for idx := 1; idx < 10000; idx++ {
		suffix := fmt.Sprintf("_%d", idx)
		maxPrefix := 8 - len(suffix)
		if maxPrefix < 1 {
			maxPrefix = 1
		}
		prefix := cleanBase
		if len(prefix) > maxPrefix {
			prefix = prefix[:maxPrefix]
		}
		candidate = formatISOName(prefix+suffix, cleanExt)
		if _, exists := used[candidate]; !exists {
			return candidate
		}
	}
	return fmt.Sprintf("F%07d.;1", len(used)+1)
}

func sanitizeISOChars(s string, maxLen int) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		switch {
		case (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
		case r == '-' || r == '.' || r == ' ':
			b.WriteByte('_')
		}
		if b.Len() >= maxLen {
			break
		}
	}
	return b.String()
}

func formatISOName(base, ext string) string {
	return base + "." + ext + ";1"
}

func buildRootDirectoryBytes(rootLBA, rootSize uint32, entries []isoFileEntry) ([]byte, error) {
	records := make([][]byte, 0, len(entries)+2)

	// "." entry with SUSP SP + RR + PX.
	dotSU := make([]byte, 0, 7+5+44)
	dotSU = append(dotSU, 'S', 'P', 7, 1, 0xBE, 0xEF, 0)
	dotSU = append(dotSU, 'R', 'R', 5, 1, 0x09) // PX (bit 0) + NM (bit 3)
	dotSU = append(dotSU, buildRockRidgePX(0o040755, 2, 0, 0, 1)...)
	dotRec, err := buildDirectoryRecord(rootLBA, rootSize, 0x02, []byte{0x00}, dotSU)
	if err != nil {
		return nil, err
	}
	records = append(records, dotRec)

	// ".." entry with PX.
	dotdotSU := buildRockRidgePX(0o040755, 2, 0, 0, 1)
	dotdotRec, err := buildDirectoryRecord(rootLBA, rootSize, 0x02, []byte{0x01}, dotdotSU)
	if err != nil {
		return nil, err
	}
	records = append(records, dotdotRec)

	// File entries with PX + NM.
	for _, e := range entries {
		su := make([]byte, 0, 44+5+len(e.name))
		su = append(su, buildRockRidgePX(0o100644, 1, 0, 0, e.inode)...)
		su = append(su, buildRockRidgeNM(e.name)...)
		rec, err := buildDirectoryRecord(e.lba, uint32(len(e.data)), 0x00, []byte(e.isoName), su)
		if err != nil {
			return nil, err
		}
		records = append(records, rec)
	}

	var out bytes.Buffer
	sectorUsed := 0
	for _, rec := range records {
		if sectorUsed+len(rec) > sectorSize {
			// ECMA-119 §6.8.1.1: directory records cannot cross sector boundaries.
			out.Write(make([]byte, sectorSize-sectorUsed))
			sectorUsed = 0
		}
		out.Write(rec)
		sectorUsed += len(rec)
	}
	if sectorUsed > 0 || out.Len() == 0 {
		out.Write(make([]byte, sectorSize-sectorUsed))
	}
	return out.Bytes(), nil
}

func buildDirectoryRecord(lba, dataLen uint32, flags byte, fileID []byte, systemUse []byte) ([]byte, error) {
	idPad := 0
	if len(fileID)%2 == 0 {
		idPad = 1
	}
	totalLen := 33 + len(fileID) + idPad + len(systemUse)
	if totalLen%2 != 0 {
		totalLen++
	}
	if totalLen > 254 {
		return nil, fmt.Errorf("%w: directory record length %d exceeds ISO9660 limit 254", core.ErrInvalidInput, totalLen)
	}

	rec := make([]byte, totalLen)
	rec[0] = byte(totalLen)
	rec[1] = 0 // Extended attribute record length
	putBoth32(rec[2:10], lba)
	putBoth32(rec[10:18], dataLen)
	// Fixed deterministic timestamp: 2025-01-01 00:00:00 UTC.
	rec[18] = 125 // 1900 + 125 = 2025
	rec[19] = 1
	rec[20] = 1
	rec[21] = 0
	rec[22] = 0
	rec[23] = 0
	rec[24] = 0
	rec[25] = flags
	rec[26] = 0 // File unit size
	rec[27] = 0 // Interleave gap size
	putBoth16(rec[28:32], 1)
	rec[32] = byte(len(fileID))
	copy(rec[33:33+len(fileID)], fileID)
	suStart := 33 + len(fileID) + idPad
	copy(rec[suStart:], systemUse)
	return rec, nil
}

func buildRockRidgePX(mode, nlink, uid, gid, ino uint32) []byte {
	px := make([]byte, 44)
	px[0] = 'P'
	px[1] = 'X'
	px[2] = 44
	px[3] = 1
	putBoth32(px[4:12], mode)
	putBoth32(px[12:20], nlink)
	putBoth32(px[20:28], uid)
	putBoth32(px[28:36], gid)
	putBoth32(px[36:44], ino)
	return px
}

func buildRockRidgeNM(name string) []byte {
	nm := make([]byte, 5+len(name))
	nm[0] = 'N'
	nm[1] = 'M'
	nm[2] = byte(len(nm))
	nm[3] = 1
	nm[4] = 0x00 // complete name
	copy(nm[5:], name)
	return nm
}

func buildPathTable(rootLBA uint32, order binary.ByteOrder) []byte {
	pt := make([]byte, 10)
	pt[0] = 1 // Directory Identifier Length
	pt[1] = 0 // Extended Attribute Record Length
	order.PutUint32(pt[2:6], rootLBA)
	order.PutUint16(pt[6:8], 1) // Parent directory number (1-indexed root)
	pt[8] = 0x00                // Root directory identifier
	pt[9] = 0x00                // Padding byte
	return pt
}

func buildPVD(totalSectors, pathTableSize, rootLBA, rootSize uint32) []byte {
	pvd := make([]byte, sectorSize)
	pvd[0] = 0x01
	copy(pvd[1:6], "CD001")
	pvd[6] = 0x01
	putSpacePadded(pvd[8:40], "LINUX")
	putSpacePadded(pvd[40:72], volumeID)
	putBoth32(pvd[80:88], totalSectors)
	putBoth16(pvd[120:124], 1) // Volume Set Size
	putBoth16(pvd[124:128], 1) // Volume Sequence Number
	putBoth16(pvd[128:132], sectorSize)
	putBoth32(pvd[132:140], pathTableSize)
	binary.LittleEndian.PutUint32(pvd[140:144], lPathTableSector)
	binary.BigEndian.PutUint32(pvd[148:152], mPathTableSector)

	// Root directory record inside PVD (strictly 34 bytes, no SUSP).
	rootRec, _ := buildDirectoryRecord(rootLBA, rootSize, 0x02, []byte{0x00}, nil)
	copy(pvd[156:190], rootRec)

	putSpacePadded(pvd[190:318], "")
	putSpacePadded(pvd[318:446], "")
	putSpacePadded(pvd[446:574], "")
	putSpacePadded(pvd[574:702], "REALMKEEP")
	putSpacePadded(pvd[702:739], "")
	putSpacePadded(pvd[739:776], "")
	putSpacePadded(pvd[776:813], "")

	copy(pvd[813:830], "2025010100000000\x00")
	copy(pvd[830:847], "2025010100000000\x00")
	copy(pvd[847:864], "0000000000000000\x00")
	copy(pvd[864:881], "2025010100000000\x00")
	pvd[881] = 0x01 // File structure version
	return pvd
}

func buildVDST() []byte {
	vdst := make([]byte, sectorSize)
	vdst[0] = 0xFF
	copy(vdst[1:6], "CD001")
	vdst[6] = 0x01
	return vdst
}

func writePaddedSector(w io.Writer, data []byte) error {
	var sec [sectorSize]byte
	copy(sec[:], data)
	_, err := w.Write(sec[:])
	return err
}

func sectorsForLen(n int) uint32 {
	if n <= 0 {
		return 0
	}
	return uint32((n + sectorSize - 1) / sectorSize)
}

func putBoth16(dst []byte, v uint16) {
	binary.LittleEndian.PutUint16(dst[0:2], v)
	binary.BigEndian.PutUint16(dst[2:4], v)
}

func putBoth32(dst []byte, v uint32) {
	binary.LittleEndian.PutUint32(dst[0:4], v)
	binary.BigEndian.PutUint32(dst[4:8], v)
}

func putSpacePadded(dst []byte, s string) {
	for i := range dst {
		dst[i] = ' '
	}
	copy(dst, s)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
