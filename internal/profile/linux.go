package profile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// LinuxProfiler implements core.Profiler by inspecting native Linux /proc, /etc/os-release,
// lsblk, statfs, and network interfaces. All system probes can be overridden for deterministic testing.
type LinuxProfiler struct {
	ReadFileFunc  func(path string) ([]byte, error)
	ExecFunc      func(ctx context.Context, name string, args ...string) ([]byte, error)
	StatfsFunc    func(path string) (totalBytes, freeBytes uint64, err error)
	NetIfacesFunc func() ([]core.NetworkInterface, error)
	HostnameFunc  func() (string, error)
}

// Compile-time check that LinuxProfiler satisfies core.Profiler.
var _ core.Profiler = (*LinuxProfiler)(nil)

// NewLinuxProfiler returns a LinuxProfiler wired to native OS inspection hooks.
func NewLinuxProfiler() *LinuxProfiler {
	return &LinuxProfiler{
		ReadFileFunc:  os.ReadFile,
		ExecFunc:      defaultExec,
		StatfsFunc:    defaultStatfs,
		NetIfacesFunc: defaultNetIfaces,
		HostnameFunc:  os.Hostname,
	}
}

// Profile collects hardware, OS, memory, block device, and network metrics from the Linux host.
func (p *LinuxProfiler) Profile(ctx context.Context) (*core.HostProfile, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: linux profiler is nil", core.ErrInvalidInput)
	}

	readFile := p.readFileFn()
	execFn := p.execFn()
	statfsFn := p.statfsFn()
	netIfacesFn := p.netIfacesFn()
	hostnameFn := p.hostnameFn()

	hostname, err := hostnameFn()
	if err != nil {
		return nil, fmt.Errorf("detect hostname: %w", err)
	}

	memRaw, err := readFile("/proc/meminfo")
	if err != nil {
		return nil, fmt.Errorf("read /proc/meminfo: %w", err)
	}
	memTotalMB, memAvailMB, swapTotalMB, err := parseMemInfo(memRaw)
	if err != nil {
		return nil, fmt.Errorf("parse /proc/meminfo: %w", err)
	}

	cpuRaw, err := readFile("/proc/cpuinfo")
	if err != nil {
		return nil, fmt.Errorf("read /proc/cpuinfo: %w", err)
	}
	cpuModel, cpuCores := parseCPUInfo(cpuRaw)

	osVersion := "Linux"
	if osRaw, err := readFile("/etc/os-release"); err == nil {
		if parsed := parseOSRelease(osRaw); parsed != "" {
			osVersion = parsed
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read /etc/os-release: %w", err)
	}

	var kernelVersion string
	if verRaw, err := readFile("/proc/version"); err == nil {
		kernelVersion = parseProcVersion(verRaw)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read /proc/version: %w", err)
	}

	lsblkRaw, err := execFn(ctx, "lsblk", "-J", "-b", "-o", "NAME,PATH,MODEL,SIZE,ROTA,TRAN,MOUNTPOINT,FSTYPE")
	if err != nil {
		return nil, fmt.Errorf("run lsblk: %w", err)
	}
	devices, err := ParseLSBLKJSON(lsblkRaw)
	if err != nil {
		return nil, fmt.Errorf("parse lsblk output: %w", err)
	}

	for i := range devices {
		mp := devices[i].MountPoint
		if mp == "" || !strings.HasPrefix(mp, "/") {
			continue
		}
		totalBytes, freeBytes, err := statfsFn(mp)
		if err != nil {
			continue
		}
		devices[i].FreeBytes = int64(freeBytes)
		if devices[i].SizeBytes == 0 && totalBytes > 0 {
			devices[i].SizeBytes = int64(totalBytes)
		}
	}

	ifaces, err := netIfacesFn()
	if err != nil {
		return nil, fmt.Errorf("inspect network interfaces: %w", err)
	}

	return &core.HostProfile{
		Hostname:      hostname,
		OSVersion:     osVersion,
		KernelVersion: kernelVersion,
		CPUModel:      cpuModel,
		CPUCores:      cpuCores,
		RAMTotalMB:    memTotalMB,
		RAMAvailMB:    memAvailMB,
		SwapTotalMB:   swapTotalMB,
		BlockDevices:  devices,
		Interfaces:    ifaces,
		CollectedAt:   time.Now().UTC(),
	}, nil
}

func (p *LinuxProfiler) readFileFn() func(string) ([]byte, error) {
	if p.ReadFileFunc != nil {
		return p.ReadFileFunc
	}
	return os.ReadFile
}

func (p *LinuxProfiler) execFn() func(context.Context, string, ...string) ([]byte, error) {
	if p.ExecFunc != nil {
		return p.ExecFunc
	}
	return defaultExec
}

func (p *LinuxProfiler) statfsFn() func(string) (uint64, uint64, error) {
	if p.StatfsFunc != nil {
		return p.StatfsFunc
	}
	return defaultStatfs
}

func (p *LinuxProfiler) netIfacesFn() func() ([]core.NetworkInterface, error) {
	if p.NetIfacesFunc != nil {
		return p.NetIfacesFunc
	}
	return defaultNetIfaces
}

func (p *LinuxProfiler) hostnameFn() func() (string, error) {
	if p.HostnameFunc != nil {
		return p.HostnameFunc
	}
	return os.Hostname
}

func defaultExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return out, nil
}

func defaultStatfs(path string) (totalBytes, freeBytes uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	if st.Bsize <= 0 {
		return 0, 0, fmt.Errorf("invalid statfs block size %d for %q", st.Bsize, path)
	}
	bsize := uint64(st.Bsize)
	return st.Blocks * bsize, st.Bavail * bsize, nil
}

func defaultNetIfaces() ([]core.NetworkInterface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]core.NetworkInterface, 0, len(ifaces))
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		addrStrs := make([]string, 0, len(addrs))
		for _, a := range addrs {
			addrStrs = append(addrStrs, a.String())
		}
		out = append(out, core.NetworkInterface{
			Name:      iface.Name,
			MAC:       iface.HardwareAddr.String(),
			Addresses: addrStrs,
			IsUp:      iface.Flags&net.FlagUp != 0,
		})
	}
	return out, nil
}

type lsblkOutput struct {
	BlockDevices []lsblkDevice `json:"blockdevices"`
}

type lsblkDevice struct {
	Name        string          `json:"name"`
	Path        string          `json:"path"`
	Model       string          `json:"model"`
	Size        json.RawMessage `json:"size"`
	Rota        json.RawMessage `json:"rota"`
	Tran        string          `json:"tran"`
	MountPoint  string          `json:"mountpoint"`
	MountPoints []string        `json:"mountpoints"`
	FSType      string          `json:"fstype"`
	Children    []lsblkDevice   `json:"children"`
}

// ParseLSBLKJSON decodes the JSON output of `lsblk -J -b` into a flattened slice of BlockDevices,
// handling nested children and polymorphic `rota` (bool or 0/1) and `size` (int64 or string) fields.
func ParseLSBLKJSON(raw []byte) ([]core.BlockDevice, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, fmt.Errorf("%w: empty lsblk JSON", core.ErrInvalidInput)
	}
	var out lsblkOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode lsblk JSON: %w", err)
	}

	var devices []core.BlockDevice
	for _, dev := range out.BlockDevices {
		flattened, err := flattenLSBLKDevice(dev, nil)
		if err != nil {
			return nil, err
		}
		devices = append(devices, flattened...)
	}
	return devices, nil
}

func flattenLSBLKDevice(dev lsblkDevice, parent *core.BlockDevice) ([]core.BlockDevice, error) {
	sizeBytes, err := parseLSBLKSize(dev.Size)
	if err != nil {
		return nil, fmt.Errorf("parse size for %q: %w", dev.Name, err)
	}

	rota, rotaPresent, err := parseLSBLKRota(dev.Rota)
	if err != nil {
		return nil, fmt.Errorf("parse rota for %q: %w", dev.Name, err)
	}
	if !rotaPresent && parent != nil {
		rota = parent.Rotational
	}

	model := strings.TrimSpace(dev.Model)
	if model == "" && parent != nil {
		model = parent.Model
	}

	tran := strings.TrimSpace(dev.Tran)
	if tran == "" && parent != nil {
		tran = parent.Transport
	}

	devPath := strings.TrimSpace(dev.Path)
	if devPath == "" && strings.TrimSpace(dev.Name) != "" {
		devPath = "/dev/" + strings.TrimSpace(dev.Name)
	}

	mountPoint := normalizeMountPoint(dev.MountPoint)
	if mountPoint == "" {
		for _, mp := range dev.MountPoints {
			if norm := normalizeMountPoint(mp); norm != "" {
				mountPoint = norm
				break
			}
		}
	}

	cur := core.BlockDevice{
		Name:       strings.TrimSpace(dev.Name),
		Path:       devPath,
		Model:      model,
		SizeBytes:  sizeBytes,
		Rotational: rota,
		Transport:  tran,
		MountPoint: mountPoint,
		FSType:     strings.TrimSpace(dev.FSType),
	}

	result := []core.BlockDevice{cur}
	for _, child := range dev.Children {
		childDevs, err := flattenLSBLKDevice(child, &cur)
		if err != nil {
			return nil, err
		}
		result = append(result, childDevs...)
	}
	return result, nil
}

func normalizeMountPoint(mp string) string {
	mp = strings.TrimSpace(mp)
	if mp == "" || mp == "[SWAP]" {
		return ""
	}
	return mp
}

func parseLSBLKSize(raw json.RawMessage) (int64, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, nil
	}
	if strings.HasPrefix(s, "\"") {
		unquoted, err := strconv.Unquote(s)
		if err != nil {
			return 0, err
		}
		s = strings.TrimSpace(unquoted)
		if s == "" {
			return 0, nil
		}
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		return v, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	return int64(f), nil
}

func parseLSBLKRota(raw json.RawMessage) (val bool, present bool, err error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return false, false, nil
	}
	if strings.HasPrefix(s, "\"") {
		unquoted, err := strconv.Unquote(s)
		if err != nil {
			return false, true, err
		}
		s = strings.TrimSpace(unquoted)
		if s == "" {
			return false, false, nil
		}
	}
	switch strings.ToLower(s) {
	case "true", "1", "yes":
		return true, true, nil
	case "false", "0", "no":
		return false, true, nil
	default:
		return false, true, fmt.Errorf("unexpected rota value %q", s)
	}
}

func parseMemInfo(raw []byte) (totalMB, availMB, swapMB int64, err error) {
	var memTotalKB, memAvailKB, memFreeKB, swapTotalKB int64
	var hasTotal, hasAvail, hasFree bool

	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		fields := strings.Fields(parts[1])
		if len(fields) == 0 {
			continue
		}
		val, convErr := strconv.ParseInt(fields[0], 10, 64)
		if convErr != nil {
			continue
		}
		switch key {
		case "MemTotal":
			memTotalKB = val
			hasTotal = true
		case "MemAvailable":
			memAvailKB = val
			hasAvail = true
		case "MemFree":
			memFreeKB = val
			hasFree = true
		case "SwapTotal":
			swapTotalKB = val
		}
	}

	if !hasTotal {
		return 0, 0, 0, fmt.Errorf("MemTotal not found in /proc/meminfo")
	}
	if !hasAvail && hasFree {
		memAvailKB = memFreeKB
	}

	return memTotalKB / 1024, memAvailKB / 1024, swapTotalKB / 1024, nil
}

func parseCPUInfo(raw []byte) (model string, cores int) {
	var hardwareModel, boardModel string
	for _, line := range strings.Split(string(raw), "\n") {
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		switch key {
		case "processor":
			cores++
		case "model name":
			if model == "" && val != "" {
				model = val
			}
		case "Model":
			if boardModel == "" && val != "" {
				boardModel = val
			}
		case "Hardware":
			if hardwareModel == "" && val != "" {
				hardwareModel = val
			}
		}
	}

	if model == "" {
		if boardModel != "" {
			model = boardModel
		} else if hardwareModel != "" {
			model = hardwareModel
		} else {
			model = "unknown"
		}
	}
	if cores <= 0 {
		cores = runtime.NumCPU()
	}
	return model, cores
}

func parseOSRelease(raw []byte) string {
	vals := make(map[string]string)
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		vals[key] = val
	}
	if pretty := vals["PRETTY_NAME"]; pretty != "" {
		return pretty
	}
	if name := vals["NAME"]; name != "" {
		if ver := vals["VERSION"]; ver != "" {
			return name + " " + ver
		}
		if verID := vals["VERSION_ID"]; verID != "" {
			return name + " " + verID
		}
		return name
	}
	return ""
}

func parseProcVersion(raw []byte) string {
	fields := strings.Fields(string(raw))
	if len(fields) >= 3 && fields[0] == "Linux" && fields[1] == "version" {
		return fields[2]
	}
	return strings.TrimSpace(string(raw))
}
