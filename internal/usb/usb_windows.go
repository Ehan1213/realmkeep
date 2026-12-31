//go:build windows

package usb

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

func listRemovableDrives(ctx context.Context) ([]Drive, error) {
	psScript := `Get-Disk | Where-Object { $_.BusType -eq 'USB' -and -not $_.IsSystem -and -not $_.IsBoot } | Select-Object Number,FriendlyName,Size,BusType,IsSystem,IsBoot | ConvertTo-Json -Compress`
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", psScript)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("query USB disks via PowerShell: %w", err)
	}
	return ParseWindowsDiskJSON(out)
}

func prepareTargetDevice(ctx context.Context, drive Drive) error {
	numStr := strings.TrimPrefix(strings.ToLower(drive.Name), "physicaldrive")
	diskNum, err := strconv.Atoi(numStr)
	if err != nil {
		return fmt.Errorf("parse Windows disk number from %q: %w", drive.Name, err)
	}
	// Clear partitions and take disk offline so raw writes to \\.\PhysicalDriveN succeed without volume lock conflicts.
	psScript := fmt.Sprintf(
		`$d = Get-Disk -Number %d; if ($d.BusType -ne 'USB' -or $d.IsSystem -or $d.IsBoot) { throw 'Refusing to clear non-USB/system disk' }; Get-Partition -DiskNumber %d -ErrorAction SilentlyContinue | Remove-Partition -Confirm:$false -ErrorAction SilentlyContinue; Set-Disk -Number %d -IsOffline $true -ErrorAction SilentlyContinue`,
		diskNum, diskNum, diskNum,
	)
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", psScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("prepare Windows USB disk %d (run terminal as Administrator): %w (%s)", diskNum, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func finalizeTargetDevice(ctx context.Context, drive Drive) error {
	numStr := strings.TrimPrefix(strings.ToLower(drive.Name), "physicaldrive")
	diskNum, err := strconv.Atoi(numStr)
	if err != nil {
		return nil
	}
	psScript := fmt.Sprintf(`Set-Disk -Number %d -IsOffline $false -ErrorAction SilentlyContinue`, diskNum)
	_ = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", psScript).Run()
	return nil
}
