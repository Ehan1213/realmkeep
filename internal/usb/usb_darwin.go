//go:build darwin

package usb

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

func listRemovableDrives(ctx context.Context) ([]Drive, error) {
	diskutilPath, err := exec.LookPath("diskutil")
	if err != nil {
		return nil, fmt.Errorf("diskutil not found")
	}
	out, err := exec.CommandContext(ctx, diskutilPath, "list", "external", "physical").Output()
	if err != nil {
		return nil, fmt.Errorf("run diskutil list: %w", err)
	}

	var diskPaths []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "/dev/disk") {
			fields := strings.Fields(line)
			if len(fields) > 0 {
				diskPaths = append(diskPaths, fields[0])
			}
		}
	}

	var drives []Drive
	for _, dp := range diskPaths {
		infoOut, err := exec.CommandContext(ctx, diskutilPath, "info", dp).Output()
		if err != nil {
			continue
		}
		if d, ok := ParseMacOSDiskutilInfo(dp, string(infoOut)); ok {
			drives = append(drives, *d)
		}
	}
	return drives, nil
}

func prepareTargetDevice(ctx context.Context, drive Drive) error {
	diskutilPath, err := exec.LookPath("diskutil")
	if err != nil {
		return fmt.Errorf("diskutil not found")
	}
	out, err := exec.CommandContext(ctx, diskutilPath, "unmountDisk", drive.DevicePath).CombinedOutput()
	if err != nil {
		return fmt.Errorf("diskutil unmountDisk %s: %w (%s)", drive.DevicePath, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func finalizeTargetDevice(ctx context.Context, drive Drive) error {
	if diskutilPath, err := exec.LookPath("diskutil"); err == nil {
		_ = exec.CommandContext(ctx, diskutilPath, "eject", drive.DevicePath).Run()
	}
	return nil
}
