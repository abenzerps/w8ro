package main

import (
	"bytes"
	"context"
	"sort"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers"
)

const (
	maxGatewayModelListings   = 4096
	maxGatewayCredentialSlots = 64
)

type gatewayCompatibilityDiagnostics struct {
	sources []func() (uint64, string)
}

func newGatewayCompatibilityDiagnostics(
	assemblies []providers.Assembly,
) gateway.CompatibilityDiagnosticsAccessor {
	sources := make([]func() (uint64, string), 0, len(assemblies))
	for _, assembly := range assemblies {
		if assembly.Diagnostics != nil {
			sources = append(sources, assembly.Diagnostics)
		}
	}
	return gatewayCompatibilityDiagnostics{sources: sources}
}

func sanitizeCompatibilityDiagnostics(floor uint64, state string) (uint64, string) {
	switch state {
	case "baseline", "unavailable":
		if floor != 0 {
			return 0, "unavailable"
		}
		return 0, state
	case "active", "fallback":
		if floor == 0 {
			return 0, "unavailable"
		}
		return floor, state
	default:
		return 0, "unavailable"
	}
}

func (diagnostics gatewayCompatibilityDiagnostics) CompatibilityDiagnostics() (uint64, string) {
	if len(diagnostics.sources) == 0 {
		return 0, "unavailable"
	}
	if len(diagnostics.sources) == 1 {
		return sanitizeCompatibilityDiagnostics(diagnostics.sources[0]())
	}
	hasBaseline := false
	hasFallback := false
	var minFloor uint64
	for _, source := range diagnostics.sources {
		floor, state := sanitizeCompatibilityDiagnostics(source())
		switch state {
		case "unavailable":
			return 0, "unavailable"
		case "baseline":
			hasBaseline = true
		case "fallback":
			hasFallback = true
			if minFloor == 0 || floor < minFloor {
				minFloor = floor
			}
		case "active":
			if minFloor == 0 || floor < minFloor {
				minFloor = floor
			}
		}
	}
	if hasBaseline {
		return 0, "baseline"
	}
	if hasFallback {
		return minFloor, "fallback"
	}
	return minFloor, "active"
}

type gatewayStateCatalogAdapter struct {
	state         app.StateRepository
	models        *app.ModelServingProjectionUseCase
	platformIDs   []app.PlatformID
	compatibility gateway.CompatibilityDiagnosticsAccessor
}

func (adapter *gatewayStateCatalogAdapter) CompatibilityDiagnostics() (uint64, string) {
	if adapter == nil || adapter.compatibility == nil {
		return 0, "unavailable"
	}
	return adapter.compatibility.CompatibilityDiagnostics()
}

type gatewayVariantAccessor struct {
	host      models.HostModelID
	byAccount map[accounts.AccountID]models.ServingVariants
}

func (accessor *gatewayVariantAccessor) HostModelID() models.HostModelID {
	if accessor == nil {
		return models.HostModelID{}
	}
	return accessor.host
}

func (accessor *gatewayVariantAccessor) Variants(
	accountID accounts.AccountID,
) models.ServingVariants {
	if accessor == nil {
		return models.ServingVariants{}
	}
	return accessor.byAccount[accountID]
}

func (adapter *gatewayStateCatalogAdapter) GatewayKeySlots() int {
	if adapter == nil {
		return 0
	}
	return len(adapter.platformIDs)
}

func (adapter *gatewayStateCatalogAdapter) CurrentGatewayCredentials(
	ctx context.Context,
) (gateway.GatewayCredentials, error) {
	if adapter == nil {
		return gateway.GatewayCredentials{}, errGatewayComposition
	}
	if adapter.state == nil || ctx == nil ||
		!validGatewayPlatformIDs(adapter.platformIDs) {
		return gateway.GatewayCredentials{}, errGatewayComposition
	}
	snapshot, err := adapter.state.Load(ctx)
	if err != nil || snapshot.Validate() != nil {
		disposeGatewayStateSnapshot(&snapshot)
		return gateway.GatewayCredentials{}, errGatewayComposition
	}
	defer disposeGatewayStateSnapshot(&snapshot)

	platformKeys := make([][]byte, len(adapter.platformIDs))
	defer clearGatewayKeyCopies(platformKeys)

	slots := make(map[app.PlatformID]int, len(adapter.platformIDs))
	for index, platformID := range adapter.platformIDs {
		slots[platformID] = index
	}
	for _, credential := range snapshot.PlatformCredentials {
		slot, registered := slots[credential.PlatformID]
		if !registered {
			continue
		}
		if platformKeys[slot] != nil || credential.Validate() != nil {
			return gateway.GatewayCredentials{}, errGatewayComposition
		}
		if err := credential.GatewayKey.UseBytes(func(value []byte) error {
			platformKeys[slot] = bytes.Clone(value)
			return nil
		}); err != nil || len(platformKeys[slot]) == 0 {
			return gateway.GatewayCredentials{}, errGatewayComposition
		}
	}

	if (snapshot.Revision == 0 && snapshot.SchemaVersion == 0) ||
		(snapshot.Revision > 0 && snapshot.SchemaVersion == 1) {
		return gateway.GatewayCredentials{}, gateway.ErrCredentialsUninitialized
	}
	if snapshot.SchemaVersion != 2 || snapshot.ManagementCredential == nil {
		return gateway.GatewayCredentials{}, errGatewayComposition
	}

	var verifiers []app.GenericAPIKeyVerifier
	defer func() {
		for i := range verifiers {
			verifiers[i] = app.GenericAPIKeyVerifier{}
		}
		verifiers = nil
	}()
	var mgmtBytes []byte
	defer func() {
		clear(mgmtBytes)
		mgmtBytes = nil
	}()

	for _, k := range snapshot.GenericAPIKeys {
		verifiers = append(verifiers, k.Verifier)
	}
	if err := snapshot.ManagementCredential.UseBytes(func(val []byte) error {
		mgmtBytes = bytes.Clone(val)
		return nil
	}); err != nil || len(mgmtBytes) < 32 || len(mgmtBytes) > 64 {
		return gateway.GatewayCredentials{}, errGatewayComposition
	}

	creds, err := gateway.NewGatewayCredentials(platformKeys, verifiers, mgmtBytes)
	if err != nil {
		return gateway.GatewayCredentials{}, errGatewayComposition
	}
	return creds, nil
}

func validGatewayPlatformIDs(platformIDs []app.PlatformID) bool {
	if len(platformIDs) == 0 || len(platformIDs) > maxGatewayCredentialSlots {
		return false
	}
	for index, platformID := range platformIDs {
		if platformID.Validate() != nil ||
			(index > 0 && platformIDs[index-1].String() >= platformID.String()) {
			return false
		}
	}
	return true
}

func clearGatewayKeyCopies(keys [][]byte) {
	for index := range keys {
		clear(keys[index])
		keys[index] = nil
	}
}

func (adapter *gatewayStateCatalogAdapter) ResolveActiveAccount(
	ctx context.Context,
	accountID accounts.AccountID,
) (accounts.Account, bool, error) {
	projection, err := adapter.loadServingProjection(ctx)
	if err != nil {
		return accounts.Account{}, false, err
	}
	var selected app.ModelServingAccount
	found := false
	for _, account := range projection.Accounts() {
		if account.Account().ID != accountID {
			continue
		}
		if found {
			return accounts.Account{}, false, errGatewayComposition
		}
		selected = account
		found = true
	}
	if !found {
		return accounts.Account{}, false, nil
	}
	return selected.Account(), true, nil
}

func (adapter *gatewayStateCatalogAdapter) ListHostModels(
	ctx context.Context,
) (gateway.ModelListResult, error) {
	projection, err := adapter.loadServingProjection(ctx)
	if err != nil {
		return gateway.ModelListResult{}, err
	}
	variants := projection.Variants()
	if len(variants) > maxGatewayModelListings {
		return gateway.ModelListResult{}, errGatewayComposition
	}
	listings := make([]gateway.HostModelListing, 0, len(variants))
	for _, candidate := range variants {
		variant := candidate.Variant()
		listings = append(listings, gateway.HostModelListing{
			Primary:           variant.HostModelID(),
			ContextTokenLimit: variant.ContextTokenLimit(),
			OutputTokenLimit:  variant.OutputTokenLimit(),
			ImageInput:        candidate.ImageInput(),
		})
	}
	return gateway.ModelListResult{
		Listings:                     listings,
		ModelCatalogRefreshRequired:  projection.ModelCatalogRefreshRequired(),
		ModelCatalogIdentityConflict: projection.ModelCatalogIdentityConflicts() > 0,
	}, nil
}

func (adapter *gatewayStateCatalogAdapter) ResolveHostModel(
	ctx context.Context,
	host models.HostModelID,
) (gateway.HostModelResolution, app.ModelHostDisposition, error) {
	if host.Validate() != nil {
		return gateway.HostModelResolution{}, app.ModelHostUnknown, errGatewayComposition
	}
	if adapter == nil || adapter.models == nil || ctx == nil {
		return gateway.HostModelResolution{}, app.ModelHostUnknown, errGatewayComposition
	}
	projection, err := adapter.models.ExecuteForChat(ctx)
	if err != nil {
		return gateway.HostModelResolution{}, app.ModelHostUnknown, err
	}
	disposition := projection.ChatHostDisposition(host)
	imageDisposition := projection.ChatUnavailableImageDisposition(host)
	if disposition != app.ModelHostServing {
		return gateway.HostModelResolution{UnavailableImageDisposition: imageDisposition}, disposition, nil
	}
	var selected app.ModelServingVariant
	found := false
	for _, candidate := range projection.Variants() {
		if candidate.Variant().HostModelID() != host {
			continue
		}
		selected = candidate
		found = true
		break
	}
	if !found {
		return gateway.HostModelResolution{}, app.ModelHostUnknown, errGatewayComposition
	}
	variant := selected.Variant()
	executions := selected.Executions()
	if len(executions) == 0 {
		return gateway.HostModelResolution{}, app.ModelHostUnknown, errGatewayComposition
	}
	identity, err := app.NewExecutionModelIdentity(
		executions[0].Account().ProviderID,
		variant,
	)
	if err != nil {
		return gateway.HostModelResolution{}, app.ModelHostUnknown, errGatewayComposition
	}

	available := make([]accounts.Account, 0, len(executions))
	byAccount := make(map[accounts.AccountID]models.ServingVariants, len(executions))
	for _, execution := range executions {
		account := execution.Account()
		if account.ProviderID != identity.ProviderID() {
			return gateway.HostModelResolution{}, app.ModelHostUnknown, errGatewayComposition
		}
		if _, duplicate := byAccount[account.ID]; duplicate {
			return gateway.HostModelResolution{}, app.ModelHostUnknown, errGatewayComposition
		}
		values, err := models.NewServingVariants([]models.ServingVariant{execution.Variant()})
		if err != nil {
			return gateway.HostModelResolution{}, app.ModelHostUnknown, errGatewayComposition
		}
		available = append(available, account)
		byAccount[account.ID] = values
	}
	sort.Slice(available, func(left, right int) bool {
		return available[left].ID.String() < available[right].ID.String()
	})
	accessor := &gatewayVariantAccessor{host: host, byAccount: byAccount}
	return gateway.HostModelResolution{
		Identity:                    identity,
		AccountActionRequired:       projection.ChatAccountActionRequired(host),
		UnavailableImageDisposition: imageDisposition,
		AvailableAccounts:           available,
		Variants:                    accessor,
	}, app.ModelHostServing, nil
}

func (adapter *gatewayStateCatalogAdapter) loadServingProjection(
	ctx context.Context,
) (app.ModelServingProjection, error) {
	if adapter == nil || adapter.models == nil || ctx == nil {
		return app.ModelServingProjection{}, errGatewayComposition
	}
	projection, err := adapter.models.Execute(ctx)
	if err != nil {
		return app.ModelServingProjection{}, errGatewayComposition
	}
	return projection, nil
}

func disposeGatewayStateSnapshot(snapshot *app.StateSnapshot) {
	if snapshot == nil {
		return
	}
	snapshot.Dispose()
}

var (
	_ gateway.GatewayCredentialProvider        = (*gatewayStateCatalogAdapter)(nil)
	_ gateway.ActiveAccountAccessor            = (*gatewayStateCatalogAdapter)(nil)
	_ gateway.HostModelResolver                = (*gatewayStateCatalogAdapter)(nil)
	_ gateway.ModelListResolver                = (*gatewayStateCatalogAdapter)(nil)
	_ gateway.CompatibilityDiagnosticsAccessor = (*gatewayStateCatalogAdapter)(nil)
	_ corerouter.VariantAccessor               = (*gatewayVariantAccessor)(nil)
)
