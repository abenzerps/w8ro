package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/platforms"
	"github.com/abenzerps/w8ro/internal/platforms/hermes"
	"github.com/abenzerps/w8ro/internal/platforms/openclaw"
	"github.com/abenzerps/w8ro/internal/platforms/opencode"
)

type platformCoordinatorRepository struct {
	snapshot  app.StateSnapshot
	commitErr error
	events    *[]string
	commits   int
}

func TestOpenCodeModelBlockGuidanceFromProductionProjection(t *testing.T) {
	for _, kind := range []string{"accountless", "disabled", "empty_models", "usable_lkg"} {
		t.Run(kind, func(t *testing.T) {
			home := platformServiceHarnessHome(t)
			t.Setenv("HOME", home)
			t.Setenv("OPENCODE_CONFIG_DIR", "")
			t.Setenv("XDG_CONFIG_HOME", "")
			account := servingParityStateAccount(t)
			stateRepo := &servingParityStateRepository{snapshot: app.StateSnapshot{Revision: 1, Accounts: []app.StateAccount{account}, PlatformCredentials: []app.PlatformCredential{}}}
			catalog := testCatalogSnapshotWithDisplayName(t, account.Account, []string{"SENTINEL_MODEL"}, nil)
			switch kind {
			case "accountless":
				stateRepo.snapshot.Accounts = nil
				catalog = testCatalogSnapshot(t, corecatalog.NewCatalog())
			case "disabled":
				stateRepo.snapshot.Accounts[0].Account.ManualInactive = true
			case "empty_models":
				catalog = testCatalogSnapshot(t, corecatalog.NewCatalog())
			case "usable_lkg":
				for _, snapshot := range catalog.Catalog.Snapshots() {
					if err := catalog.Catalog.MarkStale(snapshot.Owner()); err != nil {
						t.Fatal(err)
					}
				}
				catalog = testCatalogSnapshot(t, catalog.Catalog)
			}
			catalogRepo := &servingParityCatalogRepository{snapshot: catalog}
			projection := testModelServingProjection(t, catalogRepo, stateRepo, &testModelCatalogSemanticResolver{})
			resolver := &productionPlatformModelResolver{models: projection, catalog: catalogRepo, now: func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }}
			registry, err := platforms.NewRegistryWithModelResolver(home, resolver)
			if err != nil {
				t.Fatal(err)
			}
			events := []string{}
			credentials := &platformCoordinatorRepository{events: &events}
			service, err := app.NewPlatformService(registry, &statePlatformKeyCoordinator{repository: credentials})
			if err != nil {
				t.Fatal(err)
			}
			composed := &composedPlatformService{service: service, platformID: opencode.PlatformID}
			if kind == "usable_lkg" {
				inspection, err := composed.Inspect(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := composed.Plan(inspection, app.PlatformDesiredConnected); err != nil {
					t.Fatalf("usable LKG rejected: %v", err)
				}
			} else {
				var out, stderr bytes.Buffer
				exit := runPlatformCommand([]string{"setup", opencode.PlatformID}, &out, &stderr, &platformCLIFakeComposer{id: opencode.PlatformID, service: composed})
				want := "w8ro: opencode_plan_invalid\nNo usable model list is available.\nRun 'w8ro' in an interactive terminal to check accounts and refresh models, then retry.\nFor CLI usage, see 'w8ro account --help' and 'w8ro models --help'.\n"
				if exit != 1 || out.Len() != 0 || stderr.String() != want {
					t.Fatalf("projection CLI exit=%d out=%q error=%q", exit, out.String(), stderr.String())
				}
			}
			wantLoads := int64(1)
			if kind == "accountless" || kind == "empty_models" {
				wantLoads = 0 // Empty catalogs stop before the serving projection needs state.
			}
			if stateRepo.loads.Load() != wantLoads || stateRepo.commits.Load() != 0 || credentials.commits != 0 || len(events) != 0 {
				t.Fatalf("extra read or mutation: loads=%d commits=%d events=%v", stateRepo.loads.Load(), stateRepo.commits.Load(), events)
			}
			if _, err := os.Stat(filepath.Join(home, ".config")); !os.IsNotExist(err) {
				t.Fatalf("blocked Plan wrote config: %v", err)
			}
		})
	}
}

func (repository *platformCoordinatorRepository) Load(
	context.Context,
) (app.StateSnapshot, error) {
	snap := repository.snapshot
	hasContent := len(snap.Accounts) > 0 || len(snap.PlatformCredentials) > 0 || len(snap.GenericAPIKeys) > 0 || snap.ManagementCredential != nil
	if hasContent && snap.Revision == 0 {
		snap.Revision = 1
	}
	if snap.Revision > 0 && snap.SchemaVersion == 0 {
		snap.SchemaVersion = 1
	}
	if repository.snapshot.GenericAPIKeys != nil {
		snap.GenericAPIKeys = append([]app.GenericAPIKey(nil), repository.snapshot.GenericAPIKeys...)
	}
	if repository.snapshot.ManagementCredential != nil {
		snap.ManagementCredential, _ = repository.snapshot.ManagementCredential.Clone()
	}
	return snap, nil
}

func (repository *platformCoordinatorRepository) Commit(
	ctx context.Context,
	request app.CommitRequest,
) (app.CommitResult, error) {
	repository.commits++
	*repository.events = append(*repository.events, "commit")
	if ctx == nil {
		return app.CommitResult{}, errors.New("missing context")
	}
	if repository.commitErr != nil {
		return app.CommitResult{}, repository.commitErr
	}
	version := repository.snapshot.SchemaVersion
	if version == 0 {
		version = 1
	}
	var resMgmt *app.ManagementCredential
	if repository.snapshot.ManagementCredential != nil {
		resMgmt, _ = repository.snapshot.ManagementCredential.Clone()
	}
	var repoMgmt *app.ManagementCredential
	if repository.snapshot.ManagementCredential != nil {
		repoMgmt, _ = repository.snapshot.ManagementCredential.Clone()
	}
	var resKeys []app.GenericAPIKey
	if repository.snapshot.GenericAPIKeys != nil {
		resKeys = append([]app.GenericAPIKey(nil), repository.snapshot.GenericAPIKeys...)
	}
	var repoKeys []app.GenericAPIKey
	if repository.snapshot.GenericAPIKeys != nil {
		repoKeys = append([]app.GenericAPIKey(nil), repository.snapshot.GenericAPIKeys...)
	}
	resSnap := app.StateSnapshot{
		SchemaVersion:        version,
		Revision:             request.ExpectedRevision + 1,
		Accounts:             append([]app.StateAccount(nil), request.Accounts...),
		PlatformCredentials:  append([]app.PlatformCredential(nil), request.PlatformCredentials...),
		GenericAPIKeys:       resKeys,
		ManagementCredential: resMgmt,
	}
	repository.snapshot = resSnap
	repository.snapshot.GenericAPIKeys = repoKeys
	repository.snapshot.ManagementCredential = repoMgmt
	return app.CommitResult{
		Snapshot: resSnap,
		Changed:  true,
	}, nil
}

func TestStatePlatformKeyCoordinatorRepairOrdering(t *testing.T) {
	platformID, _ := app.ParsePlatformID(hermes.PlatformID)
	generation, _ := accounts.NewGeneration(7)
	invalid, err := app.NewPlatformGatewayKey([]byte(strings.Repeat("\n", 16)))
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	repository := &platformCoordinatorRepository{
		snapshot: app.StateSnapshot{
			SchemaVersion: 1,
			Revision:      11,
			PlatformCredentials: []app.PlatformCredential{{
				PlatformID: platformID,
				GatewayKey: invalid,
				Generation: generation,
			}},
		},
		events: &events,
	}
	coordinator := &statePlatformKeyCoordinator{
		repository: repository,
	}
	action, err := coordinator.WithGatewayKey(
		context.Background(),
		hermes.PlatformID,
		validatePrintablePlatformKey,
		func() (*app.PlatformGatewayKey, error) {
			events = append(events, "generate")
			return app.NewPlatformGatewayKey([]byte("SENTINEL_REPAIR_KEY"))
		},
		func(key *app.PlatformGatewayKey, action app.PlatformCredentialAction) error {
			events = append(events, "apply")
			if key == nil || key.Validate() != nil ||
				action != app.PlatformCredentialGenerated {
				return errors.New("invalid generated callback")
			}
			return nil
		},
	)
	if err != nil || action != app.PlatformCredentialGenerated ||
		!equalStrings(events, []string{"generate", "commit", "apply"}) ||
		repository.commits != 1 {
		t.Fatalf(
			"repair = action:%q error:%v events:%v commits:%d",
			action,
			err,
			events,
			repository.commits,
		)
	}
}

func TestStatePlatformKeyCoordinatorFailureOrdering(t *testing.T) {
	platformID, _ := app.ParsePlatformID(hermes.PlatformID)
	generation, _ := accounts.NewGeneration(1)

	t.Run("generated key commit failure prevents config apply", func(t *testing.T) {
		var events []string
		repository := &platformCoordinatorRepository{
			snapshot: app.StateSnapshot{},
			events:   &events,
			commitErr: errors.New(
				"SENTINEL_PRIVATE_STATE_COMMIT_DETAIL",
			),
		}
		coordinator := &statePlatformKeyCoordinator{
			repository: repository,
		}
		applyCalls := 0
		_, err := coordinator.WithGatewayKey(
			context.Background(),
			hermes.PlatformID,
			validatePrintablePlatformKey,
			func() (*app.PlatformGatewayKey, error) {
				events = append(events, "generate")
				return app.NewPlatformGatewayKey([]byte("SENTINEL_GENERATED_KEY"))
			},
			func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error {
				applyCalls++
				return nil
			},
		)
		if err == nil || applyCalls != 0 ||
			!equalStrings(events, []string{"generate", "commit"}) {
			t.Fatalf("failure = error:%v apply:%d events:%v", err, applyCalls, events)
		}
	})

	t.Run("remove callback precedes state delete", func(t *testing.T) {
		key, err := app.NewPlatformGatewayKey([]byte("SENTINEL_REMOVE_KEY"))
		if err != nil {
			t.Fatal(err)
		}
		var events []string
		repository := &platformCoordinatorRepository{
			snapshot: app.StateSnapshot{
				SchemaVersion: 1,
				Revision:      4,
				PlatformCredentials: []app.PlatformCredential{{
					PlatformID: platformID,
					GatewayKey: key,
					Generation: generation,
				}},
			},
			events: &events,
		}
		coordinator := &statePlatformKeyCoordinator{
			repository: repository,
		}
		action, err := coordinator.RemoveGatewayKeyAfter(
			context.Background(),
			hermes.PlatformID,
			func() error {
				events = append(events, "remove")
				return nil
			},
		)
		if err != nil || action != app.PlatformCredentialRemoved ||
			!equalStrings(events, []string{"remove", "commit"}) {
			t.Fatalf("remove = action:%q error:%v events:%v", action, err, events)
		}
	})
}

func validatePrintablePlatformKey(key *app.PlatformGatewayKey) error {
	if key == nil || key.Validate() != nil {
		return errors.New("invalid key")
	}
	valid := true
	if err := key.UseBytes(func(value []byte) error {
		for _, item := range value {
			if item < 0x21 || item > 0x7e {
				valid = false
			}
		}
		return nil
	}); err != nil || !valid {
		return errors.New("invalid key")
	}
	return nil
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func TestComposePlatformDescriptorsIsInert(t *testing.T) {
	descriptors := composePlatformDescriptors()
	if len(descriptors) != 3 {
		t.Fatalf("descriptors = %+v", descriptors)
	}
	ids := map[string]bool{}
	for _, d := range descriptors {
		ids[d.ID] = true
	}
	if !ids[hermes.PlatformID] || !ids["openclaw"] || !ids["opencode"] {
		t.Fatalf("missing expected platforms in descriptors: %+v", ids)
	}
}

func testCatalogSnapshotWithDisplayName(
	t *testing.T,
	ownerAccount accounts.Account,
	hostValues []string,
	displayNames map[string]string,
) app.CatalogSnapshot {
	t.Helper()
	owner, err := corecatalog.NewOwner(
		ownerAccount.ProviderID,
		ownerAccount.ID,
		ownerAccount.Kind,
		ownerAccount.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	family, err := models.ParseFamilyID("presentation-family")
	if err != nil {
		t.Fatal(err)
	}
	variantsInput := make([]models.ServingVariant, 0, len(hostValues))
	for _, hostVal := range hostValues {
		host, parseErr := models.ParseHostModelID(hostVal)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		providerModel, parseErr := models.ParseProviderModelID(hostVal)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		upstream, parseErr := models.ParseUpstreamExecutionModelID(hostVal)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		displayName := models.AbsentDisplayName()
		if dn, ok := displayNames[hostVal]; ok {
			displayName, parseErr = models.ParseDisplayName(dn)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
		}
		variant, variantErr := models.NewServingVariant(models.ServingVariantInput{
			HostModelID:              host,
			ProviderModelID:          providerModel,
			UpstreamExecutionModelID: upstream,
			FamilyID:                 family,
			DisplayName:              displayName,
			Capabilities:             []models.Capability{models.CapabilityText},
			ContextTokenLimit:        models.AbsentTokenLimit(),
			OutputTokenLimit:         models.AbsentTokenLimit(),
			Freshness:                models.FreshnessFresh,
		})
		if variantErr != nil {
			t.Fatal(variantErr)
		}
		variantsInput = append(variantsInput, variant)
	}
	variants, err := models.NewServingVariants(variantsInput)
	if err != nil {
		t.Fatal(err)
	}
	timestamp, _ := accounts.ParseTimestamp("2026-08-04T00:00:00Z")
	snapshot, err := corecatalog.NewSnapshot(
		owner,
		ownerAccount.CredentialGeneration,
		timestamp,
		models.FreshnessFresh,
		variants,
	)
	if err != nil {
		t.Fatal(err)
	}
	catalog := corecatalog.NewCatalog()
	if err := catalog.Put(snapshot); err != nil {
		t.Fatal(err)
	}
	return testCatalogSnapshot(t, catalog)
}

func TestProductionOpenClawModelResolverDynamicIDNameOrder(t *testing.T) {
	var nilResolver *productionPlatformModelResolver
	snap, err := nilResolver.ResolveModelSnapshot(context.Background())
	if err != nil || snap.Available || len(snap.Models) != 0 {
		t.Fatalf("nil resolver snapshot = %+v, %v", snap, err)
	}

	emptyResolver := &productionPlatformModelResolver{}
	snap, err = emptyResolver.ResolveModelSnapshot(context.Background())
	if err != nil || snap.Available || len(snap.Models) != 0 {
		t.Fatalf("empty resolver snapshot = %+v, %v", snap, err)
	}

	hosts := []string{
		"gemini-2.5-flash",
		"gemini-2.5-pro",
		"gemini-3.7-flash-high",
	}
	displayNames := map[string]string{
		"gemini-2.5-flash": "Gemini 2.5 Flash Display Name",
		// "gemini-2.5-pro" intentionally omitted to test absent DisplayName -> HostModelID fallback
		"gemini-3.7-flash-high": "Gemini 3.7 Flash High Display Name",
	}

	stateAccount := servingParityStateAccount(t)
	stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
		Revision: 1, Accounts: []app.StateAccount{stateAccount},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	catalogRepository := &servingParityCatalogRepository{snapshot: testCatalogSnapshotWithDisplayName(
		t,
		stateAccount.Account,
		hosts,
		displayNames,
	)}
	semantic := &testModelCatalogSemanticResolver{}
	useCase := testModelServingProjection(t, catalogRepository, stateRepository, semantic)

	resolver := &productionPlatformModelResolver{models: useCase}
	snapshot, err := resolver.ResolveModelSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Available || len(snapshot.Models) != len(hosts) {
		t.Fatalf("snapshot = %+v", snapshot)
	}

	// 1. Present DisplayName exact mapping
	if snapshot.Models[0].ID != "gemini-2.5-flash" || snapshot.Models[0].Name != "Gemini 2.5 Flash Display Name" {
		t.Errorf("model[0] = %+v want ID: gemini-2.5-flash Name: Gemini 2.5 Flash Display Name", snapshot.Models[0])
	}
	// 2. Absent DisplayName fallback: Name == HostModelID.String()
	if snapshot.Models[1].ID != "gemini-2.5-pro" || snapshot.Models[1].Name != "gemini-2.5-pro" {
		t.Errorf("model[1] = %+v want ID: gemini-2.5-pro Name: gemini-2.5-pro (HostModelID fallback)", snapshot.Models[1])
	}
	// 3. Present DisplayName exact mapping
	if snapshot.Models[2].ID != "gemini-3.7-flash-high" || snapshot.Models[2].Name != "Gemini 3.7 Flash High Display Name" {
		t.Errorf("model[2] = %+v want ID: gemini-3.7-flash-high Name: Gemini 3.7 Flash High Display Name", snapshot.Models[2])
	}
}

func TestProductionOpenClawModelResolverLKGGuidanceDoesNotBlockProjection(t *testing.T) {
	firstAccount := servingParityStateAccount(t)
	secondAccount := servingParityStateAccount(t)
	secondAccount.Account.ID, _ = accounts.ParseAccountID("parity-account-b")
	stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
		Revision:            1,
		Accounts:            []app.StateAccount{firstAccount, secondAccount},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	// Conflict catalog snapshot introduces identity conflict guidance, but non-empty LKG models exist
	catalogRepository := &servingParityCatalogRepository{snapshot: gatewayConflictCatalogSnapshot(
		t,
		firstAccount.Account,
		secondAccount.Account,
		"2026-04-16T12:05:00Z",
	)}
	semantic := &testModelCatalogSemanticResolver{}
	useCase := testModelServingProjection(t, catalogRepository, stateRepository, semantic)

	resolver := &productionPlatformModelResolver{models: useCase}
	snapshot, err := resolver.ResolveModelSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Available || len(snapshot.Models) == 0 {
		t.Fatalf("expected available non-empty snapshot from LKG despite guidance: %+v", snapshot)
	}
}

func testCatalogSnapshotWithContextLimits(
	t *testing.T,
	ownerAccount accounts.Account,
	hostValues []string,
	contextLimits map[string]models.TokenLimit,
) app.CatalogSnapshot {
	t.Helper()
	return testCatalogSnapshotWithTokenLimits(t, ownerAccount, hostValues, contextLimits, nil)
}

func testCatalogSnapshotWithTokenLimits(
	t *testing.T,
	ownerAccount accounts.Account,
	hostValues []string,
	contextLimits, outputLimits map[string]models.TokenLimit,
) app.CatalogSnapshot {
	t.Helper()
	owner, err := corecatalog.NewOwner(
		ownerAccount.ProviderID,
		ownerAccount.ID,
		ownerAccount.Kind,
		ownerAccount.ScopeKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	family, err := models.ParseFamilyID("google-gemini")
	if err != nil {
		t.Fatal(err)
	}
	variantsInput := make([]models.ServingVariant, 0, len(hostValues))
	for _, hostVal := range hostValues {
		host, parseErr := models.ParseHostModelID(hostVal)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		providerModel, parseErr := models.ParseProviderModelID(hostVal)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		upstream, parseErr := models.ParseUpstreamExecutionModelID(hostVal)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		cLimit := models.AbsentTokenLimit()
		if cl, ok := contextLimits[hostVal]; ok {
			cLimit = cl
		}
		variant, variantErr := models.NewServingVariant(models.ServingVariantInput{
			HostModelID:              host,
			ProviderModelID:          providerModel,
			UpstreamExecutionModelID: upstream,
			FamilyID:                 family,
			DisplayName:              models.AbsentDisplayName(),
			Capabilities:             []models.Capability{models.CapabilityText},
			ContextTokenLimit:        cLimit,
			OutputTokenLimit:         outputLimits[hostVal],
			Freshness:                models.FreshnessFresh,
		})
		if variantErr != nil {
			t.Fatal(variantErr)
		}
		variantsInput = append(variantsInput, variant)
	}
	variants, err := models.NewServingVariants(variantsInput)
	if err != nil {
		t.Fatal(err)
	}
	timestamp, _ := accounts.ParseTimestamp("2026-08-04T00:00:00Z")
	snapshot, err := corecatalog.NewSnapshot(
		owner,
		ownerAccount.CredentialGeneration,
		timestamp,
		models.FreshnessFresh,
		variants,
	)
	if err != nil {
		t.Fatal(err)
	}
	catalog := corecatalog.NewCatalog()
	if err := catalog.Put(snapshot); err != nil {
		t.Fatal(err)
	}
	return testCatalogSnapshot(t, catalog)
}

func TestProductionOpenClawModelResolverAuthoritativeContextTokenLimitPropagation(t *testing.T) {
	hosts := []string{
		"gemini-2.5-flash",
		"gemini-2.5-pro",
		"gemini-3.7-flash-high",
		"gemini-max-safe",
	}
	limitFlash, err := models.NewTokenLimit(1048576)
	if err != nil {
		t.Fatal(err)
	}
	limitPro, err := models.NewTokenLimit(2097152)
	if err != nil {
		t.Fatal(err)
	}
	limitMaxSafe, err := models.NewTokenLimit(platforms.MaxSafeTokens)
	if err != nil {
		t.Fatal(err)
	}
	contextLimits := map[string]models.TokenLimit{
		"gemini-2.5-flash": limitFlash,
		"gemini-2.5-pro":   limitPro,
		// "gemini-3.7-flash-high" intentionally absent
		"gemini-max-safe": limitMaxSafe,
	}

	stateAccount := servingParityStateAccount(t)
	stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
		Revision: 1, Accounts: []app.StateAccount{stateAccount},
		PlatformCredentials: []app.PlatformCredential{},
	}}
	catalogRepository := &servingParityCatalogRepository{snapshot: testCatalogSnapshotWithContextLimits(
		t,
		stateAccount.Account,
		hosts,
		contextLimits,
	)}
	semantic := &testModelCatalogSemanticResolver{}
	useCase := testModelServingProjection(t, catalogRepository, stateRepository, semantic)

	resolver := &productionPlatformModelResolver{models: useCase}
	snapshot, err := resolver.ResolveModelSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Available || len(snapshot.Models) != 4 {
		t.Fatalf("snapshot = %+v", snapshot)
	}

	// 1. Model 0: 1048576
	val0, pres0 := snapshot.Models[0].ContextWindow.Value()
	if !pres0 || val0 != 1048576 {
		t.Errorf("model[0] contextWindow = (%d, %v), want (1048576, true)", val0, pres0)
	}

	// 2. Model 1: 2097152
	val1, pres1 := snapshot.Models[1].ContextWindow.Value()
	if !pres1 || val1 != 2097152 {
		t.Errorf("model[1] contextWindow = (%d, %v), want (2097152, true)", val1, pres1)
	}

	// 3. Model 2: absent
	val2, pres2 := snapshot.Models[2].ContextWindow.Value()
	if pres2 || val2 != 0 {
		t.Errorf("model[2] contextWindow = (%d, %v), want (0, false)", val2, pres2)
	}

	// 4. Model 3: MaxSafeContextTokens (9007199254740991)
	val3, pres3 := snapshot.Models[3].ContextWindow.Value()
	if !pres3 || val3 != platforms.MaxSafeTokens {
		t.Errorf("model[3] contextWindow = (%d, %v), want (%d, true)", val3, pres3, platforms.MaxSafeTokens)
	}

	// 5. Overflow test: limit > MaxSafeContextTokens (e.g. 9007199254740992)
	limitOverflow, err := models.NewTokenLimit(platforms.MaxSafeTokens + 1)
	if err != nil {
		t.Fatal(err)
	}
	overflowHosts := []string{"gemini-overflow"}
	overflowLimits := map[string]models.TokenLimit{
		"gemini-overflow": limitOverflow,
	}
	catalogRepoOverflow := &servingParityCatalogRepository{snapshot: testCatalogSnapshotWithContextLimits(
		t,
		stateAccount.Account,
		overflowHosts,
		overflowLimits,
	)}
	useCaseOverflow := testModelServingProjection(t, catalogRepoOverflow, stateRepository, semantic)
	resolverOverflow := &productionPlatformModelResolver{models: useCaseOverflow}

	_, err = resolverOverflow.ResolveModelSnapshot(context.Background())
	if !errors.Is(err, platforms.ErrTokenLimitOverflow) {
		t.Fatalf("expected ErrTokenLimitOverflow on overflow, got: %v", err)
	}
}

func isPlatformCollectionName(name string) bool {
	low := strings.ToLower(name)
	if strings.Contains(low, "descriptor") ||
		strings.Contains(low, "platformid") ||
		strings.Contains(low, "platform_id") ||
		strings.Contains(low, "platform") ||
		low == "entries" ||
		low == "registrations" {
		return true
	}
	if low == "report" || low == "reports" ||
		low == "support" || low == "supports" ||
		low == "transport" || low == "transports" {
		return false
	}
	return low == "port" || low == "ports" ||
		strings.HasPrefix(low, "port") ||
		strings.HasSuffix(low, "port") ||
		strings.HasSuffix(low, "ports")
}

func TestProductionMultiPlatformNeutralityAbsenceGuard(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	files, pkgConsts := loadNeutralityProductionFiles(t, fset)

	exceptions := []neutralityLiteralException{
		{file: "internal/app/app.go", owner: "CommandHelp", caseLabel: "platform", wantCount: 1},
		{file: "internal/app/app.go", owner: "CommandHelp", caseLabel: "platform inspect", wantCount: 1},
		{file: "internal/app/app.go", owner: "CommandHelp", caseLabel: "platform setup", wantCount: 1},
		{file: "internal/app/app.go", owner: "CommandHelp", caseLabel: "platform status", wantCount: 1},
		{file: "internal/app/app.go", owner: "CommandHelp", caseLabel: "platform repair", wantCount: 1},
		{file: "internal/app/app.go", owner: "CommandHelp", caseLabel: "platform remove", wantCount: 1},
		{file: "internal/tui/platform_service.go", owner: "platformModelListReasonText", exactValue: "openclaw_cli_unavailable", wantCount: 1},
	}

	for _, pf := range files {
		for _, imp := range pf.node.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(path, "/internal/platforms/") {
				t.Errorf("%s: forbidden concrete adapter import %q", pf.relPath, path)
			}
		}

		walkNeutralityFile(pf.node, func(n ast.Node, owner, caseLabel string) {
			switch node := n.(type) {
			case *ast.BasicLit:
				if node.Kind != token.STRING {
					return
				}
				val, err := strconv.Unquote(node.Value)
				if err != nil {
					t.Fatal(err)
				}
				lower := strings.ToLower(val)
				if strings.Contains(lower, "hermes") ||
					strings.Contains(lower, "openclaw") ||
					strings.Contains(lower, "opencode") {
					if !matchNeutralityException(exceptions, pf.relPath, owner, caseLabel, val) {
						t.Errorf("%s: forbidden platform ID/error-prefix literal %q in %s at %v", pf.relPath, val, owner, fset.Position(node.Pos()))
					}
				}
			case *ast.BinaryExpr:
				argName, count, ok := exactPositiveLenCollectionComparison(node, pf.pkgDir, pkgConsts)
				if !ok {
					return
				}
				if isPlatformCollectionName(argName) {
					t.Errorf("%s: forbidden platform collection exact-%d assumption on %q at %v", pf.relPath, count, argName, fset.Position(node.Pos()))
				}
			}
		})
	}

	for _, rule := range exceptions {
		if rule.hits != rule.wantCount {
			t.Errorf("platform neutrality exception (%s %s case=%q val=%q): hits=%d, want %d", rule.file, rule.owner, rule.caseLabel, rule.exactValue, rule.hits, rule.wantCount)
		}
	}
}

func TestProductionOpenClawModelSyncGuardPreservesManualLKG(t *testing.T) {
	for _, kind := range []string{"fresh", "aged-fresh", "failure-stale", "generation-mismatch", "empty", "unavailable", "all-disabled"} {
		t.Run(kind, func(t *testing.T) {
			account := servingParityStateAccount(t)
			stateRepo := &servingParityStateRepository{snapshot: app.StateSnapshot{Revision: 1, Accounts: []app.StateAccount{account}, PlatformCredentials: []app.PlatformCredential{}}}
			hosts := []string{"gemini-3.8-flash-low", "gemini-3.8-flash-medium", "gemini-3.8-flash-high"}
			catalog := testCatalogSnapshotWithDisplayName(t, account.Account, []string{hosts[2], hosts[0], hosts[1]}, nil)
			switch kind {
			case "failure-stale":
				for _, snapshot := range catalog.Catalog.Snapshots() {
					if err := catalog.Catalog.MarkStale(snapshot.Owner()); err != nil {
						t.Fatal(err)
					}
				}
				catalog = testCatalogSnapshot(t, catalog.Catalog)
			case "empty":
				catalog = testCatalogSnapshot(t, corecatalog.NewCatalog())
			case "unavailable":
				catalog = app.CatalogSnapshot{}
			case "generation-mismatch":
				stateRepo.snapshot.Accounts[0].Account.CredentialGeneration, _ = accounts.NewGeneration(account.Account.CredentialGeneration.Uint64() + 1)
			case "all-disabled":
				stateRepo.snapshot.Accounts[0].Account.ManualInactive = true
			}
			repo := &servingParityCatalogRepository{snapshot: catalog}
			projection := testModelServingProjection(t, repo, stateRepo, &testModelCatalogSemanticResolver{})
			clock := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
			if catalog.Catalog != nil && catalog.Catalog.Len() > 0 {
				at := catalog.Catalog.Snapshots()[0].FetchedAt().Time()
				age := 59 * time.Minute
				if kind == "aged-fresh" {
					age = 61 * time.Minute
				}
				clock = func() time.Time { return at.Add(age) }
			}
			resolver := &productionPlatformModelResolver{models: projection, catalog: repo, now: clock}
			snapshot, err := resolver.ResolveModelSnapshot(context.Background())
			// Exercise the real adapter with this projection. An unavailable
			// snapshot must not reach its external validator or mutate bytes.
			if kind != "fresh" {
				dir := platformServiceHarnessHome(t)
				if e := os.Chmod(dir, 0o700); e != nil {
					t.Fatal(e)
				}
				path := filepath.Join(dir, "openclaw.json")
				t.Setenv("HOME", dir)
				t.Setenv("OPENCLAW_CONFIG_PATH", path)
				t.Setenv("PATH", dir) // Lookup is unavailable; catalog guard must not execute the registered fixture.
				if e := os.Mkdir(filepath.Join(dir, ".w8ro"), 0o700); e != nil {
					t.Fatal(e)
				}
				if e := os.WriteFile(filepath.Join(dir, ".w8ro", openclaw.RuntimeFileName), []byte(`{"schema_version":1,"executable":"/bin/sh","interpreter":""}`), 0o600); e != nil {
					t.Fatal(e)
				}
				var configModels []map[string]any
				configHosts := hosts
				if kind == "generation-mismatch" {
					configHosts = hosts[:2]
				}
				for _, id := range configHosts {
					configModels = append(configModels, map[string]any{"id": id, "name": id, "compat": map[string]any{"supportsStore": false, "supportsDeveloperRole": false, "supportsStrictMode": false, "supportsTools": true, "toolSchemaProfile": "gemini"}, "input": []string{"text"}})
				}
				raw, marshalErr := json.Marshal(map[string]any{"models": map[string]any{"providers": map[string]any{"w8ro.com": map[string]any{"baseUrl": "http://127.0.0.1:8765/v1", "apiKey": "SENTINEL_GUARD_KEY", "api": "openai-completions", "auth": "api-key", "timeoutSeconds": 3900, "models": configModels}}}})
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				if e := os.WriteFile(path, raw, 0o600); e != nil {
					t.Fatal(e)
				}
				platformRegistry, e := platforms.NewRegistryWithModelResolver(dir, resolver)
				if e != nil {
					t.Fatal(e)
				}
				key, e := app.NewPlatformGatewayKey([]byte("SENTINEL_GUARD_KEY"))
				if e != nil {
					t.Fatal(e)
				}
				defer key.Dispose()
				platformID, _ := app.ParsePlatformID(openclaw.PlatformID)
				generation, _ := accounts.NewGeneration(1)
				events := []string{}
				credentialRepo := &modelListCredentialRepository{platformCoordinatorRepository: platformCoordinatorRepository{events: &events, snapshot: app.StateSnapshot{Revision: 1, SchemaVersion: 1, PlatformCredentials: []app.PlatformCredential{{PlatformID: platformID, Generation: generation, GatewayKey: key}}}}}
				service, e := app.NewPlatformService(platformRegistry, &statePlatformKeyCoordinator{repository: credentialRepo})
				if e != nil {
					t.Fatal(e)
				}
				inspected, e := service.Inspect(context.Background(), openclaw.PlatformID)
				if e != nil {
					t.Fatal(e)
				}
				if view := inspected.View(); view.EndpointVisibility != app.PlatformEndpointVisible || view.ModelList != app.PlatformModelListUnavailable {
					t.Fatalf("LKG observation=%+v", view)
				}
				before, _ := os.Stat(path)
				status, e := service.SynchronizeModelList(context.Background(), openclaw.PlatformID)
				after, e2 := os.ReadFile(path)
				info, e3 := os.Stat(path)
				if e != nil || e2 != nil || e3 != nil || status != app.PlatformModelListUnavailable || !bytes.Equal(raw, after) || !before.ModTime().Equal(info.ModTime()) || credentialRepo.commits != 0 {
					t.Fatalf("guard failed: status=%s error=%v", status, e)
				}
			}

			if kind == "unavailable" || kind == "empty" {
				if err == nil && snapshot.Available {
					t.Fatal("unavailable catalog exposed models")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind == "all-disabled" {
				if snapshot.Available {
					t.Fatal("disabled accounts exposed models")
				}
				return
			}
			if !snapshot.Available || len(snapshot.Models) != len(hosts) {
				t.Fatal("manual LKG removed")
			}
			for i, model := range snapshot.Models {
				if model.ID != hosts[i] {
					t.Fatal("manual projection presentation order changed")
				}
			}
			if snapshot.ModelSyncUnavailable != (kind == "failure-stale" || kind == "aged-fresh" || kind == "generation-mismatch") {
				t.Fatalf("guard=%v", snapshot.ModelSyncUnavailable)
			}
		})
	}
}

// Repository loads own their credential bytes, as in the real state repository.
// This permits inspection followed by synchronization with independent disposal.
type modelListCredentialRepository struct{ platformCoordinatorRepository }

func (r *modelListCredentialRepository) Load(ctx context.Context) (app.StateSnapshot, error) {
	snapshot, err := r.platformCoordinatorRepository.Load(ctx)
	if err != nil {
		return snapshot, err
	}
	snapshot.PlatformCredentials = append([]app.PlatformCredential(nil), snapshot.PlatformCredentials...)
	for i, credential := range snapshot.PlatformCredentials {
		err = credential.GatewayKey.UseBytes(func(value []byte) error {
			var cloneErr error
			snapshot.PlatformCredentials[i].GatewayKey, cloneErr = app.NewPlatformGatewayKey(value)
			return cloneErr
		})
		if err != nil {
			return snapshot, err
		}
	}
	return snapshot, nil
}

func TestProductionPlatformModelResolverPreservesCatalogOutputLimits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value uint64
	}{
		{"absent", 0},
		{"one", 1},
		{"max_safe", platforms.MaxSafeTokens},
		{"overflow", platforms.MaxSafeTokens + 1},
		{"max_uint64", ^uint64(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateAccount := servingParityStateAccount(t)
			stateRepository := &servingParityStateRepository{snapshot: app.StateSnapshot{
				Revision: 1, Accounts: []app.StateAccount{stateAccount}, PlatformCredentials: []app.PlatformCredential{},
			}}
			output := models.AbsentTokenLimit()
			var err error
			if tc.value != 0 {
				output, err = models.NewTokenLimit(tc.value)
				if err != nil {
					t.Fatal(err)
				}
			}
			contextLimit, err := models.NewTokenLimit(platforms.MaxSafeTokens)
			if err != nil {
				t.Fatal(err)
			}
			repo := &servingParityCatalogRepository{snapshot: testCatalogSnapshotWithTokenLimits(t, stateAccount.Account,
				[]string{"gemini-output"}, map[string]models.TokenLimit{"gemini-output": contextLimit}, map[string]models.TokenLimit{"gemini-output": output})}
			resolver := &productionPlatformModelResolver{models: testModelServingProjection(t, repo, stateRepository, &testModelCatalogSemanticResolver{})}
			snapshot, err := resolver.ResolveModelSnapshot(context.Background())
			if err != nil || !snapshot.Available || len(snapshot.Models) != 1 {
				t.Fatalf("snapshot=%+v error=%v", snapshot, err)
			}
			if got := snapshot.Models[0].OutputTokenLimit; got != output {
				t.Fatalf("output=%+v, want %+v", got, output)
			}
			if value, present := snapshot.Models[0].ContextWindow.Value(); !present || value != platforms.MaxSafeTokens {
				t.Fatalf("context=(%d,%v)", value, present)
			}
		})
	}
}

type platformDisposeTestCredential struct {
	panicOnDispose bool
	disposed       bool
}

func (*platformDisposeTestCredential) String() string         { return "[REDACTED]" }
func (*platformDisposeTestCredential) GoString() string       { return "[REDACTED]" }
func (*platformDisposeTestCredential) Format(fmt.State, rune) {}
func (*platformDisposeTestCredential) MarshalJSON() ([]byte, error) {
	return nil, errors.New("not_serializable")
}
func (*platformDisposeTestCredential) Usable() bool { return true }
func (c *platformDisposeTestCredential) Dispose() {
	c.disposed = true
	if c.panicOnDispose {
		panic("SENTINEL_PLATFORM_SNAPSHOT_DISPOSE_PANIC")
	}
}

type platformDisposeTestRepo struct {
	loadSnapshot   app.StateSnapshot
	commitSnapshot app.StateSnapshot
}

func (r *platformDisposeTestRepo) Load(context.Context) (app.StateSnapshot, error) {
	return r.loadSnapshot, nil
}

func (r *platformDisposeTestRepo) Commit(context.Context, app.CommitRequest) (app.CommitResult, error) {
	return app.CommitResult{Changed: true, Snapshot: r.commitSnapshot}, nil
}

func TestPlatformKeyCoordinatorDisposeContinuesOnSnapshotPanic(t *testing.T) {
	account := servingParityStateAccount(t).Account

	for _, tc := range []struct {
		name        string
		panicLoad   bool
		panicCommit bool
	}{
		{name: "WithGatewayKey load snapshot panic", panicLoad: true},
		{name: "WithGatewayKey commit snapshot panic", panicCommit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loadCred := &platformDisposeTestCredential{panicOnDispose: tc.panicLoad}
			commitCred := &platformDisposeTestCredential{panicOnDispose: tc.panicCommit}
			repo := &platformDisposeTestRepo{
				loadSnapshot: app.StateSnapshot{
					SchemaVersion: 1,
					Revision:      1,
					Accounts:      []app.StateAccount{{Account: account, Credential: loadCred}},
				},
				commitSnapshot: app.StateSnapshot{
					SchemaVersion: 1,
					Revision:      2,
					Accounts:      []app.StateAccount{{Account: account, Credential: commitCred}},
				},
			}
			generated, err := app.NewPlatformGatewayKey(bytes.Repeat([]byte("k"), 32))
			if err != nil {
				t.Fatal(err)
			}
			coordinator := &statePlatformKeyCoordinator{repository: repo}

			panicked := false
			func() {
				defer func() {
					if recover() != nil {
						panicked = true
					}
				}()
				_, _ = coordinator.WithGatewayKey(
					context.Background(),
					"openclaw",
					func(key *app.PlatformGatewayKey) error { return key.Validate() },
					func() (*app.PlatformGatewayKey, error) { return generated, nil },
					func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error { return nil },
				)
			}()
			if !panicked {
				t.Fatal("expected snapshot Dispose panic to propagate")
			}
			if !loadCred.disposed || !commitCred.disposed {
				t.Fatalf("snapshot cleanup stopped on panic: load=%v commit=%v", loadCred.disposed, commitCred.disposed)
			}
			if generated.Validate() == nil {
				t.Fatal("generated gateway key was not disposed after snapshot panic")
			}
		})
	}

	for _, tc := range []struct {
		name        string
		panicLoad   bool
		panicCommit bool
	}{
		{name: "RemoveGatewayKeyAfter load snapshot panic", panicLoad: true},
		{name: "RemoveGatewayKeyAfter commit snapshot panic", panicCommit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loadCred := &platformDisposeTestCredential{panicOnDispose: tc.panicLoad}
			commitCred := &platformDisposeTestCredential{panicOnDispose: tc.panicCommit}
			existingKey, err := app.NewPlatformGatewayKey(bytes.Repeat([]byte("e"), 32))
			if err != nil {
				t.Fatal(err)
			}
			platformID, err := app.ParsePlatformID("openclaw")
			if err != nil {
				t.Fatal(err)
			}
			gen, err := accounts.NewGeneration(1)
			if err != nil {
				t.Fatal(err)
			}
			repo := &platformDisposeTestRepo{
				loadSnapshot: app.StateSnapshot{
					SchemaVersion: 1,
					Revision:      1,
					Accounts:      []app.StateAccount{{Account: account, Credential: loadCred}},
					PlatformCredentials: []app.PlatformCredential{{
						PlatformID: platformID,
						GatewayKey: existingKey,
						Generation: gen,
					}},
				},
				commitSnapshot: app.StateSnapshot{
					SchemaVersion: 1,
					Revision:      2,
					Accounts:      []app.StateAccount{{Account: account, Credential: commitCred}},
				},
			}
			coordinator := &statePlatformKeyCoordinator{repository: repo}

			panicked := false
			func() {
				defer func() {
					if recover() != nil {
						panicked = true
					}
				}()
				_, _ = coordinator.RemoveGatewayKeyAfter(
					context.Background(),
					"openclaw",
					func() error { return nil },
				)
			}()
			if !panicked {
				t.Fatal("expected snapshot Dispose panic to propagate")
			}
			if !loadCred.disposed || !commitCred.disposed {
				t.Fatalf("RemoveGatewayKeyAfter cleanup stopped on panic: load=%v commit=%v", loadCred.disposed, commitCred.disposed)
			}
		})
	}
}
