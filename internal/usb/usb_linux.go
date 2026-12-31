//go:build linux

package usb

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

func listRemovableDrives(ctx context.Context) ([]Drive, error) {
	lsblkPath, err := exec.LookPath("lsblk")
	if err != nil {
		return nil, fmt.Errorf("lsblk not found (required to detect USB drives on Linux)")
	}
	cmd := exec.CommandContext(ctx, lsblkPath,
		"-J", "-b",
		"-o", "NAME,PATH,SIZE,MODEL,VENDOR,TRAN,RM,HOTPLUG,TYPE,MOUNTPOINT",
	)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("run lsblk: %w", err)
	}
	return ParseLSBLKJSON(out)
}

func prepareTargetDevice(ctx context.Context, drive Drive) error {
	if len(drive.MountPoints) == 0 {
		return nil
	}
	umountPath, err := exec.LookPath("umount")
	if err != nil {
		return fmt.Errorf("umount not found; manually unmount %s first", strings.Join(drive.MountPoints, ", "))
	}
	for _, mp := range drive.MountPoints {
		if strings.TrimSpace(mp) == "" {
			continue
		}
		cmd := exec.CommandContext(ctx, umountPath, mp)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("unmount %s: %w (%s)", mp, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func finalizeTargetDevice(ctx context.Context, drive Drive) error {
	if p, err := exec.LookPath("udevadm"); err == nil {
		_ = exec.CommandContext(ctx, p, "settle").Run()
	}
	if p, err := exec.LookPath("blockdev"); err == nil {
		_ = exec.CommandContext(ctx, p, "--rereadpt", drive.DevicePath).Run()
	}
	return nil
}
