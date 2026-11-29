package main

import (
	"context"
	"io"
	"math"
	"sort"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/providers"
)

const buildProfilesUnboundGuidance = "This build does not include provider profiles. Install an official release from https://w8ro.com/install.sh."

type unboundCompositionError struct {
	sentinel error
}

func (err unboundCompositionError) Error() string {
	if err.sentinel == nil {
		return ""
	}
	return err.sentinel.Error()
}

func (err unboundCompositionError) Unwrap() []error {
	if err.sentinel == nil {
		return []error{buildProfilesUnboundError{}}
	}
	return []error{err.sentinel, buildProfilesUnboundError{}}
}

func writeBuildProfilesUnboundError(writer io.Writer, code string, exitCode int) int {
	if writer == nil {
		return 1
	}
	value := "w8ro: " + code + ": " + buildProfilesUnboundGuidance + "\n"
	written, err := io.WriteString(writer, value)
	if err != nil || written != len(value) {
		return 1
	}
	return exitCode
}

// These tracked aliases keep generated source import-free and data-only.
type boundProviderProfile = providers.EncodedProfile

//nolint:unused // Referenced by binder-generated source in bound builds.
type boundProviderValue = providers.EncodedProfileValue

func resolveBoundProfiles() (*providers.BoundProfiles, bool) {
	return providers.ResolveProfiles(boundProviderProfiles())
}

func buildHasBoundProfiles() bool {
	profiles, present := resolveBoundProfiles()
	if profiles != nil {
		defer profiles.Dispose()
	}
	return present && profiles != nil && profiles.Validate() == nil
}

// A composition cannot accept a partial catalog or a resource without cleanup.
func validProviderAssemblies(assemblies []providers.Assembly) bool {
	registrations, err := providers.Registrations()
	if err != nil || len(assemblies) != len(registrations) {
		return false
	}
	for _, assembly := range assemblies {
		if assembly.Dispose == nil {
			return false
		}
	}
	return true
}

func disposeProviderAssemblies(assemblies []providers.Assembly) {
	for _, assembly := range assemblies {
		if assembly.Dispose != nil {
			assembly.Dispose()
		}
	}
}

func providerRegistrations(assemblies []providers.Assembly) []app.ProviderRegistration {
	registrations := make([]app.ProviderRegistration, 0, len(assemblies))
	for _, assembly := range assemblies {
		registrations = append(registrations, assembly.Registration)
	}
	return registrations
}

// assembledProviderExecutor selects the already assembled executor for the
// account selected by the existing router. It never retries or changes accounts.
type assembledProviderExecutor struct {
	registrations     []app.ProviderRegistration
	quotaObservations app.ExecutionObservationAccessor
}

func (executor assembledProviderExecutor) PreferredAccount(providerID accounts.ProviderID, callIDs []string) (accounts.AccountID, bool) {
	for _, registration := range executor.registrations {
		if registration.ProviderID == providerID {
			if accessor, ok := registration.Executor.(app.PreferredAccountAccessor); ok {
				return accessor.PreferredAccount(providerID, callIDs)
			}
			break
		}
	}
	return accounts.AccountID{}, false
}

func (executor assembledProviderExecutor) Execute(ctx context.Context, account accounts.Account, request app.ExecutionRequest, consume app.ExecutionEventConsumer) app.ExecutionFailure {
	for _, registration := range executor.registrations {
		if registration.ProviderID == account.ProviderID && registration.Executor != nil {
			return registration.Executor.Execute(ctx, account, request, consume)
		}
	}
	failure, _ := app.NewExecutionFailure(app.ExecutionFailureInvalidRequest)
	return failure
}

func (executor assembledProviderExecutor) ExecutionObservations() app.ExecutionObservationSnapshot {
	counts := make([]app.ExecutionObservationCount, 0)
	positions := make(map[[4]string]int)
	for _, registration := range executor.registrations {
		if registration.Executor == nil {
			continue
		}
		accessor, ok := registration.Executor.(app.ExecutionObservationAccessor)
		if !ok || accessor == nil {
			continue
		}
		snapshot := accessor.ExecutionObservations()
		if snapshot.Validate() != nil {
			return snapshot
		}
		for _, count := range snapshot.Counts {
			key := [4]string{
				string(count.Kind),
				string(count.Fact),
				string(count.Stage),
				string(count.Reason),
			}
			if position, found := positions[key]; found {
				counts[position].Count = saturatingObservationCount(
					counts[position].Count,
					count.Count,
				)
				continue
			}
			positions[key] = len(counts)
			counts = append(counts, count)
		}
	}
	if executor.quotaObservations != nil {
		snapshot := executor.quotaObservations.ExecutionObservations()
		if snapshot.Validate() != nil {
			return snapshot
		}
		counts = append(counts, snapshot.Counts...)
	}
	sort.Slice(counts, func(left, right int) bool {
		if counts[left].Kind != counts[right].Kind {
			return counts[left].Kind < counts[right].Kind
		}
		if counts[left].Fact != counts[right].Fact {
			return counts[left].Fact < counts[right].Fact
		}
		if counts[left].Stage != counts[right].Stage {
			return counts[left].Stage < counts[right].Stage
		}
		return counts[left].Reason < counts[right].Reason
	})
	return app.ExecutionObservationSnapshot{
		SchemaVersion: app.ExecutionObservationSchemaVersion,
		Counts:        counts,
	}
}

func saturatingObservationCount(current, additional uint64) uint64 {
	if additional > math.MaxUint64-current {
		return math.MaxUint64
	}
	return current + additional
}

// Grammar membership does not depend on runtime capabilities or bound profiles.
func catalogProviderKindMember(providerID accounts.ProviderID, kind accounts.AccountKind) bool {
	registry := composeProviderRegistry()
	if registry == nil {
		return false
	}
	for _, descriptor := range registry.Descriptors() {
		if descriptor.ProviderID != providerID {
			continue
		}
		for _, candidate := range descriptor.AccountKinds {
			if candidate.Kind == kind {
				return true
			}
		}
	}
	return false
}
