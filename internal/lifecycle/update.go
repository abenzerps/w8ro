package lifecycle

import "context"

// ValidateUpdateTransaction applies the recovery decoder without changing state.
func ValidateUpdateTransaction(raw []byte, platform string) error {
	_, err := decodeTransaction(raw, platform)
	return err
}

// InspectInstalled uses the existing bounded, legacy-aware identity policy.
func InspectInstalled(ctx context.Context, path string, run func(context.Context, string, []string) ([]byte, int, error)) (Identity, bool, error) {
	if run == nil {
		run = RunIdentity
	}
	return inspectIdentity(ctx, path, true, run)
}

// InspectCandidate authenticates identity only after its stage has been sealed.
func InspectCandidate(ctx context.Context, path string, run func(context.Context, string, []string) ([]byte, int, error)) (Identity, error) {
	if run == nil {
		run = runCandidateIdentity
	}
	return inspectCandidateIdentity(ctx, path, run)
}

// Preflight measures the existing service and foreign-listener boundary.
func (engine *Replacement) Preflight(ctx context.Context) (ReplacementFrom, error) {
	installer := Installer{Service: engine.Service, Probe: engine.Probe}
	prior, _, err := installer.preflightService(ctx)
	return ReplacementFrom{Prior: prior}, err
}

// DeferSignals extends the existing transaction signal guard through metadata
// finalization. The returned closure must be called exactly once by the owner.
func DeferSignals(ctx context.Context) func() { return deferSignals(ctx) }

// InspectRollbackCandidate distinguishes a recognized legacy copy without ever
// executing the private previous file itself. The caller supplies a sealed stage.
func InspectRollbackCandidate(ctx context.Context, path string, run func(context.Context, string, []string) ([]byte, int, error)) (Identity, bool, error) {
	if run == nil {
		run = runCandidateIdentity
	}
	return inspectIdentityWithBudget(ctx, path, true, run, candidateIdentityBudget)
}
