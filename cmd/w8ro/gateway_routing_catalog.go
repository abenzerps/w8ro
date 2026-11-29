package main

import (
	"context"
	"crypto/sha256"
	"strconv"

	"github.com/abenzerps/w8ro/internal/app"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
	"github.com/abenzerps/w8ro/internal/core/router"
)

// gatewayRoutingCatalog observes validated owner changes without adding any
// durable metadata. An identical external owner commit cannot be distinguished
// from an unrelated document revision and conservatively keeps exclusions.
type gatewayRoutingCatalog struct {
	app.CatalogRepository
	routing *router.Router
}

func (repo *gatewayRoutingCatalog) Load(ctx context.Context) (app.CatalogSnapshot, error) {
	snapshot, err := repo.CatalogRepository.Load(ctx)
	if err == nil {
		repo.observe(snapshot, nil)
	}
	return snapshot, err
}

func (repo *gatewayRoutingCatalog) Commit(ctx context.Context, request app.CatalogCommitRequest) (app.CatalogCommitResult, error) {
	result, err := repo.CatalogRepository.Commit(ctx, request)
	if err == nil && request.Provenance.Kind() == app.CatalogProvenanceAuthoritativeDiscovery {
		owner := request.Snapshot.Owner()
		repo.observe(result.CatalogSnapshot, &owner)
	}
	return result, err
}

func (repo *gatewayRoutingCatalog) observe(snapshot app.CatalogSnapshot, committed *corecatalog.Owner) {
	if snapshot.Validate() != nil || snapshot.Catalog == nil || snapshot.Provenance.Status() != app.CatalogProvenanceDocumentValid {
		return
	}
	for _, ownerSnapshot := range snapshot.Catalog.Snapshots() {
		owner := ownerSnapshot.Owner()
		if committed != nil && !owner.Equal(*committed) {
			continue
		}
		binding, ok := snapshot.Provenance.Binding(owner)
		if !ok || binding.Validate() != nil || ownerSnapshot.Freshness() != models.FreshnessFresh ||
			binding.FetchedAt() != ownerSnapshot.FetchedAt() || binding.CredentialGeneration() != ownerSnapshot.CredentialGeneration() {
			continue
		}
		stamp := sha256.Sum256([]byte(owner.Key() + "\x00" + binding.SemanticRevision().String() + "\x00" +
			strconv.FormatUint(uint64(binding.CredentialGeneration()), 10) + "\x00" + binding.FetchedAt().Time().String() + "\x00" + binding.SnapshotDigest().String()))
		fetchedAt := ownerSnapshot.FetchedAt().Time()
		if committed != nil {
			repo.routing.ApplyCatalogCommitAt(owner.AccountID(), snapshot.Revision, stamp, fetchedAt)
		} else {
			repo.routing.ObserveCatalogOwnerAt(owner.AccountID(), snapshot.Revision, stamp, fetchedAt)
		}
	}
}
