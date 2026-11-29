package openclaw

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

func TestPlanPreservesTypedUnavailableModelsReason(t *testing.T) {
	home, _, _ := runtimeFixture(t)
	port := mustTestPortWithResolver(t, filepath.Join(home, "openclaw.json"), acceptingValidator{}, staticTestResolver{})
	inspection, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, err = port.Plan(inspection, app.PlatformDesiredConnected)
	var reason app.PlatformActionBlockReason
	var typed *app.PlatformError
	if !errors.As(err, &typed) || typed.Code() != "openclaw_plan_invalid" || !errors.As(err, &reason) || reason != app.PlatformActionModelsUnavailable {
		t.Fatal("missing typed unavailable-model guidance")
	}
}
