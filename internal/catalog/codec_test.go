package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

func mustSemanticRevision(t *testing.T) app.ModelCatalogSemanticRevision {
	t.Helper()
	revision, err := app.ParseModelCatalogSemanticRevision("model-catalog-v1")
	if err != nil {
		t.Fatal(err)
	}
	return revision
}

func mustAuthoritativeTransition(t *testing.T) app.CatalogProvenanceTransition {
	t.Helper()
	transition, err := app.NewCatalogAuthoritativeDiscoveryTransition(mustSemanticRevision(t))
	if err != nil {
		t.Fatal(err)
	}
	return transition
}

func mustFailureStaleTransition(t *testing.T) app.CatalogProvenanceTransition {
	t.Helper()
	transition, err := app.NewCatalogFailureStaleCarryTransition(mustSemanticRevision(t))
	if err != nil {
		t.Fatal(err)
	}
	return transition
}

func mustOwner(t *testing.T, provider, account, kind, scope string) corecatalog.Owner {
	t.Helper()
	pID, err := accounts.ParseProviderID(provider)
	if err != nil {
		t.Fatalf("parse provider id failed: %v", err)
	}
	aID, err := accounts.ParseAccountID(account)
	if err != nil {
		t.Fatalf("parse account id failed: %v", err)
	}
	aKind, err := accounts.ParseAccountKind(kind)
	if err != nil {
		t.Fatalf("parse account kind failed: %v", err)
	}
	sKey, err := accounts.ParseScopeKey(scope)
	if err != nil {
		t.Fatalf("parse scope key failed: %v", err)
	}
	owner, err := corecatalog.NewOwner(pID, aID, aKind, sKey)
	if err != nil {
		t.Fatalf("new owner failed: %v", err)
	}
	return owner
}

func mustSnapshot(t *testing.T, owner corecatalog.Owner, modelID string) corecatalog.Snapshot {
	t.Helper()
	hostID, err := models.ParseHostModelID(modelID)
	if err != nil {
		t.Fatalf("parse host model id failed: %v", err)
	}
	provID, err := models.ParseProviderModelID(modelID)
	if err != nil {
		t.Fatalf("parse provider model id failed: %v", err)
	}
	execID, err := models.ParseUpstreamExecutionModelID(modelID)
	if err != nil {
		t.Fatalf("parse upstream model id failed: %v", err)
	}
	famID, err := models.ParseFamilyID("family-a")
	if err != nil {
		t.Fatalf("parse family id failed: %v", err)
	}

	dn, _ := models.ParseDisplayName("Gemini Model")
	cLimit, _ := models.NewTokenLimit(1048576)
	oLimit, _ := models.NewTokenLimit(8192)

	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              hostID,
		ProviderModelID:          provID,
		UpstreamExecutionModelID: execID,
		FamilyID:                 famID,
		DisplayName:              dn,
		Capabilities:             []models.Capability{models.CapabilityText, models.CapabilityThinking},
		ContextTokenLimit:        cLimit,
		OutputTokenLimit:         oLimit,
		Freshness:                models.FreshnessFresh,
	})
	if err != nil {
		t.Fatalf("new serving variant failed: %v", err)
	}

	servingVariants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatalf("new serving variants failed: %v", err)
	}

	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T18:00:00Z")

	snap, err := corecatalog.NewSnapshot(owner, gen, ts, models.FreshnessFresh, servingVariants)
	if err != nil {
		t.Fatalf("new snapshot failed: %v", err)
	}
	return snap
}

func TestCanonicalEncodeAndStrictDecode_RoundTrip(t *testing.T) {
	cat := corecatalog.NewCatalog()
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
	snapA := mustSnapshot(t, ownerA, "gemini-1.5-flash")

	ownerB := mustOwner(t, "google-gemini", "acct-2", "other-kind", "project-x")
	snapB := mustSnapshot(t, ownerB, "gemini-1.5-pro")

	if err := cat.Put(snapA); err != nil {
		t.Fatalf("put snapA failed: %v", err)
	}
	if err := cat.Put(snapB); err != nil {
		t.Fatalf("put snapB failed: %v", err)
	}

	encoded, err := CanonicalEncodeCatalog(cat, 1)
	if err != nil {
		t.Fatalf("encode catalog failed: %v", err)
	}

	// Verify indentation 2 spaces and single LF
	if !bytes.HasSuffix(encoded, []byte("\n")) {
		t.Errorf("expected trailing LF in canonical encoding")
	}
	if bytes.HasSuffix(encoded, []byte("\n\n")) {
		t.Errorf("expected single trailing LF, got multiple")
	}

	decodedCat, rev, err := StrictDecodeCatalog(encoded)
	if err != nil {
		t.Fatalf("strict decode failed: %v", err)
	}

	if rev != 1 {
		t.Errorf("expected revision 1, got %d", rev)
	}
	if decodedCat.Len() != 2 {
		t.Errorf("expected catalog length 2, got %d", decodedCat.Len())
	}
}

func TestStrictDecodeCatalog_Rejections(t *testing.T) {
	tests := []struct {
		name string
		json string
	}{
		{
			name: "unknown field",
			json: `{
  "schema_version": 1,
  "revision": 1,
  "unknown_field": "test",
  "snapshots": []
}`,
		},
		{
			name: "unsupported schema version",
			json: `{
  "schema_version": 2,
  "revision": 1,
  "snapshots": []
}`,
		},
		{
			name: "invalid revision zero",
			json: `{
  "schema_version": 1,
  "revision": 0,
  "snapshots": []
}`,
		},
		{
			name: "missing snapshots array",
			json: `{
  "schema_version": 1,
  "revision": 1
}`,
		},
		{
			name: "null snapshots array",
			json: `{
  "schema_version": 1,
  "revision": 1,
  "snapshots": null
}`,
		},
		{
			name: "unordered snapshots",
			json: `{
  "schema_version": 1,
  "revision": 1,
  "snapshots": [
    {
      "provider_id": "google-gemini",
      "account_id": "acct-2",
      "account_kind": "personal",
      "scope_key": "personal",
      "credential_generation": 1,
      "fetched_at": "2026-07-25T18:00:00Z",
      "freshness": "fresh",
      "variants": []
    },
    {
      "provider_id": "google-gemini",
      "account_id": "acct-1",
      "account_kind": "personal",
      "scope_key": "personal",
      "credential_generation": 1,
      "fetched_at": "2026-07-25T18:00:00Z",
      "freshness": "fresh",
      "variants": []
    }
  ]
}`,
		},
		{
			name: "missing text capability",
			json: `{
  "schema_version": 1,
  "revision": 1,
  "snapshots": [
    {
      "provider_id": "google-gemini",
      "account_id": "acct-1",
      "account_kind": "personal",
      "scope_key": "personal",
      "credential_generation": 1,
      "fetched_at": "2026-07-25T18:00:00Z",
      "freshness": "fresh",
      "variants": [
        {
          "host_model_id": "gemini-1.5-flash",
          "provider_model_id": "gemini-1.5-flash",
          "execution_model_id": "gemini-1.5-flash",
          "family_id": "family-a",
          "display_name": null,
          "capabilities": ["thinking"],
          "context_token_limit": null,
          "output_token_limit": null
        }
      ]
    }
  ]
}`,
		},
		{
			name: "unordered capabilities",
			json: `{
  "schema_version": 1,
  "revision": 1,
  "snapshots": [
    {
      "provider_id": "google-gemini",
      "account_id": "acct-1",
      "account_kind": "personal",
      "scope_key": "personal",
      "credential_generation": 1,
      "fetched_at": "2026-07-25T18:00:00Z",
      "freshness": "fresh",
      "variants": [
        {
          "host_model_id": "gemini-1.5-flash",
          "provider_model_id": "gemini-1.5-flash",
          "execution_model_id": "gemini-1.5-flash",
          "family_id": "family-a",
          "display_name": null,
          "capabilities": ["thinking", "text"],
          "context_token_limit": null,
          "output_token_limit": null
        }
      ]
    }
  ]
}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := StrictDecodeCatalog([]byte(tt.json))
			if err == nil {
				t.Errorf("expected decode error for %s", tt.name)
			}
		})
	}
}

func TestStrictDecodeCatalog_OversizeDocument(t *testing.T) {
	oversize := make([]byte, MaxCatalogDocumentBytes+1)
	_, _, err := StrictDecodeCatalog(oversize)
	if err != ErrCatalogTooLarge {
		t.Errorf("expected ErrCatalogTooLarge, got %v", err)
	}
}

func TestStrictDecodeCatalog_TrailingData(t *testing.T) {
	validJSON := `{
  "schema_version": 1,
  "revision": 1,
  "snapshots": []
} extra_data`
	_, _, err := StrictDecodeCatalog([]byte(validJSON))
	if err != ErrCatalogCorrupt {
		t.Errorf("expected ErrCatalogCorrupt for trailing data, got %v", err)
	}
}

func TestStrictDecodeCatalog_DuplicateObjectKey(t *testing.T) {
	duplicateKeyJSON := `{
  "schema_version": 1,
  "schema_version": 1,
  "revision": 1,
  "snapshots": []
}`
	_, _, err := StrictDecodeCatalog([]byte(duplicateKeyJSON))
	if err != ErrCatalogCorrupt {
		t.Errorf("expected ErrCatalogCorrupt for duplicate key, got %v", err)
	}
}

func TestCanonicalEncodeCatalog_StableOrdering(t *testing.T) {
	cat := corecatalog.NewCatalog()
	ownerB := mustOwner(t, "google-gemini", "acct-2", "other-kind", "project-x")
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")

	mustPut := func(snap corecatalog.Snapshot) {
		if err := cat.Put(snap); err != nil {
			t.Fatalf("put failed: %v", err)
		}
	}

	mustPut(mustSnapshot(t, ownerB, "gemini-1.5-pro"))
	mustPut(mustSnapshot(t, ownerA, "gemini-1.5-flash"))

	encoded, err := CanonicalEncodeCatalog(cat, 5)
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	var dto catalogDTO
	if err := json.Unmarshal(encoded, &dto); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	if len(dto.Snapshots) != 2 {
		t.Fatalf("expected 2 snapshots, got %d", len(dto.Snapshots))
	}

	if dto.Snapshots[0].AccountID != "acct-1" || dto.Snapshots[1].AccountID != "acct-2" {
		t.Errorf("snapshots were not sorted lexicographically!")
	}
}

func TestCanonicalEncodeCatalog_AuthoritativeEmptySnapshot(t *testing.T) {
	cat := corecatalog.NewCatalog()
	ownerA := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")

	emptyVariants, err := models.NewServingVariants(nil)
	if err != nil {
		t.Fatalf("new serving variants failed: %v", err)
	}
	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T18:00:00Z")

	snapEmpty, err := corecatalog.NewSnapshot(ownerA, gen, ts, models.FreshnessFresh, emptyVariants)
	if err != nil {
		t.Fatalf("new snapshot failed: %v", err)
	}

	if err := cat.Put(snapEmpty); err != nil {
		t.Fatalf("put snapEmpty failed: %v", err)
	}

	encoded, err := CanonicalEncodeCatalog(cat, 1)
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	if !strings.Contains(string(encoded), `"variants": []`) {
		t.Errorf("expected variants: [] in canonical encoding, got:\n%s", string(encoded))
	}
}

func TestCanonicalEncodeCatalog_BoundsEnforcement(t *testing.T) {
	t.Run("nil catalog", func(t *testing.T) {
		_, err := CanonicalEncodeCatalog(nil, 1)
		if err == nil {
			t.Errorf("expected error for nil catalog")
		}
	})

	t.Run("zero revision", func(t *testing.T) {
		cat := corecatalog.NewCatalog()
		_, err := CanonicalEncodeCatalog(cat, 0)
		if err == nil {
			t.Errorf("expected error for zero revision")
		}
	})

	t.Run("max owner snapshots boundary", func(t *testing.T) {
		catMax := corecatalog.NewCatalog()
		catExceeded := corecatalog.NewCatalog()

		for i := 0; i <= MaxOwnerSnapshots; i++ {
			acctID := "acct-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
			owner := mustOwner(t, "google-gemini", acctID, "personal", "personal")
			snap := mustSnapshot(t, owner, "gemini-1.5-flash")
			if i < MaxOwnerSnapshots {
				if err := catMax.Put(snap); err != nil {
					t.Fatalf("put failed at index %d: %v", i, err)
				}
			}
			if err := catExceeded.Put(snap); err != nil {
				t.Fatalf("put exceeded failed at index %d: %v", i, err)
			}
		}

		if _, err := CanonicalEncodeCatalog(catMax, 1); err != nil {
			t.Errorf("expected CanonicalEncodeCatalog at MaxOwnerSnapshots (%d) to succeed, got %v", MaxOwnerSnapshots, err)
		}

		if _, err := CanonicalEncodeCatalog(catExceeded, 1); err != ErrCatalogTooLarge {
			t.Errorf("expected ErrCatalogTooLarge at MaxOwnerSnapshots+1 (%d), got %v", MaxOwnerSnapshots+1, err)
		}
	})

	t.Run("max variants per snapshot boundary", func(t *testing.T) {
		owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")
		famID, _ := models.ParseFamilyID("family-a")

		makeVariants := func(count int) models.ServingVariants {
			varList := make([]models.ServingVariant, count)
			for i := 0; i < count; i++ {
				mName := fmt.Sprintf("model-%04d", i)
				hID, _ := models.ParseHostModelID(mName)
				pID, _ := models.ParseProviderModelID(mName)
				eID, _ := models.ParseUpstreamExecutionModelID(mName)
				v, _ := models.NewServingVariant(models.ServingVariantInput{
					HostModelID:              hID,
					ProviderModelID:          pID,
					UpstreamExecutionModelID: eID,
					FamilyID:                 famID,
					DisplayName:              models.AbsentDisplayName(),
					Capabilities:             []models.Capability{models.CapabilityText},
					ContextTokenLimit:        models.AbsentTokenLimit(),
					OutputTokenLimit:         models.AbsentTokenLimit(),
					Freshness:                models.FreshnessFresh,
				})
				varList[i] = v
			}
			sv, err := models.NewServingVariants(varList)
			if err != nil {
				t.Fatalf("failed to create variants: %v", err)
			}
			return sv
		}

		gen, _ := accounts.NewGeneration(1)
		ts, _ := accounts.ParseTimestamp("2026-07-25T18:00:00Z")

		snapMax, err := corecatalog.NewSnapshot(owner, gen, ts, models.FreshnessFresh, makeVariants(MaxVariantsPerSnapshot))
		if err != nil {
			t.Fatalf("new snapshot failed: %v", err)
		}
		catMax := corecatalog.NewCatalog()
		_ = catMax.Put(snapMax)

		if _, err := CanonicalEncodeCatalog(catMax, 1); err != nil {
			t.Errorf("expected CanonicalEncodeCatalog at MaxVariantsPerSnapshot (%d) to succeed, got %v", MaxVariantsPerSnapshot, err)
		}

		// Make snapshot exceeding MaxVariantsPerSnapshot
		vExceeded := make([]models.ServingVariant, MaxVariantsPerSnapshot+1)
		for i := 0; i <= MaxVariantsPerSnapshot; i++ {
			mName := fmt.Sprintf("model-%04d", i)
			hID, _ := models.ParseHostModelID(mName)
			pID, _ := models.ParseProviderModelID(mName)
			eID, _ := models.ParseUpstreamExecutionModelID(mName)
			v, _ := models.NewServingVariant(models.ServingVariantInput{
				HostModelID:              hID,
				ProviderModelID:          pID,
				UpstreamExecutionModelID: eID,
				FamilyID:                 famID,
				DisplayName:              models.AbsentDisplayName(),
				Capabilities:             []models.Capability{models.CapabilityText},
				ContextTokenLimit:        models.AbsentTokenLimit(),
				OutputTokenLimit:         models.AbsentTokenLimit(),
				Freshness:                models.FreshnessFresh,
			})
			vExceeded[i] = v
		}
		svExceeded, _ := models.NewServingVariants(vExceeded)
		snapExceeded, _ := corecatalog.NewSnapshot(owner, gen, ts, models.FreshnessFresh, svExceeded)
		catExceeded := corecatalog.NewCatalog()
		_ = catExceeded.Put(snapExceeded)

		if _, err := CanonicalEncodeCatalog(catExceeded, 1); err != ErrCatalogTooLarge {
			t.Errorf("expected ErrCatalogTooLarge at MaxVariantsPerSnapshot+1 (%d), got %v", MaxVariantsPerSnapshot+1, err)
		}
	})

	t.Run("max total variants per document boundary", func(t *testing.T) {
		catMax := corecatalog.NewCatalog()
		gen, _ := accounts.NewGeneration(1)
		ts, _ := accounts.ParseTimestamp("2026-07-25T18:00:00Z")
		famID, _ := models.ParseFamilyID("family-a")

		// 4 snapshots with 1024 variants each = 4096 variants (MaxVariantsPerDocument)
		for sIdx := 0; sIdx < 4; sIdx++ {
			acctID := fmt.Sprintf("acct-%02d", sIdx)
			owner := mustOwner(t, "google-gemini", acctID, "personal", "personal")
			vList := make([]models.ServingVariant, 1024)
			for vIdx := 0; vIdx < 1024; vIdx++ {
				mName := fmt.Sprintf("model-%04d", vIdx)
				hID, _ := models.ParseHostModelID(mName)
				pID, _ := models.ParseProviderModelID(mName)
				eID, _ := models.ParseUpstreamExecutionModelID(mName)
				v, _ := models.NewServingVariant(models.ServingVariantInput{
					HostModelID:              hID,
					ProviderModelID:          pID,
					UpstreamExecutionModelID: eID,
					FamilyID:                 famID,
					DisplayName:              models.AbsentDisplayName(),
					Capabilities:             []models.Capability{models.CapabilityText},
					ContextTokenLimit:        models.AbsentTokenLimit(),
					OutputTokenLimit:         models.AbsentTokenLimit(),
					Freshness:                models.FreshnessFresh,
				})
				vList[vIdx] = v
			}
			sv, _ := models.NewServingVariants(vList)
			snap, _ := corecatalog.NewSnapshot(owner, gen, ts, models.FreshnessFresh, sv)
			_ = catMax.Put(snap)
		}

		if _, err := CanonicalEncodeCatalog(catMax, 1); err != nil {
			t.Errorf("expected CanonicalEncodeCatalog at MaxVariantsPerDocument (%d) to succeed, got %v", MaxVariantsPerDocument, err)
		}

		// Add 5th snapshot with 1 variant = 4097 variants
		owner5 := mustOwner(t, "google-gemini", "acct-04", "personal", "personal")
		hID, _ := models.ParseHostModelID("model-extra")
		pID, _ := models.ParseProviderModelID("model-extra")
		eID, _ := models.ParseUpstreamExecutionModelID("model-extra")
		vExtra, _ := models.NewServingVariant(models.ServingVariantInput{
			HostModelID:              hID,
			ProviderModelID:          pID,
			UpstreamExecutionModelID: eID,
			FamilyID:                 famID,
			DisplayName:              models.AbsentDisplayName(),
			Capabilities:             []models.Capability{models.CapabilityText},
			ContextTokenLimit:        models.AbsentTokenLimit(),
			OutputTokenLimit:         models.AbsentTokenLimit(),
			Freshness:                models.FreshnessFresh,
		})
		sv5, _ := models.NewServingVariants([]models.ServingVariant{vExtra})
		snap5, _ := corecatalog.NewSnapshot(owner5, gen, ts, models.FreshnessFresh, sv5)

		catExceeded := corecatalog.NewCatalog()
		for _, s := range catMax.Snapshots() {
			_ = catExceeded.Put(s)
		}
		_ = catExceeded.Put(snap5)

		if _, err := CanonicalEncodeCatalog(catExceeded, 1); err != ErrCatalogTooLarge {
			t.Errorf("expected ErrCatalogTooLarge at MaxVariantsPerDocument+1 (%d), got %v", MaxVariantsPerDocument+1, err)
		}
	})

	t.Run("max document bytes boundary decode", func(t *testing.T) {
		oversize := make([]byte, MaxCatalogDocumentBytes+1)
		_, _, err := StrictDecodeCatalog(oversize)
		if err != ErrCatalogTooLarge {
			t.Errorf("expected ErrCatalogTooLarge for data len MaxCatalogDocumentBytes+1 (%d), got %v", MaxCatalogDocumentBytes+1, err)
		}

		atLimit := make([]byte, MaxCatalogDocumentBytes)
		_, _, err = StrictDecodeCatalog(atLimit)
		if err != ErrCatalogCorrupt { // at limit, empty/corrupt json returns ErrCatalogCorrupt, not TooLarge
			t.Errorf("expected ErrCatalogCorrupt for corrupt data at limit, got %v", err)
		}
	})
}

func TestCanonicalEncodeAndStrictDecode_StaleSnapshot_RoundTrip(t *testing.T) {
	cat := corecatalog.NewCatalog()
	owner := mustOwner(t, "google-gemini", "acct-1", "personal", "personal")

	hostID, _ := models.ParseHostModelID("gemini-1.5-flash")
	provID, _ := models.ParseProviderModelID("gemini-1.5-flash")
	execID, _ := models.ParseUpstreamExecutionModelID("gemini-1.5-flash")
	famID, _ := models.ParseFamilyID("family-a")

	staleVariant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              hostID,
		ProviderModelID:          provID,
		UpstreamExecutionModelID: execID,
		FamilyID:                 famID,
		DisplayName:              models.AbsentDisplayName(),
		Capabilities:             []models.Capability{models.CapabilityText},
		ContextTokenLimit:        models.AbsentTokenLimit(),
		OutputTokenLimit:         models.AbsentTokenLimit(),
		Freshness:                models.FreshnessStale,
	})
	if err != nil {
		t.Fatalf("new serving variant failed: %v", err)
	}

	staleVariants, err := models.NewServingVariants([]models.ServingVariant{staleVariant})
	if err != nil {
		t.Fatalf("new serving variants failed: %v", err)
	}

	gen, _ := accounts.NewGeneration(1)
	ts, _ := accounts.ParseTimestamp("2026-07-25T18:00:00Z")

	staleSnap, err := corecatalog.NewSnapshot(owner, gen, ts, models.FreshnessStale, staleVariants)
	if err != nil {
		t.Fatalf("new snapshot failed: %v", err)
	}

	if err := cat.Put(staleSnap); err != nil {
		t.Fatalf("put staleSnap failed: %v", err)
	}

	encoded, err := CanonicalEncodeCatalog(cat, 1)
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	decodedCat, rev, err := StrictDecodeCatalog(encoded)
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}

	if rev != 1 {
		t.Errorf("expected revision 1, got %d", rev)
	}

	gotSnap, ok, err := decodedCat.Get(owner)
	if err != nil || !ok {
		t.Fatalf("Get owner failed: ok=%v, err=%v", ok, err)
	}

	if gotSnap.Freshness() != models.FreshnessStale {
		t.Errorf("expected snapshot freshness stale, got %v", gotSnap.Freshness())
	}

	gotVars := gotSnap.Variants().Values()
	if len(gotVars) != 1 || gotVars[0].Freshness() != models.FreshnessStale {
		t.Errorf("expected variant freshness stale, got %v", gotVars[0].Freshness())
	}
}
