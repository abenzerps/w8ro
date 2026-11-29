package main

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
)

type testModelCatalogSemanticResolver struct {
	revisions map[string]string
	resolves  atomic.Int64
}

func (resolver *testModelCatalogSemanticResolver) ResolveModelCatalogSemanticRevision(
	providerID accounts.ProviderID,
) (app.ModelCatalogSemanticRevision, error) {
	resolver.resolves.Add(1)
	value := "model-catalog-v1"
	if resolver.revisions != nil {
		configured, present := resolver.revisions[providerID.String()]
		if !present {
			return app.ModelCatalogSemanticRevision{}, errors.New("provider_unavailable")
		}
		value = configured
	}
	return app.ParseModelCatalogSemanticRevision(value)
}

func testCatalogSnapshot(
	t *testing.T,
	catalog *corecatalog.Catalog,
) app.CatalogSnapshot {
	t.Helper()
	revision, err := app.ParseModelCatalogSemanticRevision("model-catalog-v1")
	if err != nil {
		t.Fatal(err)
	}
	digest, err := app.ParseCatalogSnapshotDigest("sha256:" + strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	bindings := make([]app.CatalogProvenanceBinding, 0, catalog.Len())
	for _, snapshot := range catalog.Snapshots() {
		binding, bindingErr := app.NewCatalogProvenanceBinding(
			snapshot.Owner(),
			revision,
			snapshot.CredentialGeneration(),
			snapshot.FetchedAt(),
			digest,
		)
		if bindingErr != nil {
			t.Fatal(bindingErr)
		}
		bindings = append(bindings, binding)
	}
	provenance, err := app.NewCatalogProvenance(
		app.CatalogProvenanceDocumentValid,
		bindings,
	)
	if err != nil {
		t.Fatal(err)
	}
	return app.CatalogSnapshot{
		Revision:   1,
		Catalog:    catalog,
		Provenance: provenance,
	}
}

func testModelServingProjection(
	t *testing.T,
	catalog app.CatalogRepository,
	state app.StateRepository,
	semantic app.ModelCatalogSemanticRevisionResolver,
) *app.ModelServingProjectionUseCase {
	t.Helper()
	projection, err := app.NewModelServingProjectionUseCase(catalog, state, semantic)
	if err != nil {
		t.Fatal(err)
	}
	return projection
}
