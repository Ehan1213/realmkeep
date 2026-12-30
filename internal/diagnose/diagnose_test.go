package diagnose_test

import (
	"testing"

	"github.com/Ehan1213/realmkeep/internal/diagnose"
)

func TestTranslatorOOM(t *testing.T) {
	tr := diagnose.NewTranslator()
	diag := tr.Diagnose("palworld", 137, true, []string{"Killed"})
	if diag.Code != "OOM_KILLED" || diag.ExitCode != 137 {
		t.Fatalf("expected OOM_KILLED (137), got %+v", diag)
	}
}
