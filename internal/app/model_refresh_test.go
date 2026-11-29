package app

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type modelRefreshTestCredential struct {
	disposed int
}

func (*modelRefreshTestCredential) String() string         { return "[REDACTED]" }
func (*modelRefreshTestCredential) GoString() string       { return "[REDACTED]" }
func (*modelRefreshTestCredential) Format(fmt.State, rune) {}
func (*modelRefreshTestCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("sensitive_value_not_serializable")
}
func (credential *modelRefreshTestCredential) Dispose() {
	if credential != nil {
		credential.disposed++
	}
}

type modelRefreshStateLoader struct {
	snapshot StateSnapshot
	err      error
	loads    int
	panic    bool
}

func (loader *modelRefreshStateLoader) Load(context.Context) (StateSnapshot, error) {
	loader.loads++
	if loader.panic {
		panic("SENTINEL_STATE_LOAD_PANIC")
	}
	return loader.snapshot, loader.err
}

type modelRefreshTestSource struct{}

func (modelRefreshTestSource) Discover(
	context.Context,
	accounts.Account,
	[]byte,
) (models.ServingVariants, error) {
	return models.ServingVariants{}, errors.New("unexpected discovery")
}

type modelRefreshCapabilityResolver struct {
	ineligible map[string]bool
	failures   map[string]error
	nilSources map[string]bool
	calls      []string
	panic      bool
}

func (resolver *modelRefreshCapabilityResolver) ResolveModelSource(
	providerID accounts.ProviderID,
	_ accounts.AccountKind,
) (ModelSource, error) {
	resolver.calls = append(resolver.calls, providerID.String())
	if resolver.panic {
		panic("SENTINEL_CAPABILITY_PANIC")
	}
	if err := resolver.failures[providerID.String()]; err != nil {
		return nil, err
	}
	if resolver.ineligible[providerID.String()] {
		return nil, providerRegistryError("provider_capability_unavailable")
	}
	if resolver.nilSources[providerID.String()] {
		return nil, nil
	}
	return modelRefreshTestSource{}, nil
}

type modelRefreshCatalogRefresher struct {
	results       map[string]CatalogRefreshResult
	calls         []string
	committed     []string
	upstreamCalls int
	onCall        func(int)
	panic         bool
}

func (refresher *modelRefreshCatalogRefresher) RefreshAccountCatalogResult(
	_ context.Context,
	accountID accounts.AccountID,
) CatalogRefreshResult {
	refresher.calls = append(refresher.calls, accountID.String())
	refresher.upstreamCalls++
	if refresher.onCall != nil {
		refresher.onCall(len(refresher.calls))
	}
	if refresher.panic {
		panic("SENTINEL_COORDINATOR_PANIC")
	}
	if result, present := refresher.results[accountID.String()]; present {
		if result.TerminalStatus() == CatalogRefreshTerminalSucceeded {
			refresher.committed = append(refresher.committed, accountID.String())
		}
		return result
	}
	refresher.committed = append(refresher.committed, accountID.String())
	return CatalogRefreshResult{terminalStatus: CatalogRefreshTerminalSucceeded}
}

func modelRefreshStateAccount(
	t *testing.T,
	providerIDValue string,
	accountIDValue string,
) (StateAccount, *modelRefreshTestCredential) {
	t.Helper()
	account := credentialLifecycleAccount(t, accountIDValue)
	providerID, err := accounts.ParseProviderID(providerIDValue)
	if err != nil {
		t.Fatal(err)
	}
	account.ProviderID = providerID
	if account.Validate() != nil {
		t.Fatal("model refresh account fixture is invalid")
	}
	credential := &modelRefreshTestCredential{}
	return StateAccount{Account: account, Credential: credential}, credential
}

func modelRefreshUseCaseFixture(
	t *testing.T,
	stateAccounts ...StateAccount,
) (*ModelRefreshUseCase, *modelRefreshStateLoader, *modelRefreshCapabilityResolver, *modelRefreshCatalogRefresher) {
	t.Helper()
	loader := &modelRefreshStateLoader{snapshot: StateSnapshot{
		SchemaVersion:       1,
		Revision:            1,
		Accounts:            append([]StateAccount(nil), stateAccounts...),
		PlatformCredentials: []PlatformCredential{},
	}}
	resolver := &modelRefreshCapabilityResolver{}
	refresher := &modelRefreshCatalogRefresher{}
	useCase, err := NewModelRefreshUseCase(loader, resolver, refresher)
	if err != nil {
		t.Fatal(err)
	}
	return useCase, loader, resolver, refresher
}

func modelRefreshFailure(
	status CatalogRefreshTerminalStatus,
	err error,
) CatalogRefreshResult {
	return CatalogRefreshResult{terminalStatus: status, err: err}
}

func TestModelRefreshZeroEligibleIsSuccessfulNoOp(t *testing.T) {
	stateAccount, credential := modelRefreshStateAccount(
		t,
		"provider-ineligible",
		"account-ineligible",
	)
	useCase, loader, resolver, refresher := modelRefreshUseCaseFixture(t, stateAccount)
	resolver.ineligible = map[string]bool{"provider-ineligible": true}

	result := useCase.Refresh(context.Background(), nil)
	if result.Outcome() != ModelRefreshOutcomeRefreshed || result.Validate() != nil {
		t.Fatalf("zero-eligible outcome = %v", result.Outcome())
	}
	if loader.loads != 1 || len(resolver.calls) != 1 || len(refresher.calls) != 0 ||
		refresher.upstreamCalls != 0 {
		t.Fatalf(
			"zero-eligible calls = load:%d capability:%v coordinator:%v upstream:%d",
			loader.loads,
			resolver.calls,
			refresher.calls,
			refresher.upstreamCalls,
		)
	}
	if credential.disposed != 1 {
		t.Fatalf("state credential dispose count = %d", credential.disposed)
	}
}

func TestModelRefreshEnumerationFailureIsUnavailableWithZeroDispatch(t *testing.T) {
	eligibleAccount, eligibleCredential := modelRefreshStateAccount(
		t,
		"provider-eligible",
		"account-a",
	)
	failingAccount, failingCredential := modelRefreshStateAccount(
		t,
		"provider-enumeration-failure",
		"account-z",
	)
	useCase, loader, resolver, refresher := modelRefreshUseCaseFixture(
		t,
		failingAccount,
		eligibleAccount,
	)
	resolver.failures = map[string]error{
		"provider-enumeration-failure": errors.New("SENTINEL_ENUMERATION_FAILURE"),
	}

	result := useCase.Refresh(context.Background(), nil)
	if result.Outcome() != ModelRefreshOutcomeUnavailable {
		t.Fatalf("enumeration-failure outcome = %v", result.Outcome())
	}
	if loader.loads != 1 ||
		!reflect.DeepEqual(
			resolver.calls,
			[]string{"provider-eligible", "provider-enumeration-failure"},
		) ||
		len(refresher.calls) != 0 ||
		refresher.upstreamCalls != 0 {
		t.Fatalf(
			"enumeration-failure calls = load:%d capability:%v coordinator:%v upstream:%d",
			loader.loads,
			resolver.calls,
			refresher.calls,
			refresher.upstreamCalls,
		)
	}
	if eligibleCredential.disposed != 1 || failingCredential.disposed != 1 {
		t.Fatalf(
			"state credential dispose counts = eligible:%d failing:%d",
			eligibleCredential.disposed,
			failingCredential.disposed,
		)
	}
}

func TestModelRefreshGlobalMatrixIsDeterministicAndContinuesAfterDefiniteFailure(
	t *testing.T,
) {
	for _, test := range []struct {
		name        string
		results     map[string]CatalogRefreshResult
		wantOutcome ModelRefreshOutcome
		wantCommit  []string
	}{
		{
			name:        "all success",
			wantOutcome: ModelRefreshOutcomeRefreshed,
			wantCommit:  []string{"account-a", "account-m", "account-z"},
		},
		{
			name: "partial continues",
			results: map[string]CatalogRefreshResult{
				"account-m": modelRefreshFailure(
					CatalogRefreshTerminalDefiniteFailure,
					errors.New("SENTINEL_DEFINITE_FAILURE"),
				),
			},
			wantOutcome: ModelRefreshOutcomePartial,
			wantCommit:  []string{"account-a", "account-z"},
		},
		{
			name: "all definite failure",
			results: map[string]CatalogRefreshResult{
				"account-a": modelRefreshFailure(
					CatalogRefreshTerminalDefiniteFailure,
					errors.New("SENTINEL_DEFINITE_A"),
				),
				"account-m": modelRefreshFailure(
					CatalogRefreshTerminalDefiniteFailure,
					errors.New("SENTINEL_DEFINITE_M"),
				),
				"account-z": modelRefreshFailure(
					CatalogRefreshTerminalDefiniteFailure,
					errors.New("SENTINEL_DEFINITE_Z"),
				),
			},
			wantOutcome: ModelRefreshOutcomeUnavailable,
			wantCommit:  nil,
		},
		{
			name: "unknown dominates",
			results: map[string]CatalogRefreshResult{
				"account-m": modelRefreshFailure(
					CatalogRefreshTerminalOutcomeUnknown,
					errors.New("SENTINEL_UNKNOWN"),
				),
			},
			wantOutcome: ModelRefreshOutcomeUncertain,
			wantCommit:  []string{"account-a", "account-z"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			stateZ, credentialZ := modelRefreshStateAccount(t, "provider-z", "account-z")
			stateA, credentialA := modelRefreshStateAccount(t, "provider-a", "account-a")
			stateM, credentialM := modelRefreshStateAccount(t, "provider-m", "account-m")
			useCase, _, resolver, refresher := modelRefreshUseCaseFixture(
				t,
				stateZ,
				stateA,
				stateM,
			)
			refresher.results = test.results

			result := useCase.Refresh(context.Background(), nil)
			if result.Outcome() != test.wantOutcome {
				t.Fatalf("outcome = %v, want %v", result.Outcome(), test.wantOutcome)
			}
			if !reflect.DeepEqual(
				resolver.calls,
				[]string{"provider-a", "provider-m", "provider-z"},
			) {
				t.Fatalf("capability order = %v", resolver.calls)
			}
			if !reflect.DeepEqual(
				refresher.calls,
				[]string{"account-a", "account-m", "account-z"},
			) {
				t.Fatalf("dispatch order = %v", refresher.calls)
			}
			if !reflect.DeepEqual(refresher.committed, test.wantCommit) {
				t.Fatalf(
					"durable successes = %v, want %v",
					refresher.committed,
					test.wantCommit,
				)
			}
			for index, credential := range []*modelRefreshTestCredential{
				credentialZ,
				credentialA,
				credentialM,
			} {
				if credential.disposed != 1 {
					t.Fatalf("credential %d dispose count = %d", index, credential.disposed)
				}
			}
		})
	}
}

func TestModelRefreshCancellationStopsNewDispatchAndMarksUnattemptedUnknown(
	t *testing.T,
) {
	stateZ, _ := modelRefreshStateAccount(t, "provider-z", "account-z")
	stateA, _ := modelRefreshStateAccount(t, "provider-a", "account-a")
	useCase, _, _, refresher := modelRefreshUseCaseFixture(t, stateZ, stateA)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refresher.onCall = func(call int) {
		if call == 1 {
			cancel()
		}
	}

	result := useCase.Refresh(ctx, nil)
	if result.Outcome() != ModelRefreshOutcomeUncertain {
		t.Fatalf("canceled batch outcome = %v", result.Outcome())
	}
	if !reflect.DeepEqual(refresher.calls, []string{"account-a"}) {
		t.Fatalf("dispatches after cancellation = %v", refresher.calls)
	}
}

func TestModelRefreshTargetedMatrixAndZeroDispatchFailures(t *testing.T) {
	for _, test := range []struct {
		name             string
		target           string
		ineligible       bool
		enumerationError error
		attempt          CatalogRefreshResult
		wantOutcome      ModelRefreshOutcome
		wantDispatches   int
	}{
		{
			name:           "success",
			target:         "account-target",
			attempt:        CatalogRefreshResult{terminalStatus: CatalogRefreshTerminalSucceeded},
			wantOutcome:    ModelRefreshOutcomeRefreshed,
			wantDispatches: 1,
		},
		{
			name:   "definite unavailable",
			target: "account-target",
			attempt: modelRefreshFailure(
				CatalogRefreshTerminalDefiniteFailure,
				errors.New("SENTINEL_TARGET_DEFINITE"),
			),
			wantOutcome:    ModelRefreshOutcomeUnavailable,
			wantDispatches: 1,
		},
		{
			name:   "outcome uncertain",
			target: "account-target",
			attempt: modelRefreshFailure(
				CatalogRefreshTerminalOutcomeUnknown,
				errors.New("SENTINEL_TARGET_UNKNOWN"),
			),
			wantOutcome:    ModelRefreshOutcomeUncertain,
			wantDispatches: 1,
		},
		{
			name:           "unknown target",
			target:         "account-unknown",
			wantOutcome:    ModelRefreshOutcomeUnavailable,
			wantDispatches: 0,
		},
		{
			name:           "capability ineligible",
			target:         "account-target",
			ineligible:     true,
			wantOutcome:    ModelRefreshOutcomeUnavailable,
			wantDispatches: 0,
		},
		{
			name:             "capability enumeration failure",
			target:           "account-target",
			enumerationError: errors.New("SENTINEL_TARGET_ENUMERATION_FAILURE"),
			wantOutcome:      ModelRefreshOutcomeUnavailable,
			wantDispatches:   0,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			stateAccount, _ := modelRefreshStateAccount(
				t,
				"provider-target",
				"account-target",
			)
			useCase, _, resolver, refresher := modelRefreshUseCaseFixture(t, stateAccount)
			if test.ineligible {
				resolver.ineligible = map[string]bool{"provider-target": true}
			}
			if test.enumerationError != nil {
				resolver.failures = map[string]error{"provider-target": test.enumerationError}
			}
			if test.wantDispatches > 0 {
				refresher.results = map[string]CatalogRefreshResult{
					"account-target": test.attempt,
				}
			}
			target, err := accounts.ParseAccountID(test.target)
			if err != nil {
				t.Fatal(err)
			}

			result := useCase.Refresh(context.Background(), &target)
			if result.Outcome() != test.wantOutcome ||
				len(refresher.calls) != test.wantDispatches ||
				refresher.upstreamCalls != test.wantDispatches {
				t.Fatalf(
					"targeted result = outcome:%v dispatches:%v upstream:%d",
					result.Outcome(),
					refresher.calls,
					refresher.upstreamCalls,
				)
			}
		})
	}
}

func TestModelRefreshPredispatchFailuresHaveZeroCoordinatorInvocation(t *testing.T) {
	validAccount, _ := modelRefreshStateAccount(t, "provider-a", "account-a")
	invalidSnapshot := StateSnapshot{
		SchemaVersion: 1,
		Revision:      1,
		Accounts: []StateAccount{{
			Account: validAccount.Account,
		}},
		PlatformCredentials: []PlatformCredential{},
	}
	for _, test := range []struct {
		name   string
		ctx    context.Context
		loader *modelRefreshStateLoader
	}{
		{
			name: "state load failure",
			ctx:  context.Background(),
			loader: &modelRefreshStateLoader{
				err: errors.New("SENTINEL_STATE_LOAD_FAILURE"),
			},
		},
		{
			name: "state validation failure",
			ctx:  context.Background(),
			loader: &modelRefreshStateLoader{
				snapshot: invalidSnapshot,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver := &modelRefreshCapabilityResolver{}
			refresher := &modelRefreshCatalogRefresher{}
			useCase, err := NewModelRefreshUseCase(test.loader, resolver, refresher)
			if err != nil {
				t.Fatal(err)
			}
			result := useCase.Refresh(test.ctx, nil)
			if result.Outcome() != ModelRefreshOutcomeUnavailable ||
				len(refresher.calls) != 0 || refresher.upstreamCalls != 0 {
				t.Fatalf(
					"predispatch result = outcome:%v coordinator:%v upstream:%d",
					result.Outcome(),
					refresher.calls,
					refresher.upstreamCalls,
				)
			}
		})
	}

	for _, test := range []struct {
		name      string
		loader    *modelRefreshStateLoader
		panicCaps bool
	}{
		{
			name:   "state load panic",
			loader: &modelRefreshStateLoader{panic: true},
		},
		{
			name: "capability panic",
			loader: &modelRefreshStateLoader{snapshot: StateSnapshot{
				SchemaVersion:       1,
				Revision:            1,
				Accounts:            []StateAccount{validAccount},
				PlatformCredentials: []PlatformCredential{},
			}},
			panicCaps: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver := &modelRefreshCapabilityResolver{panic: test.panicCaps}
			refresher := &modelRefreshCatalogRefresher{}
			useCase, err := NewModelRefreshUseCase(test.loader, resolver, refresher)
			if err != nil {
				t.Fatal(err)
			}
			panicked := false
			func() {
				defer func() {
					if recover() != nil {
						panicked = true
					}
				}()
				_ = useCase.Refresh(context.Background(), nil)
			}()
			if !panicked || len(refresher.calls) != 0 || refresher.upstreamCalls != 0 {
				t.Fatalf("panic did not propagate cleanly: panicked=%v calls=%v", panicked, refresher.calls)
			}
		})
	}
}

func TestModelRefreshPostDispatchPanicPropagatesAndDisposesSnapshot(t *testing.T) {
	stateAccount, credential := modelRefreshStateAccount(t, "provider-a", "account-a")
	useCase, _, _, refresher := modelRefreshUseCaseFixture(t, stateAccount)
	refresher.panic = true

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = useCase.Refresh(context.Background(), nil)
	}()
	if !panicked || !reflect.DeepEqual(refresher.calls, []string{"account-a"}) || credential.disposed == 0 {
		t.Fatalf(
			"post-dispatch panic: panicked=%v calls=%v disposed=%d",
			panicked,
			refresher.calls,
			credential.disposed,
		)
	}
}

func (*modelRefreshTestCredential) Usable() bool { return true }
