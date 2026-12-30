package diagnose

import "github.com/Ehan1213/realmkeep/internal/core"

// Translator deterministically translates container exit codes and log lines
// into plain-English CrashDiagnosis suggestions (expanded in Phase 1).
type Translator struct{}

// NewTranslator returns a default crash-log translator.
func NewTranslator() *Translator {
	return &Translator{}
}

// Diagnose inspects an exit code and log tail to produce a plain-English diagnosis.
func (t *Translator) Diagnose(gameID string, exitCode int, oomKilled bool, logTail []string) *core.CrashDiagnosis {
	if oomKilled || exitCode == 137 {
		return &core.CrashDiagnosis{
			Code:       "OOM_KILLED",
			Title:      "Server ran out of memory (exit 137)",
			Summary:    "The Linux kernel terminated the server container because it exceeded its memory limit or host RAM was exhausted.",
			Suggestion: "Increase the instance RAM limit, stop another idle server, or verify host swap/RAM headroom.",
			ExitCode:   exitCode,
			LogTail:    logTail,
		}
	}
	return &core.CrashDiagnosis{
		Code:       "UNKNOWN_CRASH",
		Title:      "Server exited unexpectedly",
		Summary:    "The container stopped with a non-zero exit code before becoming healthy.",
		Suggestion: "Inspect the log tail below or restore the most recent pre-change checkpoint.",
		ExitCode:   exitCode,
		LogTail:    logTail,
	}
}
