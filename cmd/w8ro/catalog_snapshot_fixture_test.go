package main

import (
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func evidenceGatewayCatalogSnapshot(
	t *testing.T,
	accountID accounts.AccountID,
	withModels bool,
) app.CatalogSnapshot {
	t.Helper()
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	owner, err := corecatalog.NewOwner(
		providerID,
		accountID,
		kind,
		scope,
	)
	if err != nil {
		t.Fatal(err)
	}
	var variants models.ServingVariants
	if withModels {
		host, _ := models.ParseHostModelID("gemini-primary")
		providerModel, _ := models.ParseProviderModelID("gemini-primary")
		upstream, _ := models.ParseUpstreamExecutionModelID("gemini-primary")
		family, _ := models.ParseFamilyID("gemini")
		display, _ := models.ParseDisplayName("Gemini Primary")
		variant, variantErr := models.NewServingVariant(models.ServingVariantInput{
			HostModelID: host, ProviderModelID: providerModel,
			UpstreamExecutionModelID: upstream, FamilyID: family,
			DisplayName:       display,
			Capabilities:      []models.Capability{models.CapabilityText},
			ContextTokenLimit: models.AbsentTokenLimit(),
			OutputTokenLimit:  models.AbsentTokenLimit(),
			Freshness:         models.FreshnessFresh,
		})
		if variantErr != nil {
			t.Fatal(variantErr)
		}
		variants, err = models.NewServingVariants([]models.ServingVariant{variant})
	} else {
		variants, err = models.NewServingVariants(nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	generation, _ := accounts.NewGeneration(1)
	timestamp, _ := accounts.ParseTimestamp(
		time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
	)
	snapshot, err := corecatalog.NewSnapshot(
		owner,
		generation,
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
