package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestInvestigationRecoveryProblemsNameTheCondition(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
		hint string
	}{
		{tracking.ErrInvestigationUnconfirmed, "investigation_unconfirmed", "interrupted_run inbox entry"},
		{tracking.ErrInvestigationMismatch, "investigation_mismatch", "a retry was already recorded"},
	} {
		got := diagnose(errors.Join(tracking.ErrConflict, tc.err))
		if got.Code != tc.code || got.exit != 6 || !strings.Contains(got.Message, tc.hint) || !strings.Contains(got.Message, "investigation_failure") {
			t.Fatalf("%v diagnosed as %+v", tc.err, got)
		}
	}
	if got := diagnose(tracking.ErrConflict); got.Code != "conflict" {
		t.Fatalf("generic conflict diagnosed as %+v", got)
	}
}
