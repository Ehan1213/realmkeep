package usb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseLSBLKJSON(t *testing.T) {
	sample := `{
	  "blockdevices": [
	    {
	      "name": "nvme0n1",
	      "path": "/dev/nvme0n1",
	      "size": 512110190592,
	      "model": "Samsung SSD 980",
	      "vendor": null,
	      "tran": "nvme",
	      "rm": false,
	      "hotplug": false,
	      "type": "disk",
	      "children": [
	        {"name": "nvme0n1p1", "type": "part", "mountpoint": "/boot/efi"},
	        {"name": "nvme0n1p2", "type": "part", "mountpoint": "/"}
	      ]
	    },
	    {
	      "name": "sda",
	      "path": "/dev/sda",
	      "size": 2000398934016,
	      "model": "WDC WD20EZBX",
	      "vendor": "ATA",
	      "tran": "sata",
	      "rm": false,
	      "hotplug": false,
	      "type": "disk"
	    },
	    {
	      "name": "sdb",
	      "path": "/dev/sdb",
	      "size": "31465865216",
	      "model": "Ultra Fit",
	      "vendor": "SanDisk ",
	      "tran": "usb",
	      "rm": true,
	      "hotplug": true,
	      "type": "disk",
	      "children": [
	        {"name": "sdb1", "type": "part", "mountpoint": "/media/user/USB"}
	      ]
	    },
	    {
	      "name": "sdc",
	      "path": "/dev/sdc",
	      "size": 16000000000,
	      "model": "LiveOS USB",
	      "vendor": "Generic",
	      "tran": "usb",
	      "rm": true,
	      "hotplug": true,
	      "type": "disk",
	      "children": [
	        {"name": "sdc1", "type": "part", "mountpoint": "/"}
	      ]
	    },
	    {
	      "name": "loop0",
	      "path": "/dev/loop0",
	      "size": 104857600,
	      "tran": null,
	      "rm": false,
	      "hotplug": false,
	      "type": "loop"
	    }
	  ]
	}`

	drives, err := ParseLSBLKJSON([]byte(sample))
	if err != nil {
		t.Fatalf("ParseLSBLKJSON: %v", err)
	}
	if len(drives) != 1 {
		t.Fatalf("expected exactly 1 eligible USB drive, got %d: %+v", len(drives), drives)
	}
	d := drives[0]
	if d.DevicePath != "/dev/sdb" || d.Vendor != "SanDisk" || d.Model != "Ultra Fit" {
		t.Fatalf("unexpected drive metadata: %+v", d)
	}
	if d.SizeBytes != 31465865216 {
		t.Fatalf("unexpected size: %d", d.SizeBytes)
	}
	if len(d.MountPoints) != 1 || d.MountPoints[0] != "/media/user/USB" {
		t.Fatalf("unexpected mount points: %+v", d.MountPoints)
	}
	if !strings.Contains(d.Label(), "/dev/sdb") || !strings.Contains(d.Label(), "SanDisk Ultra Fit") {
		t.Fatalf("unexpected label: %q", d.Label())
	}
}

func TestParseMacOSDiskutilInfo(t *testing.T) {
	usbInfo := `   Device Identifier:         disk4
   Device Node:               /dev/disk4
   Whole:                     Yes
   Part of Whole:             disk4
   Device / Media Name:       SanDisk Ultra USB 3.0
   Protocol:                  USB
   Internal:                  No
   Virtual:                   No
   Removable Media:           Removable
   Disk Size:                 31.5 GB (31465865216 Bytes) (exactly 61456768 512-Byte-Units)
`
	d, ok := ParseMacOSDiskutilInfo("/dev/disk4", usbInfo)
	if !ok || d == nil {
		t.Fatalf("expected USB disk4 to be accepted")
	}
	if d.DevicePath != "/dev/disk4" || d.RawDevicePath != "/dev/rdisk4" {
		t.Fatalf("unexpected macOS device paths: %+v", d)
	}
	if d.SizeBytes != 31465865216 || d.Model != "SanDisk Ultra USB 3.0" {
		t.Fatalf("unexpected macOS disk details: %+v", d)
	}

	internalInfo := `   Device Identifier:         disk0
   Internal:                  Yes
   Virtual:                   No
   Protocol:                  Apple Fabric
   Disk Size:                 500.0 GB (500000000000 Bytes)
`
	if _, ok := ParseMacOSDiskutilInfo("/dev/disk0", internalInfo); ok {
		t.Fatalf("expected internal disk0 to be rejected")
	}
}

func TestParseWindowsDiskJSON(t *testing.T) {
	single := `{"Number":2,"FriendlyName":"SanDisk Ultra","Size":31465865216,"BusType":"USB","IsSystem":false,"IsBoot":false}`
	drives, err := ParseWindowsDiskJSON([]byte(single))
	if err != nil {
		t.Fatalf("ParseWindowsDiskJSON single: %v", err)
	}
	if len(drives) != 1 || drives[0].DevicePath != `\\.\PhysicalDrive2` {
		t.Fatalf("unexpected single windows drive: %+v", drives)
	}

	multi := `[
		{"Number":0,"FriendlyName":"NVMe OS","Size":512000000000,"BusType":"NVMe","IsSystem":true,"IsBoot":true},
		{"Number":1,"FriendlyName":"USB Boot","Size":16000000000,"BusType":"USB","IsSystem":false,"IsBoot":true},
		{"Number":3,"FriendlyName":"Kingston DataTraveler","Size":64000000000,"BusType":"USB","IsSystem":false,"IsBoot":false}
	]`
	drives, err = ParseWindowsDiskJSON([]byte(multi))
	if err != nil {
		t.Fatalf("ParseWindowsDiskJSON multi: %v", err)
	}
	if len(drives) != 1 || drives[0].DevicePath != `\\.\PhysicalDrive3` || drives[0].Model != "Kingston DataTraveler" {
		t.Fatalf("unexpected multi windows drives: %+v", drives)
	}
}

func TestValidateTargetDriveSafety(t *testing.T) {
	drives := []Drive{
		{
			DevicePath:  "/dev/sdb",
			Name:        "sdb",
			Model:       "Test USB",
			SizeBytes:   8 * 1000 * 1000 * 1000, // 8 GB
			Transport:   "usb",
			Removable:   true,
			MountPoints: []string{"/media/user/USB"},
		},
	}

	// Valid match by path or short name.
	if d, err := ValidateTargetDrive("/dev/sdb", 2*1000*1000*1000, drives); err != nil || d.DevicePath != "/dev/sdb" {
		t.Fatalf("expected valid target, got d=%+v err=%v", d, err)
	}
	if d, err := ValidateTargetDrive("sdb", 2*1000*1000*1000, drives); err != nil || d.DevicePath != "/dev/sdb" {
		t.Fatalf("expected short name match, got d=%+v err=%v", d, err)
	}

	// Reject unknown / internal disk.
	if _, err := ValidateTargetDrive("/dev/nvme0n1", 1024, drives); err == nil {
		t.Fatalf("expected error for non-USB internal disk")
	}

	// Reject ISO larger than USB drive.
	if _, err := ValidateTargetDrive("/dev/sdb", 16*1000*1000*1000, drives); err == nil {
		t.Fatalf("expected error when ISO exceeds USB capacity")
	}

	// Reject drive with critical mountpoint even if present in list.
	badDrives := []Drive{{
		DevicePath:  "/dev/sdc",
		SizeBytes:   32 * 1000 * 1000 * 1000,
		MountPoints: []string{"/boot/efi"},
	}}
	if _, err := ValidateTargetDrive("/dev/sdc", 1024, badDrives); err == nil {
		t.Fatalf("expected error for drive with /boot/efi mountpoint")
	}
}

func TestFlashISOWriteAndVerify(t *testing.T) {
	tmp := t.TempDir()
	isoPath := filepath.Join(tmp, "test.iso")
	targetPath := filepath.Join(tmp, "fake-usb.img")

	payload := bytes.Repeat([]byte("REALMKEEP-FLASH-BLOCK-0123456789"), 2048) // 64 KiB
	if err := os.WriteFile(isoPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	expectedHashBytes := sha256.Sum256(payload)
	expectedHash := hex.EncodeToString(expectedHashBytes[:])

	var sawWrite, sawVerify bool
	res, err := FlashISO(context.Background(), FlashOptions{
		ISOPath:        isoPath,
		DevicePath:     targetPath,
		Verify:         true,
		SkipDriveCheck: true,
		ProgressFn: func(p Progress) {
			if p.Phase == "writing" {
				sawWrite = true
			}
			if p.Phase == "verifying" {
				sawVerify = true
			}
		},
	})
	if err != nil {
		t.Fatalf("FlashISO: %v", err)
	}
	if res.BytesWritten != int64(len(payload)) {
		t.Fatalf("BytesWritten = %d, want %d", res.BytesWritten, len(payload))
	}
	if res.SHA256 != expectedHash || !res.Verified {
		t.Fatalf("unexpected verification result: %+v (want hash %s)", res, expectedHash)
	}
	if !sawWrite || !sawVerify {
		t.Fatalf("expected both write and verify progress callbacks (sawWrite=%v, sawVerify=%v)", sawWrite, sawVerify)
	}

	written, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(written, payload) {
		t.Fatalf("flashed bytes do not match source ISO")
	}
}

func TestEncodeDecodeWiFiTrailer(t *testing.T) {
	t.Run("valid WPA config", func(t *testing.T) {
		cfg := WiFiConfig{SSID: "HomeNet-5G", Password: "s3cr3t!\"\\password"}
		trailer, err := EncodeWiFiTrailer(cfg)
		if err != nil {
			t.Fatalf("EncodeWiFiTrailer: %v", err)
		}
		if len(trailer) != WiFiTrailerSize {
			t.Fatalf("trailer len = %d, want %d", len(trailer), WiFiTrailerSize)
		}
		if !bytes.HasPrefix(trailer, []byte(WiFiTrailerMagic)) {
			t.Fatalf("trailer missing magic prefix")
		}
		if trailer[len(trailer)-1] != 0 {
			t.Fatalf("expected NUL padding at end of trailer")
		}

		decoded, err := DecodeWiFiTrailer(trailer)
		if err != nil {
			t.Fatalf("DecodeWiFiTrailer: %v", err)
		}
		if decoded.SSID != cfg.SSID || decoded.Password != cfg.Password {
			t.Fatalf("decoded = %+v, want %+v", decoded, cfg)
		}
	})

	t.Run("valid open network", func(t *testing.T) {
		cfg := WiFiConfig{SSID: "GuestWiFi", Password: ""}
		trailer, err := EncodeWiFiTrailer(cfg)
		if err != nil {
			t.Fatalf("EncodeWiFiTrailer: %v", err)
		}
		decoded, err := DecodeWiFiTrailer(trailer)
		if err != nil {
			t.Fatalf("DecodeWiFiTrailer: %v", err)
		}
		if decoded.SSID != "GuestWiFi" || decoded.Password != "" {
			t.Fatalf("decoded = %+v, want open GuestWiFi", decoded)
		}
	})

	t.Run("empty SSID rejected", func(t *testing.T) {
		if _, err := EncodeWiFiTrailer(WiFiConfig{SSID: "   ", Password: "abc"}); err == nil {
			t.Fatalf("expected error for empty/whitespace SSID")
		}
	})

	t.Run("corrupt checksum rejected", func(t *testing.T) {
		trailer, err := EncodeWiFiTrailer(WiFiConfig{SSID: "MyWiFi", Password: "pass"})
		if err != nil {
			t.Fatalf("EncodeWiFiTrailer: %v", err)
		}
		corrupted := append([]byte(nil), trailer...)
		idx := bytes.Index(corrupted, []byte(`"pass"`))
		if idx < 0 {
			t.Fatalf("could not locate password in encoded trailer")
		}
		corrupted[idx+1] = 'X' // mutate password without updating sha256
		if _, err := DecodeWiFiTrailer(corrupted); err == nil {
			t.Fatalf("expected checksum mismatch error")
		}
	})

	t.Run("missing magic rejected", func(t *testing.T) {
		if _, err := DecodeWiFiTrailer([]byte("NOT_A_TRAILER\n")); err == nil {
			t.Fatalf("expected error for missing magic header")
		}
	})

	t.Run("offset alignment", func(t *testing.T) {
		if got := WiFiTrailerOffset(1); got != WiFiTrailerAlign {
			t.Fatalf("WiFiTrailerOffset(1) = %d, want %d", got, WiFiTrailerAlign)
		}
		if got := WiFiTrailerOffset(WiFiTrailerAlign); got != WiFiTrailerAlign {
			t.Fatalf("WiFiTrailerOffset(1MiB) = %d, want %d", got, WiFiTrailerAlign)
		}
		if got := WiFiTrailerOffset(WiFiTrailerAlign + 1); got != 2*WiFiTrailerAlign {
			t.Fatalf("WiFiTrailerOffset(1MiB+1) = %d, want %d", got, 2*WiFiTrailerAlign)
		}
	})
}

func TestRenderNetplanWiFiYAML(t *testing.T) {
	wpa := RenderNetplanWiFiYAML("My Home: WiFi", `p@ss"word\123`)
	for _, want := range []string{
		"version: 2",
		`name: "wl*"`,
		"dhcp4: true",
		"optional: true",
		`"My Home: WiFi":`,
		`password: "p@ss\"word\\123"`,
	} {
		if !strings.Contains(wpa, want) {
			t.Fatalf("WPA netplan YAML missing %q:\n%s", want, wpa)
		}
	}

	open := RenderNetplanWiFiYAML("Cafe Free", "")
	if !strings.Contains(open, `"Cafe Free": {}`) {
		t.Fatalf("open netplan YAML missing empty AP mapping:\n%s", open)
	}
	if strings.Contains(open, "password:") {
		t.Fatalf("open netplan YAML should not contain password key:\n%s", open)
	}
}

func TestFlashISOWithWiFiTrailer(t *testing.T) {
	tmp := t.TempDir()
	isoPath := filepath.Join(tmp, "test.iso")
	targetPath := filepath.Join(tmp, "fake-usb-wifi.img")

	payload := bytes.Repeat([]byte("REALMKEEP-ISO-DATA-0123456789ABC"), 2048) // 64 KiB
	if err := os.WriteFile(isoPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	expectedHashBytes := sha256.Sum256(payload)
	expectedHash := hex.EncodeToString(expectedHashBytes[:])

	wifiCfg := &WiFiConfig{
		SSID:     "RealmkeepLab",
		Password: "super-secret-password",
	}

	res, err := FlashISO(context.Background(), FlashOptions{
		ISOPath:        isoPath,
		DevicePath:     targetPath,
		Verify:         true,
		WiFi:           wifiCfg,
		SkipDriveCheck: true,
	})
	if err != nil {
		t.Fatalf("FlashISO with WiFi: %v", err)
	}
	if res.BytesWritten != int64(len(payload)) {
		t.Fatalf("BytesWritten = %d, want %d", res.BytesWritten, len(payload))
	}
	if res.SHA256 != expectedHash || !res.Verified || !res.WiFiWritten {
		t.Fatalf("unexpected FlashResult: %+v", res)
	}

	data, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	wantOffset := WiFiTrailerOffset(int64(len(payload)))
	if int64(len(data)) != wantOffset+WiFiTrailerSize {
		t.Fatalf("flashed image size = %d, want %d", len(data), wantOffset+WiFiTrailerSize)
	}
	if !bytes.Equal(data[:len(payload)], payload) {
		t.Fatalf("ISO payload bytes mismatch")
	}

	decoded, err := DecodeWiFiTrailer(data[wantOffset:])
	if err != nil {
		t.Fatalf("DecodeWiFiTrailer at offset %d: %v", wantOffset, err)
	}
	if decoded.SSID != wifiCfg.SSID || decoded.Password != wifiCfg.Password {
		t.Fatalf("decoded trailer = %+v, want %+v", decoded, wifiCfg)
	}
}
