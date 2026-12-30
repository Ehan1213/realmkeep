package diagnose_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Ehan1213/realmkeep/internal/core"
	"github.com/Ehan1213/realmkeep/internal/diagnose"
)

func TestTranslatorOOM(t *testing.T) {
	tr := diagnose.NewTranslator()
	diag := tr.Diagnose("palworld", 137, true, []string{"Killed"})
	if diag.Code != "OOM_KILLED" || diag.ExitCode != 137 {
		t.Fatalf("expected OOM_KILLED (137), got %+v", diag)
	}
}

func TestTranslatorImplementsCrashTranslator(t *testing.T) {
	var _ core.CrashTranslator = diagnose.NewTranslator()
}

func TestTranslatorAllCodes(t *testing.T) {
	tr := diagnose.NewTranslator()

	tests := []struct {
		name      string
		gameID    string
		exitCode  int
		oomKilled bool
		logTail   []string
		wantCode  string
		wantSub   string
	}{
		{
			name:      "oom_exit_137",
			gameID:    "palworld",
			exitCode:  137,
			oomKilled: false,
			logTail:   []string{"server booting", "process exited"},
			wantCode:  "OOM_KILLED",
		},
		{
			name:      "oom_log_out_of_memory",
			gameID:    "palworld",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"kernel: Out of memory: Killed process 42 (PalServer)"},
			wantCode:  "OOM_KILLED",
		},
		{
			name:      "oom_log_killed_process",
			gameID:    "dragonwilds",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"Killed process 1002 due to memory pressure"},
			wantCode:  "OOM_KILLED",
		},
		{
			name:      "oom_log_java_oom",
			gameID:    "minecraft",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"Exception in thread main java.lang.OutOfMemoryError: Java heap space"},
			wantCode:  "OOM_KILLED",
		},
		{
			name:      "missing_owner_id_dragonwilds",
			gameID:    "dragonwilds",
			exitCode:  2,
			oomKilled: false,
			logTail:   []string{"FATAL: OWNER_ID is required to start RuneScape: Dragonwilds"},
			wantCode:  "MISSING_OWNER_ID",
			wantSub:   "EOS",
		},
		{
			name:      "missing_rsdw_owner_id_dragonwilds",
			gameID:    "dragonwilds",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"ERROR: RSDW_OWNER_ID environment variable must be set"},
			wantCode:  "MISSING_OWNER_ID",
			wantSub:   "RSDW_OWNER_ID",
		},
		{
			name:      "eula_not_accepted_minecraft",
			gameID:    "minecraft",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"You need to agree to the EULA in order to run the server. Go to eula.txt for more info."},
			wantCode:  "EULA_NOT_ACCEPTED",
			wantSub:   "EULA=TRUE",
		},
		{
			name:      "eula_txt_only",
			gameID:    "minecraft",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"Failed to load eula.txt"},
			wantCode:  "EULA_NOT_ACCEPTED",
		},
		{
			name:      "java_unsupported_class_version",
			gameID:    "minecraft",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"java.lang.UnsupportedClassVersionError: net/minecraft/bundler/Main has been compiled by a more recent version of the Java Runtime (class file version 65.0)"},
			wantCode:  "JAVA_VERSION_MISMATCH",
		},
		{
			name:      "java_requires_java",
			gameID:    "minecraft",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"This version of Paper requires Java 21 or newer"},
			wantCode:  "JAVA_VERSION_MISMATCH",
		},
		{
			name:      "port_in_use_address",
			gameID:    "palworld",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"listen udp 0.0.0.0:8211: bind: address already in use"},
			wantCode:  "PORT_IN_USE",
		},
		{
			name:      "port_in_use_bindexception",
			gameID:    "minecraft",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"java.net.BindException: Failed to bind to port 25565"},
			wantCode:  "PORT_IN_USE",
		},
		{
			name:      "port_in_use_failed_to_bind_port",
			gameID:    "dummy",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"Failed to bind port 8212"},
			wantCode:  "PORT_IN_USE",
		},
		{
			name:      "permission_denied",
			gameID:    "minecraft",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"mkdir: cannot create directory '/data/world': Permission denied"},
			wantCode:  "PERMISSION_DENIED",
		},
		{
			name:      "permission_denied_eacces_puid",
			gameID:    "palworld",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"open /palworld/Pal/Saved: EACCES, check PUID/PGID mapping"},
			wantCode:  "PERMISSION_DENIED",
		},
		{
			name:      "disk_full_no_space",
			gameID:    "minecraft",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"java.io.IOException: No space left on device"},
			wantCode:  "DISK_FULL",
		},
		{
			name:      "disk_full_enospc",
			gameID:    "palworld",
			exitCode:  1,
			oomKilled: false,
			logTail:   []string{"write failed: ENOSPC"},
			wantCode:  "DISK_FULL",
		},
		{
			name:      "unknown_crash_fallback",
			gameID:    "dummy",
			exitCode:  42,
			oomKilled: false,
			logTail:   []string{"unexpected panic: nil pointer dereference"},
			wantCode:  "UNKNOWN_CRASH",
			wantSub:   "42",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			diag := tr.Diagnose(tc.gameID, tc.exitCode, tc.oomKilled, tc.logTail)
			if diag == nil {
				t.Fatal("expected non-nil CrashDiagnosis")
			}
			if diag.Code != tc.wantCode {
				t.Fatalf("got Code=%q, want %q (diag=%+v)", diag.Code, tc.wantCode, diag)
			}
			if diag.ExitCode != tc.exitCode {
				t.Fatalf("got ExitCode=%d, want %d", diag.ExitCode, tc.exitCode)
			}
			if diag.Title == "" || diag.Summary == "" || diag.Suggestion == "" {
				t.Fatalf("expected non-empty Title/Summary/Suggestion, got %+v", diag)
			}
			if len(diag.LogTail) != len(tc.logTail) {
				t.Fatalf("expected LogTail len %d, got %d", len(tc.logTail), len(diag.LogTail))
			}
			if tc.wantSub != "" && !strings.Contains(diag.Summary+" "+diag.Suggestion, tc.wantSub) {
				t.Fatalf("expected %q in summary/suggestion, got summary=%q suggestion=%q", tc.wantSub, diag.Summary, diag.Suggestion)
			}
		})
	}
}

func TestTranslatorDeterministicOrderAndLogTailTrim(t *testing.T) {
	tr := diagnose.NewTranslator()

	// Priority: OOM_KILLED (rule 1) must win over DISK_FULL (rule 7) when both appear.
	diag := tr.Diagnose("minecraft", 137, false, []string{"No space left on device"})
	if diag.Code != "OOM_KILLED" {
		t.Fatalf("expected OOM_KILLED to take precedence over log match on exit 137, got %q", diag.Code)
	}

	// Build a 40-line log where the matching error is on line 2 (outside the last 25 lines).
	longLog := make([]string, 40)
	for i := range longLog {
		longLog[i] = fmt.Sprintf("log line %d", i+1)
	}
	longLog[1] = "ERROR: Permission denied opening /data/server.properties"

	diagLong := tr.Diagnose("minecraft", 1, false, longLog)
	if diagLong.Code != "PERMISSION_DENIED" {
		t.Fatalf("expected PERMISSION_DENIED from early log line, got %q", diagLong.Code)
	}
	if len(diagLong.LogTail) != 25 {
		t.Fatalf("expected trimmed LogTail of 25 lines, got %d", len(diagLong.LogTail))
	}
	if diagLong.LogTail[0] != "log line 16" || diagLong.LogTail[24] != "log line 40" {
		t.Fatalf("unexpected LogTail bounds: first=%q last=%q", diagLong.LogTail[0], diagLong.LogTail[24])
	}
}
