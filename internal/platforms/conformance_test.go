package platforms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

const (
	conformanceGatewayKey          = "SENTINEL_PLATFORM_CONFORMANCE_GATEWAY_KEY"
	conformanceSourceValue         = "SENTINEL_PLATFORM_CONFORMANCE_SOURCE"
	conformanceUnrelatedCredential = "SENTINEL_PLATFORM_CONFORMANCE_UNRELATED_KEY"
)

var conformanceDigestPattern = regexp.MustCompile(`(?i)\b[0-9a-f]{64}\b`)

type conformanceFixture interface {
	Root() string
	SeedPlanSource(*testing.T)
	SeedUnrelatedConfig(*testing.T)
	DriftSource(*testing.T)
	UnrelatedConfigState(*testing.T) []byte
	FullConfigState(*testing.T) []byte
	OwnedEndpointPresent(*testing.T) bool
	OwnedConfigRelativePath() string
	SensitivePlanValues() []string
}

type modelListDriftFixture interface {
	DriftModelList(raw []byte) []byte
}

type healthVariant struct {
	name   string
	target int
	setup  func(t *testing.T, f conformanceFixture, defaultPath string) []string
}

type conformanceFixtureRegistration struct {
	descriptor     app.PlatformDescriptor
	newFixture     func(*testing.T) conformanceFixture
	healthVariants []healthVariant
}

type conformanceCase struct {
	name           string
	descriptor     app.PlatformDescriptor
	newSubject     func(*testing.T) (app.PlatformPort, conformanceFixture)
	healthVariants []healthVariant
}

func TestPlatformConformance(t *testing.T) {
	for _, testCase := range conformanceCases(t) {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			runPlatformConformance(t, testCase)
		})
	}
}

func TestRegisteredAdaptersDeclareIsolatedModelSyncErrorCodeAllowlists(t *testing.T) {
	t.Parallel()

	registrations := RegistrationsWithModelResolver("", openclawConformanceResolver{})
	allowlists := make(map[string]app.PlatformSyncCodeAllowlist, len(registrations))
	declared := make(map[string][]app.PlatformErrorCode, len(registrations))
	for _, registration := range registrations {
		if !registration.Descriptor.Supports(app.PlatformCapabilityStaticModelList) {
			continue
		}
		allowlist, err := registration.Descriptor.SyncCodeAllowlist()
		if err != nil {
			t.Fatalf("%s SyncCodeAllowlist error = %v", registration.Descriptor.ID, err)
		}
		allowlists[registration.Descriptor.ID] = allowlist
		declared[registration.Descriptor.ID] = registration.Descriptor.ModelSyncErrorCodes
	}
	if len(allowlists) != 3 {
		t.Fatalf("static-list platforms = %d, want 3", len(allowlists))
	}
	now := time.Date(2026, 11, 14, 5, 0, 0, 0, time.UTC)
	for platformID, codes := range declared {
		own := allowlists[platformID]
		for _, code := range codes {
			failure, err := app.NewPlatformError(code, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := app.NewPlatformModelSyncStatus(app.PlatformModelListPending, failure, now, own)
			if got.Code != code || got.ValidateForPlatform(platformID, own) != nil {
				t.Fatalf("%s rejected its own declared code %s: %+v", platformID, code, got)
			}
			for otherID, otherAllowlist := range allowlists {
				if otherID == platformID {
					continue
				}
				masked := app.NewPlatformModelSyncStatus(app.PlatformModelListPending, failure, now, otherAllowlist)
				if masked.Code != app.PlatformCodeModelSyncUnavailable {
					t.Fatalf("%s allowlist accepted foreign code %s from %s", otherID, code, platformID)
				}
				if got.ValidateForPlatform(otherID, otherAllowlist) == nil {
					t.Fatalf("ValidateForPlatform(%s) accepted foreign code %s from %s", otherID, code, platformID)
				}
			}
		}
	}
}

func registeredConformanceFixtures() []conformanceFixtureRegistration {
	return []conformanceFixtureRegistration{
		hermesConformanceFixtureRegistration(),
		openClawConformanceFixtureRegistration(),
		opencodeConformanceFixtureRegistration(),
	}
}

func conformanceCases(t *testing.T) []conformanceCase {
	t.Helper()
	registrations := RegistrationsWithModelResolver("", openclawConformanceResolver{})
	fixtures := registeredConformanceFixtures()
	cases := make([]conformanceCase, 0, len(registrations)+1)
	used := make([]bool, len(fixtures))

	for _, registration := range registrations {
		registration := registration
		fixtureIndex := -1
		for index, fixture := range fixtures {
			if reflect.DeepEqual(registration.Descriptor, fixture.descriptor) {
				if fixtureIndex >= 0 {
					t.Fatalf("multiple conformance fixtures for descriptor %+v", registration.Descriptor)
				}
				fixtureIndex = index
			}
		}
		if fixtureIndex < 0 {
			t.Fatalf("no conformance fixture for registered descriptor %+v", registration.Descriptor)
		}
		used[fixtureIndex] = true
		fixtureFactory := fixtures[fixtureIndex].newFixture
		cases = append(cases, conformanceCase{
			name:           "registered_" + registration.Descriptor.ID,
			descriptor:     registration.Descriptor,
			healthVariants: fixtures[fixtureIndex].healthVariants,
			newSubject: func(t *testing.T) (app.PlatformPort, conformanceFixture) {
				fixture := fixtureFactory(t)
				factory := registration.Factory
				if registration.Descriptor.Supports(app.PlatformCapabilityStaticModelList) {
					home, err := os.UserHomeDir()
					if err != nil {
						t.Fatal(err)
					}
					for _, scoped := range RegistrationsWithModelResolver(home, openclawConformanceResolver{}) {
						if scoped.Descriptor.ID == registration.Descriptor.ID {
							factory = scoped.Factory
							break
						}
					}
				}
				port, err := factory()
				if err != nil {
					t.Fatalf("registered platform factory: %v", err)
				}
				return port, fixture
			},
		})
	}
	for index, fixture := range fixtures {
		if !used[index] {
			t.Fatalf("conformance fixture has no production registration: %+v", fixture.descriptor)
		}
	}

	cases = append(cases, syntheticConformanceCase())
	return cases
}

func runPlatformConformance(t *testing.T, testCase conformanceCase) {
	t.Helper()
	t.Run("read_only_inspect", func(t *testing.T) {
		port, fixture := testCase.newSubject(t)
		assertPortDescriptor(t, port, testCase.descriptor)
		before := snapshotTree(t, fixture.Root())

		inspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		assertInspectionView(t, inspection.View(), testCase.descriptor)

		after := snapshotTree(t, fixture.Root())
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("Inspect mutated fixture tree:\nbefore=%s\nafter=%s", before, after)
		}
	})

	t.Run("deterministic_secret_free_plan", func(t *testing.T) {
		port, fixture := testCase.newSubject(t)
		fixture.SeedPlanSource(t)
		inspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}

		first, err := port.Plan(inspection, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatalf("first Plan() error = %v", err)
		}
		second, err := port.Plan(inspection, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatalf("second Plan() error = %v", err)
		}
		firstView := first.View()
		secondView := second.View()
		assertPlanView(t, firstView, testCase.descriptor, app.PlatformDesiredConnected)
		assertPlanView(t, secondView, testCase.descriptor, app.PlatformDesiredConnected)
		if !reflect.DeepEqual(firstView, secondView) {
			t.Fatalf("Plan view is not deterministic: first=%+v second=%+v", firstView, secondView)
		}

		serialized, err := json.Marshal(firstView)
		if err != nil {
			t.Fatal(err)
		}
		for _, sensitive := range fixture.SensitivePlanValues() {
			if sensitive != "" && bytes.Contains(serialized, []byte(sensitive)) {
				t.Fatalf("Plan view leaked fixture value %q", sensitive)
			}
		}
		if conformanceDigestPattern.Match(serialized) {
			t.Fatalf("Plan view exposed a digest: %s", serialized)
		}
	})

	t.Run("stale_no_mutation", func(t *testing.T) {
		port, fixture := testCase.newSubject(t)
		inspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		plan, err := port.Plan(inspection, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatalf("Plan() error = %v", err)
		}
		fixture.DriftSource(t)
		beforeApply := snapshotTree(t, fixture.Root())
		coordinator := newConformanceCoordinator(t, testCase.descriptor.ID)

		if _, err := port.Apply(context.Background(), plan, coordinator); err == nil {
			t.Fatal("Apply accepted a stale plan")
		}
		afterApply := snapshotTree(t, fixture.Root())
		if !reflect.DeepEqual(beforeApply, afterApply) {
			t.Fatalf("stale Apply mutated fixture tree:\nbefore=%s\nafter=%s", beforeApply, afterApply)
		}
		if coordinator.callbackCalls != 0 {
			t.Fatalf("stale Apply reached credential coordinator %d times", coordinator.callbackCalls)
		}
	})

	t.Run("idempotency", func(t *testing.T) {
		port, fixture := testCase.newSubject(t)
		coordinator := newConformanceCoordinator(t, testCase.descriptor.ID)
		applyDesired(t, port, coordinator, app.PlatformDesiredConnected)

		inspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("second Inspect() error = %v", err)
		}
		plan, err := port.Plan(inspection, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatalf("second Plan() error = %v", err)
		}
		beforeSecondApply := snapshotTree(t, fixture.Root())
		result, err := port.Apply(context.Background(), plan, coordinator)
		if err != nil {
			t.Fatalf("second Apply() error = %v", err)
		}
		assertApplyResult(t, result, testCase.descriptor)
		if result.Status != app.PlatformApplyNoOp {
			t.Fatalf("second Apply status = %q, want %q", result.Status, app.PlatformApplyNoOp)
		}
		afterSecondApply := snapshotTree(t, fixture.Root())
		if !reflect.DeepEqual(beforeSecondApply, afterSecondApply) {
			t.Fatalf("idempotent Apply changed bytes or metadata:\nbefore=%s\nafter=%s", beforeSecondApply, afterSecondApply)
		}
	})

	t.Run("unrelated_config_preservation", func(t *testing.T) {
		port, fixture := testCase.newSubject(t)
		fixture.SeedUnrelatedConfig(t)
		before := fixture.UnrelatedConfigState(t)
		coordinator := newConformanceCoordinator(t, testCase.descriptor.ID)

		applyDesired(t, port, coordinator, app.PlatformDesiredConnected)
		after := fixture.UnrelatedConfigState(t)
		if !bytes.Equal(before, after) {
			t.Fatalf("Apply changed unrelated config:\nbefore=%q\nafter=%q", before, after)
		}
	})

	t.Run("scoped_remove", func(t *testing.T) {
		port, fixture := testCase.newSubject(t)
		fixture.SeedUnrelatedConfig(t)
		originalConfig := fixture.FullConfigState(t)
		coordinator := newConformanceCoordinator(t, testCase.descriptor.ID)
		applyDesired(t, port, coordinator, app.PlatformDesiredConnected)
		if !fixture.OwnedEndpointPresent(t) {
			t.Fatal("connected Apply did not create the owned endpoint")
		}
		unrelatedBefore := fixture.UnrelatedConfigState(t)
		treeBefore := snapshotTree(t, fixture.Root())

		result := applyDesired(t, port, coordinator, app.PlatformDesiredDisconnected)
		if result.Status != app.PlatformApplyChanged ||
			result.EndpointVisibility != app.PlatformEndpointAbsent {
			t.Fatalf("disconnected Apply result = %+v", result)
		}
		if fixture.OwnedEndpointPresent(t) {
			t.Fatal("disconnected Apply retained the owned endpoint")
		}
		unrelatedAfter := fixture.UnrelatedConfigState(t)
		if !bytes.Equal(unrelatedBefore, unrelatedAfter) {
			t.Fatalf("scoped remove changed unrelated config:\nbefore=%q\nafter=%q", unrelatedBefore, unrelatedAfter)
		}
		finalConfig := fixture.FullConfigState(t)
		if !bytes.Equal(originalConfig, finalConfig) {
			t.Fatalf(
				"setup/remove did not restore the original config bytes:\noriginal=%q\nfinal=%q",
				originalConfig,
				finalConfig,
			)
		}
		treeAfter := snapshotTree(t, fixture.Root())
		assertTreeUnchangedExcept(t, treeBefore, treeAfter, fixture.OwnedConfigRelativePath())
	})

	t.Run("canceled_context", func(t *testing.T) {
		port, fixture := testCase.newSubject(t)
		fixture.SeedUnrelatedConfig(t)
		inspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		plan, err := port.Plan(inspection, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatalf("Plan() error = %v", err)
		}
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		coordinator := newConformanceCoordinator(t, testCase.descriptor.ID)
		before := snapshotTree(t, fixture.Root())

		if _, err := port.Inspect(canceled); err == nil {
			t.Fatal("Inspect accepted a canceled context")
		}
		if _, err := port.Apply(canceled, plan, coordinator); err == nil {
			t.Fatal("Apply accepted a canceled context")
		}
		if coordinator.callbackCalls != 0 {
			t.Fatalf("canceled Apply reached credential coordinator %d times", coordinator.callbackCalls)
		}
		if inspector, ok := port.(app.PlatformConnectionInspector); ok {
			if _, err := inspector.InspectConnection(canceled, coordinator); err == nil {
				t.Fatal("InspectConnection accepted a canceled context")
			}
		}
		if syncer, ok := port.(app.PlatformModelListSynchronizer); ok && testCase.descriptor.Supports(app.PlatformCapabilityStaticModelList) {
			if _, err := syncer.InspectModelList(canceled, coordinator); err == nil {
				t.Fatal("InspectModelList accepted a canceled context")
			}
			if _, err := syncer.SynchronizeModelList(canceled, coordinator); err == nil {
				t.Fatal("SynchronizeModelList accepted a canceled context")
			}
		}
		if coordinator.callbackCalls != 0 {
			t.Fatalf("canceled operations reached credential coordinator %d times", coordinator.callbackCalls)
		}
		after := snapshotTree(t, fixture.Root())
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("canceled operations mutated fixture tree:\nbefore=%s\nafter=%s", before, after)
		}
	})

	t.Run("coordinator_failure_rollback", func(t *testing.T) {
		const rawCoordinatorCause = "SENTINEL_CONFORMANCE_COORDINATOR_FAILURE"
		port, fixture := testCase.newSubject(t)
		fixture.SeedUnrelatedConfig(t)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		stateRoot := filepath.Join(home, ".w8ro")
		assertCoordinatorErrorSafe := func(op string, applyErr error) {
			t.Helper()
			if applyErr == nil {
				t.Fatalf("Apply(%s) succeeded despite coordinator failure", op)
			}
			var platformErr *app.PlatformError
			if !errors.As(applyErr, &platformErr) {
				t.Fatalf("Apply(%s) error %T is not a typed *app.PlatformError: %v", op, applyErr, applyErr)
			}
			if strings.Contains(applyErr.Error(), rawCoordinatorCause) || strings.Contains(fmt.Sprintf("%v %+v", applyErr, applyErr), rawCoordinatorCause) {
				t.Fatalf("Apply(%s) leaked raw coordinator error cause: %v", op, applyErr)
			}
		}

		// Connect: coordinator error before apply leaves config and .w8ro state untouched.
		inspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect() error = %v", err)
		}
		connectPlan, err := port.Plan(inspection, app.PlatformDesiredConnected)
		if err != nil {
			t.Fatalf("Plan(connected) error = %v", err)
		}
		beforeConnect := snapshotTree(t, fixture.Root())
		beforeConnectState := snapshotOptionalStateData(t, stateRoot)
		coordinatorErr, err := app.NewPlatformError(app.PlatformCodeUnavailable, errors.New(rawCoordinatorCause))
		if err != nil {
			t.Fatal(err)
		}
		failCoordinator := &failingConformanceCoordinator{err: coordinatorErr}
		_, connectErr := port.Apply(context.Background(), connectPlan, failCoordinator)
		assertCoordinatorErrorSafe("connected", connectErr)
		if afterConnect := snapshotTree(t, fixture.Root()); !reflect.DeepEqual(beforeConnect, afterConnect) {
			t.Fatalf("failed connect mutated fixture tree:\nbefore=%s\nafter=%s", beforeConnect, afterConnect)
		}
		if afterConnectState := snapshotOptionalStateData(t, stateRoot); !reflect.DeepEqual(beforeConnectState, afterConnectState) {
			t.Fatalf("failed connect mutated state root data:\nbefore=%s\nafter=%s", beforeConnectState, afterConnectState)
		}
		if fixture.OwnedEndpointPresent(t) {
			t.Fatal("failed connect created owned endpoint")
		}

		// Disconnect: coordinator error before remove callback leaves connected config and .w8ro state untouched.
		coordinator := newConformanceCoordinator(t, testCase.descriptor.ID)
		applyDesired(t, port, coordinator, app.PlatformDesiredConnected)
		connectedInspection, err := port.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect(connected) error = %v", err)
		}
		disconnectPlan, err := port.Plan(connectedInspection, app.PlatformDesiredDisconnected)
		if err != nil {
			t.Fatalf("Plan(disconnected) error = %v", err)
		}
		beforeDisconnect := snapshotTree(t, fixture.Root())
		beforeDisconnectState := snapshotOptionalStateData(t, stateRoot)
		_, disconnectErr := port.Apply(context.Background(), disconnectPlan, failCoordinator)
		assertCoordinatorErrorSafe("disconnected", disconnectErr)
		if afterDisconnect := snapshotTree(t, fixture.Root()); !reflect.DeepEqual(beforeDisconnect, afterDisconnect) {
			t.Fatalf("failed disconnect mutated fixture tree:\nbefore=%s\nafter=%s", beforeDisconnect, afterDisconnect)
		}
		if afterDisconnectState := snapshotOptionalStateData(t, stateRoot); !reflect.DeepEqual(beforeDisconnectState, afterDisconnectState) {
			t.Fatalf("failed disconnect mutated state root data:\nbefore=%s\nafter=%s", beforeDisconnectState, afterDisconnectState)
		}
		if !fixture.OwnedEndpointPresent(t) {
			t.Fatal("failed disconnect removed owned endpoint")
		}
	})

	t.Run("static_model_list_sync", func(t *testing.T) {
		if !testCase.descriptor.Supports(app.PlatformCapabilityStaticModelList) {
			return
		}
		port, fixture := testCase.newSubject(t)
		syncer, ok := port.(app.PlatformModelListSynchronizer)
		if !ok {
			t.Fatalf("%s declares StaticModelList without implementing PlatformModelListSynchronizer", testCase.descriptor.ID)
		}
		drifter, ok := fixture.(modelListDriftFixture)
		if !ok {
			t.Fatalf("%s fixture does not implement modelListDriftFixture", testCase.descriptor.ID)
		}
		coordinator := newConformanceCoordinator(t, testCase.descriptor.ID)
		applyDesired(t, port, coordinator, app.PlatformDesiredConnected)

		// Establish a verified current baseline (required for adapters that defer initial model list writes to sync).
		status, err := syncer.SynchronizeModelList(context.Background(), coordinator)
		if err != nil || status != app.PlatformModelListCurrent {
			t.Fatalf("baseline SynchronizeModelList() = (%s, %v), want (%s, nil)", status, err, app.PlatformModelListCurrent)
		}
		baseline, err := syncer.InspectModelList(context.Background(), coordinator)
		if err != nil {
			t.Fatalf("baseline InspectModelList() error = %v", err)
		}
		if v := baseline.View(); v.EndpointVisibility != app.PlatformEndpointVisible ||
			v.ConnectionIssue != "" || v.ModelList != app.PlatformModelListCurrent {
			t.Fatalf("baseline InspectModelList view = %+v, want visible/healthy/current", v)
		}

		// Apply a genuine byte drift to the synced model list.
		configPath := filepath.Join(fixture.Root(), fixture.OwnedConfigRelativePath())
		beforeBytes, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		driftedBytes := drifter.DriftModelList(beforeBytes)
		if bytes.Equal(beforeBytes, driftedBytes) {
			t.Fatalf("%s DriftModelList produced a no-op byte slice", testCase.descriptor.ID)
		}
		if err := os.WriteFile(configPath, driftedBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		pending, err := syncer.InspectModelList(context.Background(), coordinator)
		if err != nil {
			t.Fatalf("drifted InspectModelList() error = %v", err)
		}
		if v := pending.View(); v.EndpointVisibility != app.PlatformEndpointVisible ||
			v.ConnectionIssue != "" || v.ModelList != app.PlatformModelListPending {
			t.Fatalf("drifted InspectModelList view = %+v, want visible/healthy/pending", v)
		}

		repaired, err := syncer.SynchronizeModelList(context.Background(), coordinator)
		if err != nil || repaired != app.PlatformModelListCurrent {
			t.Fatalf("repair SynchronizeModelList() = (%s, %v), want (%s, nil)", repaired, err, app.PlatformModelListCurrent)
		}
		current, err := syncer.InspectModelList(context.Background(), coordinator)
		if err != nil {
			t.Fatalf("repaired InspectModelList() error = %v", err)
		}
		if v := current.View(); v.EndpointVisibility != app.PlatformEndpointVisible ||
			v.ConnectionIssue != "" || v.ModelList != app.PlatformModelListCurrent {
			t.Fatalf("repaired InspectModelList view = %+v, want visible/healthy/current", v)
		}

		beforeNoOp := snapshotTree(t, fixture.Root())
		noopStatus, err := syncer.SynchronizeModelList(context.Background(), coordinator)
		if err != nil || noopStatus != app.PlatformModelListCurrent {
			t.Fatalf("idempotent SynchronizeModelList() = (%s, %v), want (%s, nil)", noopStatus, err, app.PlatformModelListCurrent)
		}
		if afterNoOp := snapshotTree(t, fixture.Root()); !reflect.DeepEqual(beforeNoOp, afterNoOp) {
			t.Fatalf("idempotent SynchronizeModelList mutated tree:\nbefore=%s\nafter=%s", beforeNoOp, afterNoOp)
		}
	})
}

func applyDesired(
	t *testing.T,
	port app.PlatformPort,
	coordinator app.PlatformCredentialCoordinator,
	desired app.PlatformDesiredState,
) app.PlatformApplyResult {
	t.Helper()
	inspection, err := port.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	plan, err := port.Plan(inspection, desired)
	if err != nil {
		t.Fatalf("Plan(%s) error = %v", desired, err)
	}
	result, err := port.Apply(context.Background(), plan, coordinator)
	if err != nil {
		t.Fatalf("Apply(%s) error = %v", desired, err)
	}
	assertApplyResult(t, result, port.Descriptor())
	return result
}

func assertPortDescriptor(t *testing.T, port app.PlatformPort, want app.PlatformDescriptor) {
	t.Helper()
	if port == nil {
		t.Fatal("platform factory returned nil port")
	}
	got := port.Descriptor()
	if err := got.Validate(); err != nil {
		t.Fatalf("Descriptor validation error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Descriptor = %+v, want %+v", got, want)
	}
}

func assertInspectionView(
	t *testing.T,
	view app.PlatformInspectionView,
	descriptor app.PlatformDescriptor,
) {
	t.Helper()
	if err := view.Validate(); err != nil {
		t.Fatalf("inspection view validation error = %v; view=%+v", err, view)
	}
	if view.PlatformID != descriptor.ID {
		t.Fatalf("inspection platform ID = %q, want %q", view.PlatformID, descriptor.ID)
	}
	if view.HostFallback != nil {
		switch *view.HostFallback {
		case app.PlatformHostFallbackNoBypass,
			app.PlatformHostFallbackMayBypass,
			app.PlatformHostFallbackUnknown:
		default:
			t.Fatalf("invalid optional host fallback = %q", *view.HostFallback)
		}
	}
}

func assertPlanView(
	t *testing.T,
	view app.PlatformPlanView,
	descriptor app.PlatformDescriptor,
	desired app.PlatformDesiredState,
) {
	t.Helper()
	if err := view.Validate(); err != nil {
		t.Fatalf("Plan view validation error = %v; view=%+v", err, view)
	}
	if view.PlatformID != descriptor.ID || view.OwnedEndpoint != descriptor.CustomEndpointName ||
		view.DesiredState != desired {
		t.Fatalf("Plan view does not match descriptor/desired state: %+v", view)
	}
}

func assertApplyResult(
	t *testing.T,
	result app.PlatformApplyResult,
	descriptor app.PlatformDescriptor,
) {
	t.Helper()
	if err := result.Validate(); err != nil {
		t.Fatalf("Apply result validation error = %v; result=%+v", err, result)
	}
	if result.PlatformID != descriptor.ID {
		t.Fatalf("Apply platform ID = %q, want %q", result.PlatformID, descriptor.ID)
	}
}

type conformanceCoordinator struct {
	t              *testing.T
	platformID     string
	key            *app.PlatformGatewayKey
	callbackCalls  int
	credentialGone bool
}

func newConformanceCoordinator(t *testing.T, platformID string) *conformanceCoordinator {
	t.Helper()
	key, err := app.NewPlatformGatewayKey([]byte(conformanceGatewayKey))
	if err != nil {
		t.Fatal(err)
	}
	coordinator := &conformanceCoordinator{t: t, platformID: platformID, key: key}
	t.Cleanup(func() {
		if coordinator.key != nil {
			coordinator.key.Dispose()
		}
	})
	return coordinator
}

func (coordinator *conformanceCoordinator) WithGatewayKey(
	ctx context.Context,
	platformID string,
	validate func(*app.PlatformGatewayKey) error,
	generate func() (*app.PlatformGatewayKey, error),
	apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error,
) (app.PlatformCredentialAction, error) {
	coordinator.callbackCalls++
	if ctx == nil || ctx.Err() != nil || platformID != coordinator.platformID ||
		validate == nil || generate == nil || apply == nil || coordinator.key == nil {
		return "", errors.New("conformance_coordinator_invalid")
	}
	if err := validate(coordinator.key); err != nil {
		return "", err
	}
	if err := apply(coordinator.key, app.PlatformCredentialReused); err != nil {
		return "", err
	}
	return app.PlatformCredentialReused, nil
}

func (coordinator *conformanceCoordinator) RemoveGatewayKeyAfter(
	ctx context.Context,
	platformID string,
	remove func() error,
) (app.PlatformCredentialAction, error) {
	coordinator.callbackCalls++
	if ctx == nil || ctx.Err() != nil || platformID != coordinator.platformID || remove == nil {
		return "", errors.New("conformance_coordinator_invalid")
	}
	if err := remove(); err != nil {
		return "", err
	}
	if coordinator.key == nil {
		return app.PlatformCredentialUnchanged, nil
	}
	coordinator.key.Dispose()
	coordinator.key = nil
	coordinator.credentialGone = true
	return app.PlatformCredentialRemoved, nil
}

type failingConformanceCoordinator struct {
	err error
}

func (coordinator *failingConformanceCoordinator) WithGatewayKey(
	context.Context,
	string,
	func(*app.PlatformGatewayKey) error,
	func() (*app.PlatformGatewayKey, error),
	func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error,
) (app.PlatformCredentialAction, error) {
	return "", coordinator.err
}

func (coordinator *failingConformanceCoordinator) RemoveGatewayKeyAfter(
	context.Context,
	string,
	func() error,
) (app.PlatformCredentialAction, error) {
	return "", coordinator.err
}

type treeEntry struct {
	Path    string
	Mode    fs.FileMode
	ModTime int64
	Content []byte
}

type treeSnapshot []treeEntry

func (snapshot treeSnapshot) String() string {
	parts := make([]string, 0, len(snapshot))
	for _, entry := range snapshot {
		parts = append(parts, fmt.Sprintf("%s mode=%s mtime=%d bytes=%q", entry.Path, entry.Mode, entry.ModTime, entry.Content))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func snapshotOptionalStateData(t *testing.T, root string) treeSnapshot {
	t.Helper()
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		t.Fatal(err)
	}
	raw := snapshotTree(t, root)
	var filtered treeSnapshot
	for _, entry := range raw {
		if entry.Path == "mutation.lock" && entry.Mode.IsRegular() && entry.Mode.Perm() == 0o600 && len(entry.Content) == 0 {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func snapshotTree(t *testing.T, root string) treeSnapshot {
	t.Helper()
	var snapshot treeSnapshot
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		record := treeEntry{
			Path:    filepath.ToSlash(relative),
			Mode:    info.Mode(),
			ModTime: info.ModTime().UnixNano(),
		}
		if info.Mode().IsRegular() {
			record.Content, err = os.ReadFile(path)
			if err != nil {
				return err
			}
		}
		snapshot = append(snapshot, record)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(snapshot, func(left, right int) bool {
		return snapshot[left].Path < snapshot[right].Path
	})
	return snapshot
}

func assertTreeUnchangedExcept(
	t *testing.T,
	before treeSnapshot,
	after treeSnapshot,
	exceptRelativePath string,
) {
	t.Helper()
	exceptRelativePath = filepath.ToSlash(exceptRelativePath)
	filtered := func(snapshot treeSnapshot) treeSnapshot {
		result := make(treeSnapshot, 0, len(snapshot))
		for _, entry := range snapshot {
			if entry.Path != exceptRelativePath {
				if entry.Mode.IsDir() {
					entry.ModTime = 0
				}
				result = append(result, entry)
			}
		}
		return result
	}
	if left, right := filtered(before), filtered(after); !reflect.DeepEqual(left, right) {
		t.Fatalf("scoped remove changed files outside %q:\nbefore=%s\nafter=%s", exceptRelativePath, left, right)
	}
}

type syntheticFixture struct {
	root string
	path string
}

type syntheticConfig struct {
	Owned      string `json:"owned,omitempty"`
	Sibling    string `json:"sibling,omitempty"`
	Credential string `json:"credential,omitempty"`
}

func syntheticConformanceCase() conformanceCase {
	descriptor := app.PlatformDescriptor{
		ID:                 "synthetic",
		DisplayName:        "Synthetic Platform",
		CustomEndpointName: "owned",
		Protocol:           "test",
		Capabilities: []app.PlatformCapability{
			app.PlatformCapabilityInspect,
			app.PlatformCapabilityPlan,
			app.PlatformCapabilityApply,
		},
	}
	return conformanceCase{
		name:       "synthetic_capability_free",
		descriptor: descriptor,
		newSubject: func(t *testing.T) (app.PlatformPort, conformanceFixture) {
			fixture := &syntheticFixture{root: t.TempDir()}
			fixture.path = filepath.Join(fixture.root, "synthetic.json")
			return &syntheticPort{descriptor: descriptor, path: fixture.path}, fixture
		},
	}
}

func (fixture *syntheticFixture) Root() string { return fixture.root }

func (fixture *syntheticFixture) SeedPlanSource(t *testing.T) {
	t.Helper()
	fixture.write(t, syntheticConfig{
		Owned:      conformanceGatewayKey,
		Sibling:    conformanceSourceValue,
		Credential: conformanceUnrelatedCredential,
	})
}

func (fixture *syntheticFixture) SeedUnrelatedConfig(t *testing.T) {
	t.Helper()
	fixture.write(t, syntheticConfig{
		Sibling:    conformanceSourceValue,
		Credential: conformanceUnrelatedCredential,
	})
}

func (fixture *syntheticFixture) DriftSource(t *testing.T) {
	t.Helper()
	fixture.SeedUnrelatedConfig(t)
}

func (fixture *syntheticFixture) UnrelatedConfigState(t *testing.T) []byte {
	t.Helper()
	config := fixture.read(t)
	config.Owned = ""
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	return raw
}

func (fixture *syntheticFixture) FullConfigState(t *testing.T) []byte {
	t.Helper()
	return bytes.Clone(fixture.readRaw(t))
}

func (fixture *syntheticFixture) OwnedEndpointPresent(t *testing.T) bool {
	t.Helper()
	return fixture.read(t).Owned != ""
}

func (fixture *syntheticFixture) OwnedConfigRelativePath() string { return "synthetic.json" }

func (fixture *syntheticFixture) SensitivePlanValues() []string {
	return []string{
		conformanceGatewayKey,
		conformanceSourceValue,
		conformanceUnrelatedCredential,
		fixture.root,
		fixture.path,
	}
}

func (fixture *syntheticFixture) read(t *testing.T) syntheticConfig {
	t.Helper()
	raw := fixture.readRaw(t)
	var config syntheticConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func (fixture *syntheticFixture) readRaw(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(fixture.path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (fixture *syntheticFixture) write(t *testing.T, config syntheticConfig) {
	t.Helper()
	if err := writeSyntheticConfig(fixture.path, config); err != nil {
		t.Fatal(err)
	}
}

func writeSyntheticConfig(path string, config syntheticConfig) error {
	raw, err := json.Marshal(config)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return os.WriteFile(path, raw, 0o600)
}

type syntheticInspection struct {
	view    app.PlatformInspectionView
	present bool
	source  string
	config  syntheticConfig
}

func (inspection syntheticInspection) View() app.PlatformInspectionView { return inspection.view }

type syntheticPlan struct {
	view    app.PlatformPlanView
	present bool
	source  string
}

func (plan syntheticPlan) View() app.PlatformPlanView { return plan.view }

type syntheticPort struct {
	descriptor app.PlatformDescriptor
	path       string
}

func (port *syntheticPort) Descriptor() app.PlatformDescriptor { return port.descriptor }

func (port *syntheticPort) Inspect(ctx context.Context) (app.PlatformInspection, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errors.New("synthetic_inspect_unavailable")
	}
	raw, err := os.ReadFile(port.path)
	if errors.Is(err, os.ErrNotExist) {
		return syntheticInspection{
			view: app.PlatformInspectionView{
				PlatformID:         port.descriptor.ID,
				Presence:           app.PlatformPresenceAbsent,
				EndpointVisibility: app.PlatformEndpointAbsent,
			},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	var config syntheticConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, errors.New("synthetic_inspect_invalid")
	}
	visibility := app.PlatformEndpointAbsent
	if config.Owned != "" {
		visibility = app.PlatformEndpointVisible
	}
	return syntheticInspection{
		view: app.PlatformInspectionView{
			PlatformID:         port.descriptor.ID,
			Presence:           app.PlatformPresencePresent,
			EndpointVisibility: visibility,
			HostFallback:       nil,
		},
		present: true,
		source:  string(raw),
		config:  config,
	}, nil
}

func (port *syntheticPort) Plan(
	inspection app.PlatformInspection,
	desired app.PlatformDesiredState,
) (app.PlatformPlan, error) {
	concrete, ok := inspection.(syntheticInspection)
	if !ok || concrete.view.PlatformID != port.descriptor.ID {
		return nil, errors.New("synthetic_plan_invalid")
	}
	view := app.PlatformPlanView{
		PlatformID:    port.descriptor.ID,
		DesiredState:  desired,
		OwnedEndpoint: port.descriptor.CustomEndpointName,
	}
	switch desired {
	case app.PlatformDesiredConnected:
		view.Disposition = app.PlatformPlanReconcileRequired
		view.EndpointOperation = app.PlatformEndpointEnsure
		view.CredentialIntent = app.PlatformCredentialEnsurePresent
	case app.PlatformDesiredDisconnected:
		view.Disposition = app.PlatformPlanNoOp
		if concrete.config.Owned != "" {
			view.Disposition = app.PlatformPlanReconcileRequired
		}
		view.EndpointOperation = app.PlatformEndpointRemove
		view.CredentialIntent = app.PlatformCredentialRemoveWithEndpoint
	default:
		return nil, errors.New("synthetic_plan_invalid")
	}
	return syntheticPlan{view: view, present: concrete.present, source: concrete.source}, nil
}

func (port *syntheticPort) Apply(
	ctx context.Context,
	plan app.PlatformPlan,
	coordinator app.PlatformCredentialCoordinator,
) (app.PlatformApplyResult, error) {
	concrete, ok := plan.(syntheticPlan)
	if !ok || ctx == nil || ctx.Err() != nil || coordinator == nil {
		return app.PlatformApplyResult{}, errors.New("synthetic_apply_invalid")
	}
	current, err := port.Inspect(ctx)
	if err != nil {
		return app.PlatformApplyResult{}, err
	}
	currentInspection := current.(syntheticInspection)
	if concrete.present != currentInspection.present || concrete.source != currentInspection.source {
		return app.PlatformApplyResult{}, errors.New("synthetic_apply_stale")
	}

	switch concrete.view.DesiredState {
	case app.PlatformDesiredConnected:
		return port.applyConnected(ctx, currentInspection.config, coordinator)
	case app.PlatformDesiredDisconnected:
		return port.applyDisconnected(ctx, currentInspection.config, coordinator)
	default:
		return app.PlatformApplyResult{}, errors.New("synthetic_apply_invalid")
	}
}

func (port *syntheticPort) applyConnected(
	ctx context.Context,
	config syntheticConfig,
	coordinator app.PlatformCredentialCoordinator,
) (app.PlatformApplyResult, error) {
	status := app.PlatformApplyNoOp
	action, err := coordinator.WithGatewayKey(
		ctx,
		port.descriptor.ID,
		func(key *app.PlatformGatewayKey) error { return key.Validate() },
		func() (*app.PlatformGatewayKey, error) {
			return app.NewPlatformGatewayKey([]byte(conformanceGatewayKey))
		},
		func(key *app.PlatformGatewayKey, action app.PlatformCredentialAction) error {
			var value []byte
			if err := key.UseBytes(func(raw []byte) error {
				value = bytes.Clone(raw)
				return nil
			}); err != nil {
				return err
			}
			defer func() {
				for index := range value {
					value[index] = 0
				}
			}()
			if config.Owned == string(value) {
				return nil
			}
			config.Owned = string(value)
			status = app.PlatformApplyChanged
			return writeSyntheticConfig(port.path, config)
		},
	)
	if err != nil {
		platformErr, _ := app.NewPlatformError("synthetic_apply_unavailable", err)
		return app.PlatformApplyResult{}, platformErr
	}
	return app.PlatformApplyResult{
		PlatformID:         port.descriptor.ID,
		Status:             status,
		EndpointVisibility: app.PlatformEndpointVisible,
		CredentialAction:   action,
	}, nil
}

func (port *syntheticPort) applyDisconnected(
	ctx context.Context,
	config syntheticConfig,
	coordinator app.PlatformCredentialCoordinator,
) (app.PlatformApplyResult, error) {
	status := app.PlatformApplyNoOp
	action, err := coordinator.RemoveGatewayKeyAfter(
		ctx,
		port.descriptor.ID,
		func() error {
			if config.Owned == "" {
				return nil
			}
			config.Owned = ""
			status = app.PlatformApplyChanged
			return writeSyntheticConfig(port.path, config)
		},
	)
	if err != nil {
		platformErr, _ := app.NewPlatformError("synthetic_apply_unavailable", err)
		return app.PlatformApplyResult{}, platformErr
	}
	if status == app.PlatformApplyNoOp && action == app.PlatformCredentialRemoved {
		status = app.PlatformApplyChanged
	}
	return app.PlatformApplyResult{
		PlatformID:         port.descriptor.ID,
		Status:             status,
		EndpointVisibility: app.PlatformEndpointAbsent,
		CredentialAction:   action,
	}, nil
}

var _ app.PlatformInspection = syntheticInspection{}
var _ app.PlatformPlan = syntheticPlan{}
var _ app.PlatformPort = (*syntheticPort)(nil)
var _ app.PlatformCredentialCoordinator = (*conformanceCoordinator)(nil)
