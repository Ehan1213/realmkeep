package diagnose

import (
	"fmt"
	"strings"

	"github.com/Ehan1213/realmkeep/internal/core"
)

const maxLogTailLines = 25

var _ core.CrashTranslator = (*Translator)(nil)

// Translator deterministically translates container exit codes and log lines
// into plain-English CrashDiagnosis suggestions.
type Translator struct{}

// NewTranslator returns a default crash-log translator.
func NewTranslator() *Translator {
	return &Translator{}
}

// Diagnose inspects an exit code, OOM flag, and log tail to produce a
// deterministic plain-English crash diagnosis.
func (t *Translator) Diagnose(gameID string, exitCode int, oomKilled bool, logTail []string) *core.CrashDiagnosis {
	joined := strings.ToLower(strings.Join(logTail, "\n"))
	tail := trimLogTail(logTail, maxLogTailLines)

	// 1. OOM_KILLED
	if oomKilled || exitCode == 137 || containsAny(joined,
		"out of memory",
		"killed process",
		"outofmemoryerror",
	) {
		title := "Server ran out of memory"
		if exitCode == 137 {
			title = "Server ran out of memory (exit 137)"
		}
		return &core.CrashDiagnosis{
			Code:       "OOM_KILLED",
			Title:      title,
			Summary:    "The Linux kernel or game runtime terminated the server because it exceeded its memory limit or host RAM was exhausted.",
			Suggestion: "Increase the instance RAM limit, stop another idle server, or verify host swap/RAM headroom.",
			ExitCode:   exitCode,
			LogTail:    tail,
		}
	}

	// 2. MISSING_OWNER_ID
	if containsAny(joined, "owner_id", "rsdw_owner_id") {
		summary := "The server failed to start because the required OWNER_ID setting is missing or empty."
		suggestion := "Set a valid OWNER_ID in the instance configuration and restart the server."
		if strings.EqualFold(strings.TrimSpace(gameID), "dragonwilds") {
			summary = "The RuneScape: Dragonwilds server failed to start because the required OWNER_ID (RSDW_OWNER_ID) setting is missing."
			suggestion = "Enter your Epic Online Services (EOS) Player ID in the OWNER_ID (RSDW_OWNER_ID) configuration field and restart the server."
		}
		return &core.CrashDiagnosis{
			Code:       "MISSING_OWNER_ID",
			Title:      "Missing required OWNER_ID configuration",
			Summary:    summary,
			Suggestion: suggestion,
			ExitCode:   exitCode,
			LogTail:    tail,
		}
	}

	// 3. EULA_NOT_ACCEPTED
	if containsAny(joined, "eula", "eula.txt") {
		return &core.CrashDiagnosis{
			Code:       "EULA_NOT_ACCEPTED",
			Title:      "Minecraft EULA has not been accepted",
			Summary:    "The server refused to start because the Minecraft End User License Agreement (EULA) is not accepted.",
			Suggestion: "Set EULA=TRUE in the instance configuration (or accept eula.txt) and restart the server.",
			ExitCode:   exitCode,
			LogTail:    tail,
		}
	}

	// 4. JAVA_VERSION_MISMATCH
	if containsAny(joined,
		"unsupportedclassversionerror",
		"class file version",
		"requires java",
	) {
		return &core.CrashDiagnosis{
			Code:       "JAVA_VERSION_MISMATCH",
			Title:      "Incompatible Java version",
			Summary:    "The server or one of its mods/plugins was compiled for a newer Java runtime than the container is using.",
			Suggestion: "Update the container image/tag to a compatible Java version or align your server and mod/plugin versions.",
			ExitCode:   exitCode,
			LogTail:    tail,
		}
	}

	// 5. PORT_IN_USE
	if containsAny(joined,
		"address already in use",
		"bindexception",
		"failed to bind port",
	) {
		return &core.CrashDiagnosis{
			Code:       "PORT_IN_USE",
			Title:      "Network port is already in use",
			Summary:    "The server could not bind its configured game, query, or RCON port because another process or instance is already using it.",
			Suggestion: "Stop the conflicting service or reassign the instance host port in network/instance settings.",
			ExitCode:   exitCode,
			LogTail:    tail,
		}
	}

	// 6. PERMISSION_DENIED
	if containsAny(joined,
		"permission denied",
		"eacces",
		"puid/pgid",
	) {
		return &core.CrashDiagnosis{
			Code:       "PERMISSION_DENIED",
			Title:      "File or directory permission denied",
			Summary:    "The server container lacks read or write permissions for its data or world directory.",
			Suggestion: "Verify the data directory ownership matches PUID=1000 and PGID=1000, and check mount permissions.",
			ExitCode:   exitCode,
			LogTail:    tail,
		}
	}

	// 7. DISK_FULL
	if containsAny(joined,
		"no space left on device",
		"enospc",
	) {
		return &core.CrashDiagnosis{
			Code:       "DISK_FULL",
			Title:      "Disk space exhausted",
			Summary:    "The server crashed because the filesystem ran out of free space while writing world or log data.",
			Suggestion: "Free disk space on the host data/backup volume (for example, prune old backups or logs) and restart.",
			ExitCode:   exitCode,
			LogTail:    tail,
		}
	}

	// 8. UNKNOWN_CRASH (fallback)
	summary := "The container stopped unexpectedly before becoming healthy."
	if exitCode != 0 {
		summary = fmt.Sprintf("The container stopped with exit code %d before becoming healthy.", exitCode)
	}
	return &core.CrashDiagnosis{
		Code:       "UNKNOWN_CRASH",
		Title:      "Server exited unexpectedly",
		Summary:    summary,
		Suggestion: "Inspect the log tail below or restore the most recent pre-change checkpoint.",
		ExitCode:   exitCode,
		LogTail:    tail,
	}
}

func containsAny(haystack string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(haystack, needle) {
			return true
		}
	}
	return false
}

func trimLogTail(logTail []string, maxLines int) []string {
	if len(logTail) == 0 {
		return nil
	}
	if maxLines > 0 && len(logTail) > maxLines {
		logTail = logTail[len(logTail)-maxLines:]
	}
	out := make([]string, len(logTail))
	copy(out, logTail)
	return out
}
