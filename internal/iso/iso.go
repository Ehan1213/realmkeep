package iso

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/Ehan1213/realmkeep/internal/core"
	"gopkg.in/yaml.v3"
)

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
	UbuntuMirror       string
	StaticBinaryPath   string
}

func (c BuildConfig) normalized() BuildConfig {
	out := c
	if strings.TrimSpace(out.Hostname) == "" {
		out.Hostname = "realmkeep"
	}
	if strings.TrimSpace(out.Username) == "" {
		out.Username = "realmkeep"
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

// RenderUserData renders a #cloud-config Ubuntu Autoinstall user-data YAML document.
func RenderUserData(cfg BuildConfig) ([]byte, error) {
	c := cfg.normalized()

	lateCmds := []string{
		"curtin in-target -- mkdir -p /etc/realmkeep /var/lib/realmkeep /srv/realmkeep/data /srv/realmkeep/backups",
		"curtin in-target -- bash -lc 'id -u realmkeep >/dev/null 2>&1 || useradd -m -u 1000 -s /bin/bash realmkeep'",
		"curtin in-target -- chown -R 1000:1000 /etc/realmkeep /var/lib/realmkeep /srv/realmkeep",
		"curtin in-target -- ufw default deny incoming",
		"curtin in-target -- ufw default allow outgoing",
		"curtin in-target -- ufw allow 22/tcp",
		"curtin in-target -- ufw --force enable",
		"curtin in-target -- bash -lc 'if ! command -v docker >/dev/null 2>&1; then curl -fsSL https://get.docker.com | sh; fi'",
		"curtin in-target -- systemctl enable docker",
		fmt.Sprintf("curtin in-target -- usermod -aG docker %s", shellQuote(c.Username)),
	}

	if strings.TrimSpace(c.StaticBinaryPath) != "" {
		lateCmds = append(lateCmds,
			"cp /cdrom/realmkeep /target/usr/local/bin/realmkeep",
			"chmod 0755 /target/usr/local/bin/realmkeep",
		)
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

	serviceUnit := `[Unit]
Description=Realmkeep Game Server Appliance Daemon
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service

[Service]
Type=simple
ExecStart=/usr/local/bin/realmkeep serve --data-dir /srv/realmkeep/data --db /var/lib/realmkeep/realmkeep.db --listen 0.0.0.0:8080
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

	sshSection := map[string]any{
		"install-server": true,
		"allow-pw":       false,
	}
	if key := strings.TrimSpace(c.SSHAuthorizedKey); key != "" {
		sshSection["authorized-keys"] = []string{key}
	}

	autoinstall := map[string]any{
		"version": 1,
		"identity": map[string]any{
			"hostname": c.Hostname,
			"username": c.Username,
			"password": "!",
		},
		"ssh": sshSection,
		"packages": []string{
			"ca-certificates",
			"curl",
			"gnupg",
			"iptables",
			"openssh-server",
			"smartmontools",
			"ufw",
		},
		"late-commands": lateCmds,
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
