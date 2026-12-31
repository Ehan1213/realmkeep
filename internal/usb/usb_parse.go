package usb

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type lsblkOutput struct {
	BlockDevices []lsblkDevice `json:"blockdevices"`
}

type lsblkDevice struct {
	Name        string        `json:"name"`
	Path        string        `json:"path"`
	Size        flexUint64    `json:"size"`
	Model       string        `json:"model"`
	Vendor      string        `json:"vendor"`
	Tran        string        `json:"tran"`
	RM          flexBool      `json:"rm"`
	Hotplug     flexBool      `json:"hotplug"`
	Type        string        `json:"type"`
	MountPoint  string        `json:"mountpoint"`
	MountPoints []string      `json:"mountpoints"`
	Children    []lsblkDevice `json:"children"`
}

type flexUint64 uint64

func (f *flexUint64) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		s = strings.Trim(s, `"`)
	}
	if s == "" {
		*f = 0
		return nil
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return err
	}
	*f = flexUint64(v)
	return nil
}

type flexBool bool

func (f *flexBool) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(strings.Trim(string(data), `"`))
	switch strings.ToLower(s) {
	case "true", "1", "yes":
		*f = true
	default:
		*f = false
	}
	return nil
}

// ParseLSBLKJSON parses `lsblk -J -b -o NAME,PATH,SIZE,MODEL,VENDOR,TRAN,RM,HOTPLUG,TYPE,MOUNTPOINT`
// and returns only eligible removable USB whole-disk devices (excluding OS/system disks).
func ParseLSBLKJSON(data []byte) ([]Drive, error) {
	var parsed lsblkOutput
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("parse lsblk json: %w", err)
	}

	var drives []Drive
	for _, dev := range parsed.BlockDevices {
		if !strings.EqualFold(strings.TrimSpace(dev.Type), "disk") {
			continue
		}
		tran := strings.ToLower(strings.TrimSpace(dev.Tran))
		isUSB := tran == "usb"
		isRemovable := bool(dev.RM) || bool(dev.Hotplug)
		if !isUSB && !isRemovable {
			continue
		}
		if uint64(dev.Size) == 0 {
			continue
		}

		mounts := collectLSBLKMounts(dev)
		if hasCriticalMount(mounts) {
			continue
		}

		path := strings.TrimSpace(dev.Path)
		if path == "" && strings.TrimSpace(dev.Name) != "" {
			path = "/dev/" + strings.TrimSpace(dev.Name)
		}
		if path == "" {
			continue
		}

		drives = append(drives, Drive{
			DevicePath:    path,
			RawDevicePath: path,
			Name:          strings.TrimSpace(dev.Name),
			Model:         strings.TrimSpace(dev.Model),
			Vendor:        strings.TrimSpace(dev.Vendor),
			SizeBytes:     uint64(dev.Size),
			Transport:     tran,
			Removable:     isRemovable || isUSB,
			MountPoints:   mounts,
		})
	}
	return drives, nil
}

func collectLSBLKMounts(dev lsblkDevice) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(mp string) {
		mp = strings.TrimSpace(mp)
		if mp == "" {
			return
		}
		if _, ok := seen[mp]; ok {
			return
		}
		seen[mp] = struct{}{}
		out = append(out, mp)
	}

	var walk func(d lsblkDevice)
	walk = func(d lsblkDevice) {
		add(d.MountPoint)
		for _, mp := range d.MountPoints {
			add(mp)
		}
		for _, ch := range d.Children {
			walk(ch)
		}
	}
	walk(dev)
	return out
}

func hasCriticalMount(mounts []string) bool {
	for _, mp := range mounts {
		if isCriticalMountPoint(mp) {
			return true
		}
	}
	return false
}

// ParseMacOSDiskutilInfo parses `diskutil info /dev/diskN` output for an external physical USB disk.
func ParseMacOSDiskutilInfo(devicePath, infoText string) (*Drive, bool) {
	fields := make(map[string]string)
	for _, line := range strings.Split(infoText, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}

	if strings.EqualFold(fields["Virtual"], "Yes") {
		return nil, false
	}
	if strings.EqualFold(fields["Internal"], "Yes") {
		return nil, false
	}
	protocol := strings.ToLower(fields["Protocol"])
	removable := strings.Contains(strings.ToLower(fields["Removable Media"]), "removable")
	if protocol != "usb" && !removable {
		return nil, false
	}

	var sizeBytes uint64
	if rawSize := fields["Disk Size"]; rawSize != "" {
		// Example: "31.5 GB (31465865216 Bytes) (exactly 61456768 512-Byte-Units)"
		if idx := strings.Index(rawSize, "("); idx >= 0 {
			rest := rawSize[idx+1:]
			if sp := strings.Index(rest, " "); sp > 0 {
				if v, err := strconv.ParseUint(rest[:sp], 10, 64); err == nil {
					sizeBytes = v
				}
			}
		}
	}

	name := strings.TrimPrefix(strings.TrimSpace(devicePath), "/dev/")
	rawPath := "/dev/r" + name
	model := fields["Device / Media Name"]

	return &Drive{
		DevicePath:    "/dev/" + name,
		RawDevicePath: rawPath,
		Name:          name,
		Model:         model,
		SizeBytes:     sizeBytes,
		Transport:     protocol,
		Removable:     true,
	}, true
}

type windowsDiskEntry struct {
	Number       int    `json:"Number"`
	FriendlyName string `json:"FriendlyName"`
	Size         uint64 `json:"Size"`
	BusType      string `json:"BusType"`
	IsSystem     bool   `json:"IsSystem"`
	IsBoot       bool   `json:"IsBoot"`
}

// ParseWindowsDiskJSON parses JSON output from PowerShell Get-Disk (supports single object or array).
func ParseWindowsDiskJSON(data []byte) ([]Drive, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}

	var entries []windowsDiskEntry
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
			return nil, fmt.Errorf("parse windows disk list: %w", err)
		}
	} else {
		var single windowsDiskEntry
		if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
			return nil, fmt.Errorf("parse windows disk entry: %w", err)
		}
		entries = []windowsDiskEntry{single}
	}

	var drives []Drive
	for _, e := range entries {
		if e.IsSystem || e.IsBoot {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(e.BusType), "USB") {
			continue
		}
		if e.Size == 0 {
			continue
		}
		devPath := fmt.Sprintf(`\\.\PhysicalDrive%d`, e.Number)
		drives = append(drives, Drive{
			DevicePath:    devPath,
			RawDevicePath: devPath,
			Name:          fmt.Sprintf("PhysicalDrive%d", e.Number),
			Model:         strings.TrimSpace(e.FriendlyName),
			SizeBytes:     e.Size,
			Transport:     "usb",
			Removable:     true,
		})
	}
	return drives, nil
}
