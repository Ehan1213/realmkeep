package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Ehan1213/realmkeep/internal/core"
)

// Status indicates the outcome of a single diagnostic check.
type Status = core.DoctorStatus

const (
	StatusPass = core.DoctorPass
	StatusWarn = core.DoctorWarn
	StatusFail = core.DoctorFail
	StatusSkip = core.DoctorSkip
)

// CheckResult represents the outcome of one doctor check (CGNAT, port reachability, UFW/DOCKER-USER, disk/SMART).
type CheckResult = core.DoctorCheckResult

// Report aggregates all checks from a `realmkeep doctor` run.
type Report = core.DoctorReport

// Runner executes host networking, firewall, disk, and SMART health checks.
type Runner struct {
	Firewall         core.Firewall
	Store            core.Store
	CmdFunc          CmdFunc
	PublicIPFunc     func(ctx context.Context) (string, error)
	LocalIPsFunc     func() ([]string, error)
	PortProbeFunc    func(ctx context.Context, host string, port int, proto string) (bool, error)
	DiskSpaceFunc    func(path string) (totalBytes, freeBytes uint64, err error)
	BlockDevicesFunc func(ctx context.Context) ([]core.BlockDevice, error)
}

// Compile-time check that *Runner implements core.DoctorRunner.
var _ core.DoctorRunner = (*Runner)(nil)

var (
	_, cgnatCIDR, _ = net.ParseCIDR("100.64.0.0/10")
	rfc1918CIDRs    = func() []*net.IPNet {
		var nets []*net.IPNet
		for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
			_, n, _ := net.ParseCIDR(cidr)
			nets = append(nets, n)
		}
		return nets
	}()
)

// Run executes all diagnostic checks for hostID and returns a structured Report.
func (r *Runner) Run(ctx context.Context, hostID string) (*Report, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var host *core.Host
	if r.Store != nil && hostID != "" {
		h, err := r.Store.GetHost(ctx, hostID)
		if err == nil {
			host = h
		} else if !errors.Is(err, core.ErrNotFound) {
			return nil, fmt.Errorf("load host %q: %w", hostID, err)
		}
	}

	cgnatRes, publicIP := r.checkCGNAT(ctx)
	portsRes := r.checkPorts(ctx, hostID, publicIP)
	fwRes := r.checkFirewall(ctx)
	diskRes := r.checkDisk(host)
	smartRes := r.checkSMART(ctx, host)

	return &Report{
		HostID: hostID,
		Checks: []CheckResult{
			cgnatRes,
			portsRes,
			fwRes,
			diskRes,
			smartRes,
		},
		GeneratedAt: time.Now().UTC(),
	}, nil
}

func (r *Runner) checkCGNAT(ctx context.Context) (CheckResult, string) {
	res := CheckResult{
		ID:   "cgnat",
		Name: "CGNAT & Public IP",
	}

	localIPFn := r.LocalIPsFunc
	if localIPFn == nil {
		localIPFn = defaultLocalIPs
	}

	rawLocalIPs, localErr := localIPFn()
	var cgnatLocalIPs []string
	var publicLocalIPs []net.IP

	for _, raw := range rawLocalIPs {
		ip := parseIPOrCIDR(raw)
		if ip == nil {
			continue
		}
		if isCGNAT(ip) {
			cgnatLocalIPs = append(cgnatLocalIPs, ip.String())
			continue
		}
		if v4 := ip.To4(); v4 != nil && !v4.IsLoopback() && !v4.IsLinkLocalUnicast() && !isRFC1918(v4) && !v4.IsMulticast() {
			publicLocalIPs = append(publicLocalIPs, v4)
		}
	}

	var detectedPublicIP string
	var parsedPublicIP net.IP
	var pubErr error
	if r.PublicIPFunc != nil {
		detectedPublicIP, pubErr = r.PublicIPFunc(ctx)
		detectedPublicIP = strings.TrimSpace(detectedPublicIP)
		if pubErr == nil && detectedPublicIP != "" {
			parsedPublicIP = parseIPOrCIDR(detectedPublicIP)
		}
	}

	if len(cgnatLocalIPs) > 0 {
		res.Status = StatusWarn
		res.Summary = fmt.Sprintf("RFC6598 CGNAT address detected on host NIC (%s)", strings.Join(cgnatLocalIPs, ", "))
		res.Suggestion = "Direct router port-forwarding will likely fail behind CGNAT; enable Tailscale or request a dedicated public IPv4 from your ISP."
		return res, detectedPublicIP
	}

	if r.PublicIPFunc != nil {
		if pubErr != nil {
			res.Status = StatusWarn
			res.Summary = fmt.Sprintf("Unable to verify external public IP: %v", pubErr)
			res.Suggestion = "Check outbound internet connectivity or DNS resolution before verifying external port reachability."
			return res, ""
		}
		if parsedPublicIP == nil {
			res.Status = StatusWarn
			res.Summary = fmt.Sprintf("Public IP lookup returned invalid address %q", detectedPublicIP)
			res.Suggestion = "Verify the public IP lookup endpoint returns a valid IPv4/IPv6 address."
			return res, ""
		}
		if isCGNAT(parsedPublicIP) {
			res.Status = StatusWarn
			res.Summary = fmt.Sprintf("Upstream WAN IP (%s) is in RFC6598 CGNAT range 100.64.0.0/10", parsedPublicIP.String())
			res.Suggestion = "Your ISP appears to use CGNAT; use Tailscale for friend access or request a public IPv4 address."
			return res, parsedPublicIP.String()
		}
		if isRFC1918(parsedPublicIP) {
			res.Status = StatusWarn
			res.Summary = fmt.Sprintf("Double-NAT detected: upstream WAN IP (%s) is private RFC1918", parsedPublicIP.String())
			res.Suggestion = "Put your ISP modem/router in bridge mode or configure DMZ/port-forwarding on both routers."
			return res, parsedPublicIP.String()
		}
		if len(publicLocalIPs) > 0 && !containsIP(publicLocalIPs, parsedPublicIP) {
			res.Status = StatusWarn
			res.Summary = fmt.Sprintf("Public IP mismatch: host NIC has %s but external IP is %s", formatIPs(publicLocalIPs), parsedPublicIP.String())
			res.Suggestion = "Verify NAT, multi-WAN routing, or VPN egress configuration on this host."
			return res, parsedPublicIP.String()
		}
		if localErr != nil {
			res.Status = StatusWarn
			res.Summary = fmt.Sprintf("External public IP is %s, but local NIC inspection failed: %v", parsedPublicIP.String(), localErr)
			return res, parsedPublicIP.String()
		}
		res.Status = StatusPass
		res.Summary = fmt.Sprintf("No CGNAT detected; external public IP is %s", parsedPublicIP.String())
		return res, parsedPublicIP.String()
	}

	if localErr != nil {
		res.Status = StatusWarn
		res.Summary = fmt.Sprintf("Could not inspect local network interfaces: %v", localErr)
		res.Suggestion = "Ensure network interface enumeration permissions are available."
		return res, ""
	}

	res.Status = StatusPass
	res.Summary = "No RFC6598 CGNAT address detected on local network interfaces (external public IP probe not configured)"
	return res, ""
}

func (r *Runner) checkPorts(ctx context.Context, hostID, publicIP string) CheckResult {
	res := CheckResult{
		ID:   "ports",
		Name: "Port Reachability",
	}

	if r.Store == nil {
		res.Status = StatusSkip
		res.Summary = "Store not configured; skipping allocated port reachability check"
		return res
	}

	allocs, err := r.Store.ListPorts(ctx, hostID)
	if err != nil {
		res.Status = StatusFail
		res.Summary = fmt.Sprintf("Failed to list allocated ports: %v", err)
		return res
	}

	var publicAllocs []core.PortAllocation
	for _, a := range allocs {
		if a.BindAddr == "127.0.0.1" || a.BindAddr == "::1" {
			continue
		}
		publicAllocs = append(publicAllocs, a)
	}

	if len(publicAllocs) == 0 {
		res.Status = StatusSkip
		res.Summary = "No public ports allocated for this host"
		return res
	}
	if r.PortProbeFunc == nil {
		res.Status = StatusSkip
		res.Summary = fmt.Sprintf("Port reachability probe not configured (%d public ports allocated)", len(publicAllocs))
		return res
	}

	var failed []string
	var probeErrors []string
	for _, a := range publicAllocs {
		targetHost := publicIP
		if targetHost == "" {
			if a.BindAddr != "" {
				targetHost = a.BindAddr
			} else {
				targetHost = "127.0.0.1"
			}
		}
		ok, err := r.PortProbeFunc(ctx, targetHost, a.HostPort, a.Protocol)
		portLabel := fmt.Sprintf("%d/%s", a.HostPort, strings.ToLower(a.Protocol))
		if err != nil {
			probeErrors = append(probeErrors, fmt.Sprintf("%s (%v)", portLabel, err))
		} else if !ok {
			failed = append(failed, portLabel)
		}
	}

	if len(failed) > 0 || len(probeErrors) > 0 {
		res.Status = StatusFail
		var parts []string
		if len(failed) > 0 {
			parts = append(parts, fmt.Sprintf("unreachable: %s", strings.Join(failed, ", ")))
		}
		if len(probeErrors) > 0 {
			parts = append(parts, fmt.Sprintf("probe error: %s", strings.Join(probeErrors, ", ")))
		}
		res.Summary = fmt.Sprintf("Public port reachability check failed (%s)", strings.Join(parts, "; "))
		res.Suggestion = "Verify router port-forwarding rules, UFW allow rules, and that the game server is listening."
		return res
	}

	res.Status = StatusPass
	res.Summary = fmt.Sprintf("All %d public allocated port(s) are reachable", len(publicAllocs))
	return res
}

func (r *Runner) checkFirewall(ctx context.Context) CheckResult {
	res := CheckResult{
		ID:   "firewall",
		Name: "UFW & DOCKER-USER Isolation",
	}

	fw := r.Firewall
	if fw == nil {
		res.Status = StatusSkip
		res.Summary = "Firewall checker not configured"
		return res
	}

	fwCheck, err := fw.VerifyDockerUserChain(ctx)
	if err != nil {
		res.Status = StatusFail
		res.Summary = fmt.Sprintf("Firewall verification failed: %v", err)
		res.Suggestion = "Verify UFW is enabled and iptables DOCKER-USER isolation rules are installed."
		return res
	}
	if fwCheck == nil {
		res.Status = StatusFail
		res.Summary = "Firewall verification returned empty result"
		return res
	}

	if !fwCheck.UFWActive || !fwCheck.DockerUserExists || len(fwCheck.Issues) > 0 {
		res.Status = StatusFail
		if len(fwCheck.Issues) > 0 {
			res.Summary = strings.Join(fwCheck.Issues, "; ")
		} else {
			res.Summary = fmt.Sprintf("Firewall isolation incomplete (ufw_active=%t, docker_user_exists=%t)", fwCheck.UFWActive, fwCheck.DockerUserExists)
		}
		res.Suggestion = "Enable UFW and run provisioning to configure iptables DOCKER-USER container isolation rules."
		return res
	}

	res.Status = StatusPass
	res.Summary = "UFW is active and DOCKER-USER chain isolation rules are present"
	return res
}

func (r *Runner) checkDisk(host *core.Host) CheckResult {
	res := CheckResult{
		ID:   "disk",
		Name: "Storage Disk Headroom",
	}

	var paths []string
	seen := make(map[string]struct{})
	if host != nil {
		for _, p := range []string{host.DataPath, host.BackupPath} {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			clean := filepath.Clean(p)
			if _, ok := seen[clean]; ok {
				continue
			}
			seen[clean] = struct{}{}
			paths = append(paths, clean)
		}
	}

	if len(paths) == 0 {
		res.Status = StatusSkip
		res.Summary = "No host data or backup paths configured"
		return res
	}

	diskFn := r.DiskSpaceFunc
	if diskFn == nil {
		diskFn = defaultDiskSpace
	}

	worst := StatusPass
	var details []string
	for _, p := range paths {
		total, free, err := diskFn(p)
		if err != nil {
			worst = StatusFail
			details = append(details, fmt.Sprintf("%s (error: %v)", p, err))
			continue
		}
		if total == 0 {
			if worst != StatusFail {
				worst = StatusWarn
			}
			details = append(details, fmt.Sprintf("%s (0 total bytes)", p))
			continue
		}

		freePct := (float64(free) / float64(total)) * 100.0
		usedPct := 100.0 - freePct
		details = append(details, fmt.Sprintf("%s: %.1f%% used (%.1f%% free)", p, usedPct, freePct))

		if usedPct >= 95.0 || freePct < 5.0 {
			worst = StatusFail
		} else if (usedPct >= 85.0 || freePct < 15.0) && worst != StatusFail {
			worst = StatusWarn
		}
	}

	res.Status = worst
	res.Summary = strings.Join(details, "; ")
	switch worst {
	case StatusFail:
		res.Suggestion = "Critical disk space (< 5% free). Prune old backups or expand storage immediately to prevent world corruption."
	case StatusWarn:
		res.Suggestion = "Disk usage is >= 85% (< 15% free). Consider pruning old backups or freeing storage space."
	}
	return res
}

func (r *Runner) checkSMART(ctx context.Context, host *core.Host) CheckResult {
	res := CheckResult{
		ID:   "smart",
		Name: "SMART Disk Health",
	}

	devices, err := r.resolveBlockDevices(ctx, host)
	if err != nil {
		res.Status = StatusSkip
		res.Summary = fmt.Sprintf("Unable to enumerate block devices for SMART check: %v", err)
		return res
	}
	if len(devices) == 0 {
		res.Status = StatusSkip
		res.Summary = "No block devices available to inspect"
		return res
	}

	var physicalPaths []string
	seen := make(map[string]struct{})
	for _, dev := range devices {
		if isVirtualDevice(dev) {
			continue
		}
		devPath := strings.TrimSpace(dev.Path)
		if devPath == "" && dev.Name != "" {
			devPath = "/dev/" + strings.TrimPrefix(dev.Name, "/dev/")
		}
		if devPath == "" {
			continue
		}
		if _, ok := seen[devPath]; ok {
			continue
		}
		seen[devPath] = struct{}{}
		physicalPaths = append(physicalPaths, devPath)
	}

	if len(physicalPaths) == 0 {
		res.Status = StatusSkip
		res.Summary = "Only virtual block devices detected; SMART health check skipped"
		return res
	}

	cmdFn := r.CmdFunc
	if cmdFn == nil {
		cmdFn = defaultCmdFunc
	}

	var passedDevs []string
	var failedDevs []string
	var skippedDevs []string

	for _, devPath := range physicalPaths {
		stdout, stderr, exitCode, cmdErr := cmdFn(ctx, "smartctl", "-H", "-j", devPath)
		if isMissingBinary(cmdErr, exitCode, stderr) {
			res.Status = StatusSkip
			res.Summary = "smartctl is not installed; skipping SMART health check"
			return res
		}

		passed, hasStatus, parseErr := parseSmartctlHealth(stdout)
		if hasStatus {
			if !passed {
				failedDevs = append(failedDevs, devPath)
			} else {
				passedDevs = append(passedDevs, devPath)
			}
			continue
		}

		if parseErr != nil && len(bytesTrimSpace(stdout)) == 0 && cmdErr != nil {
			skippedDevs = append(skippedDevs, fmt.Sprintf("%s (%v)", devPath, cmdErr))
			continue
		}
		skippedDevs = append(skippedDevs, devPath)
	}

	if len(failedDevs) > 0 {
		res.Status = StatusFail
		res.Summary = fmt.Sprintf("SMART health check FAILED on: %s", strings.Join(failedDevs, ", "))
		res.Suggestion = "Back up all worlds immediately and replace failing storage hardware."
		return res
	}
	if len(passedDevs) > 0 {
		res.Status = StatusPass
		res.Summary = fmt.Sprintf("SMART health PASSED on %d device(s): %s", len(passedDevs), strings.Join(passedDevs, ", "))
		return res
	}

	res.Status = StatusSkip
	res.Summary = fmt.Sprintf("SMART status unavailable for device(s): %s", strings.Join(skippedDevs, ", "))
	return res
}

func (r *Runner) resolveBlockDevices(ctx context.Context, host *core.Host) ([]core.BlockDevice, error) {
	if r.BlockDevicesFunc != nil {
		return r.BlockDevicesFunc(ctx)
	}
	if host != nil && strings.TrimSpace(host.ProfileJSON) != "" {
		var p core.HostProfile
		if err := json.Unmarshal([]byte(host.ProfileJSON), &p); err != nil {
			return nil, fmt.Errorf("decode host profile_json: %w", err)
		}
		return p.BlockDevices, nil
	}
	return nil, nil
}

type smartctlJSON struct {
	SmartStatus *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
}

func parseSmartctlHealth(stdout []byte) (passed bool, hasStatus bool, err error) {
	trimmed := bytesTrimSpace(stdout)
	if len(trimmed) == 0 {
		return false, false, errors.New("empty smartctl output")
	}
	var parsed smartctlJSON
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return false, false, err
	}
	if parsed.SmartStatus == nil {
		return false, false, nil
	}
	return parsed.SmartStatus.Passed, true, nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func isMissingBinary(err error, exitCode int, stderr []byte) bool {
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	if exitCode == 127 {
		return true
	}
	lowerErr := ""
	if err != nil {
		lowerErr = strings.ToLower(err.Error())
	}
	lowerStderr := strings.ToLower(string(stderr))
	return strings.Contains(lowerErr, "executable file not found") ||
		strings.Contains(lowerStderr, "not found") ||
		strings.Contains(lowerStderr, "no such file or directory")
}

func isVirtualDevice(dev core.BlockDevice) bool {
	tr := strings.ToLower(strings.TrimSpace(dev.Transport))
	name := strings.ToLower(strings.TrimSpace(dev.Name))
	path := strings.ToLower(strings.TrimSpace(dev.Path))
	model := strings.ToLower(strings.TrimSpace(dev.Model))

	if tr == "virtio" {
		return true
	}
	for _, prefix := range []string{"vd", "loop", "zram", "dm-", "ram", "sr"} {
		if strings.HasPrefix(name, prefix) || strings.HasPrefix(filepath.Base(path), prefix) {
			return true
		}
	}
	return strings.Contains(model, "virtual") || strings.Contains(model, "qemu")
}

func defaultLocalIPs() ([]string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		// Tailscale and WireGuard virtual tunnels intentionally use 100.64.0.0/10.
		lowerName := strings.ToLower(iface.Name)
		if strings.HasPrefix(lowerName, "tailscale") || strings.HasPrefix(lowerName, "docker") || strings.HasPrefix(lowerName, "br-") || strings.HasPrefix(lowerName, "veth") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			out = append(out, a.String())
		}
	}
	return out, nil
}

func defaultDiskSpace(path string) (uint64, uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Blocks * bsize, st.Bavail * bsize, nil
}

func parseIPOrCIDR(raw string) net.IP {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if strings.Contains(s, "/") {
		ip, _, err := net.ParseCIDR(s)
		if err == nil {
			return ip
		}
	}
	return net.ParseIP(s)
}

func isCGNAT(ip net.IP) bool {
	if ip == nil || cgnatCIDR == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	return cgnatCIDR.Contains(v4)
}

func isRFC1918(ip net.IP) bool {
	if ip == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	for _, n := range rfc1918CIDRs {
		if n.Contains(v4) {
			return true
		}
	}
	return false
}

func containsIP(list []net.IP, target net.IP) bool {
	for _, ip := range list {
		if ip.Equal(target) {
			return true
		}
	}
	return false
}

func formatIPs(ips []net.IP) string {
	parts := make([]string, 0, len(ips))
	for _, ip := range ips {
		parts = append(parts, ip.String())
	}
	return strings.Join(parts, ", ")
}
