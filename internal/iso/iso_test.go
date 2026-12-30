package iso

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ehan1213/realmkeep/internal/core"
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
		"/etc/realmkeep/realmkeep.yaml",
		"ufw default deny incoming",
		"get.docker.com",
		"http://mirror.example.com/ubuntu",
	} {
		if !strings.Contains(userStr, want) {
			t.Fatalf("user-data missing %q", want)
		}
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
	if !strings.Contains(string(parsed.files["user-data"]), "cp /cdrom/realmkeep /target/usr/local/bin/realmkeep") {
		t.Fatalf("expected user-data to copy /cdrom/realmkeep")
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
