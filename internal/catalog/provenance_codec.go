package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
)

const (
	MaxCatalogProvenanceDocumentBytes   int64 = 1024 * 1024
	MaxCatalogProvenanceBindings        int   = 256
	MaxProvenanceDocumentNestingDepth   int   = 8
	MaxProvenanceDocumentTokenCount     int   = 16_384
	MaxProvenanceDocumentObjectKeyCount int   = 4_096
	MaxProvenanceObjectKeyLength        int   = 64
	MaxProvenanceStringTokenLength      int   = 65_536
)

var (
	ErrCatalogProvenanceCorrupt     = errors.New("catalog_provenance_corrupt")
	ErrCatalogProvenanceTooLarge    = errors.New("catalog_provenance_too_large")
	ErrCatalogProvenanceUnsupported = errors.New("catalog_provenance_unsupported")
)

type catalogProvenanceDTO struct {
	SchemaVersion *int                          `json:"schema_version"`
	Bindings      []catalogProvenanceBindingDTO `json:"bindings"`
}

type catalogProvenanceBindingDTO struct {
	ProviderID           string `json:"provider_id"`
	AccountID            string `json:"account_id"`
	AccountKind          string `json:"account_kind"`
	ScopeKey             string `json:"scope_key"`
	SemanticRevision     string `json:"semantic_revision"`
	CredentialGeneration uint64 `json:"credential_generation"`
	FetchedAt            string `json:"fetched_at"`
	SnapshotDigest       string `json:"snapshot_digest"`
}

func StrictDecodeCatalogProvenance(data []byte) (app.CatalogProvenance, error) {
	if int64(len(data)) > MaxCatalogProvenanceDocumentBytes {
		return app.CatalogProvenance{}, ErrCatalogProvenanceTooLarge
	}
	if len(data) == 0 || !utf8.Valid(data) {
		return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
	}
	if err := scanProvenanceJSONBounds(data); err != nil {
		return app.CatalogProvenance{}, err
	}
	version, err := decodeCatalogProvenanceVersion(data)
	if err != nil {
		return app.CatalogProvenance{}, err
	}
	if version != 1 {
		return app.CatalogProvenance{}, ErrCatalogProvenanceUnsupported
	}
	missingField, err := validateProvenanceV1Schema(data)
	if err != nil {
		return app.CatalogProvenance{}, err
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var dto catalogProvenanceDTO
	if err := decoder.Decode(&dto); err != nil {
		return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
	}
	if err := expectJSONEOF(decoder); err != nil {
		return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
	}
	if dto.SchemaVersion == nil {
		return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
	}
	if *dto.SchemaVersion != version {
		return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
	}
	if dto.Bindings == nil {
		return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
	}
	if len(dto.Bindings) > MaxCatalogProvenanceBindings {
		return app.CatalogProvenance{}, ErrCatalogProvenanceTooLarge
	}
	if missingField {
		return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
	}

	bindings := make([]app.CatalogProvenanceBinding, 0, len(dto.Bindings))
	lastOwnerKey := ""
	for index, encoded := range dto.Bindings {
		providerID, err := accounts.ParseProviderID(encoded.ProviderID)
		if err != nil {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		accountID, err := accounts.ParseAccountID(encoded.AccountID)
		if err != nil {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		accountKind, err := accounts.ParseAccountKind(encoded.AccountKind)
		if err != nil {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		scopeKey, err := accounts.ParseScopeKey(encoded.ScopeKey)
		if err != nil {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		owner, err := corecatalog.NewOwner(providerID, accountID, accountKind, scopeKey)
		if err != nil {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		if index > 0 && owner.Key() <= lastOwnerKey {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		lastOwnerKey = owner.Key()

		semanticRevision, err := app.ParseModelCatalogSemanticRevision(encoded.SemanticRevision)
		if err != nil {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		generation, err := accounts.NewGeneration(encoded.CredentialGeneration)
		if err != nil {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		fetchedAt, err := accounts.ParseTimestamp(encoded.FetchedAt)
		if err != nil {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		digest, err := app.ParseCatalogSnapshotDigest(encoded.SnapshotDigest)
		if err != nil {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		binding, err := app.NewCatalogProvenanceBinding(
			owner,
			semanticRevision,
			generation,
			fetchedAt,
			digest,
		)
		if err != nil {
			return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
		}
		bindings = append(bindings, binding)
	}

	provenance, err := app.NewCatalogProvenance(app.CatalogProvenanceDocumentValid, bindings)
	if err != nil {
		return app.CatalogProvenance{}, ErrCatalogProvenanceCorrupt
	}
	return provenance, nil
}

func decodeCatalogProvenanceVersion(data []byte) (int, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return 0, ErrCatalogProvenanceCorrupt
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return 0, ErrCatalogProvenanceCorrupt
	}
	foundVersion := false
	version := 0
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return 0, ErrCatalogProvenanceCorrupt
		}
		key, ok := keyToken.(string)
		if !ok {
			return 0, ErrCatalogProvenanceCorrupt
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return 0, ErrCatalogProvenanceCorrupt
		}
		if key != "schema_version" {
			continue
		}
		if foundVersion || len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return 0, ErrCatalogProvenanceCorrupt
		}
		valDecoder := json.NewDecoder(bytes.NewReader(raw))
		var parsed int
		if err := valDecoder.Decode(&parsed); err != nil || expectJSONEOF(valDecoder) != nil {
			return 0, ErrCatalogProvenanceCorrupt
		}
		version = parsed
		foundVersion = true
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return 0, ErrCatalogProvenanceCorrupt
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return 0, ErrCatalogProvenanceCorrupt
	}
	if !foundVersion {
		return 0, ErrCatalogProvenanceCorrupt
	}
	return version, nil
}

func validateProvenanceV1Schema(data []byte) (bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return false, ErrCatalogProvenanceCorrupt
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return false, ErrCatalogProvenanceCorrupt
	}
	missingField := false
	rootSeen := make(map[string]struct{}, 2)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return false, ErrCatalogProvenanceCorrupt
		}
		key, ok := keyToken.(string)
		if !ok {
			return false, ErrCatalogProvenanceCorrupt
		}
		if _, dup := rootSeen[key]; dup {
			return false, ErrCatalogProvenanceCorrupt
		}
		switch key {
		case "schema_version":
			val, err := decoder.Token()
			if err != nil {
				return false, ErrCatalogProvenanceCorrupt
			}
			if _, ok := val.(json.Number); !ok {
				return false, ErrCatalogProvenanceCorrupt
			}
		case "bindings":
			bindingsMissing, err := scanProvenanceV1Bindings(decoder)
			if err != nil {
				return false, err
			}
			if bindingsMissing {
				missingField = true
			}
		default:
			return false, ErrCatalogProvenanceCorrupt
		}
		rootSeen[key] = struct{}{}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return false, ErrCatalogProvenanceCorrupt
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return false, ErrCatalogProvenanceCorrupt
	}
	if len(rootSeen) != 2 {
		missingField = true
	}
	return missingField, nil
}

func scanProvenanceV1Bindings(decoder *json.Decoder) (bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return false, ErrCatalogProvenanceCorrupt
	}
	if delim, ok := token.(json.Delim); !ok || delim != '[' {
		return false, ErrCatalogProvenanceCorrupt
	}
	missingField := false
	for decoder.More() {
		bindingMissing, err := scanProvenanceV1Binding(decoder)
		if err != nil {
			return false, err
		}
		if bindingMissing {
			missingField = true
		}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim(']') {
		return false, ErrCatalogProvenanceCorrupt
	}
	return missingField, nil
}

func scanProvenanceV1Binding(decoder *json.Decoder) (bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return false, ErrCatalogProvenanceCorrupt
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return false, ErrCatalogProvenanceCorrupt
	}
	seen := make(map[string]struct{}, 8)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return false, ErrCatalogProvenanceCorrupt
		}
		key, ok := keyToken.(string)
		if !ok {
			return false, ErrCatalogProvenanceCorrupt
		}
		if _, dup := seen[key]; dup {
			return false, ErrCatalogProvenanceCorrupt
		}
		switch key {
		case "provider_id", "account_id", "account_kind", "scope_key",
			"semantic_revision", "credential_generation", "fetched_at", "snapshot_digest":
			val, err := decoder.Token()
			if err != nil {
				return false, ErrCatalogProvenanceCorrupt
			}
			switch val.(type) {
			case string, json.Number:
				// valid non-null scalar
			default:
				return false, ErrCatalogProvenanceCorrupt
			}
		default:
			return false, ErrCatalogProvenanceCorrupt
		}
		seen[key] = struct{}{}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return false, ErrCatalogProvenanceCorrupt
	}
	return len(seen) != 8, nil
}

func CanonicalEncodeCatalogProvenance(provenance app.CatalogProvenance) ([]byte, error) {
	if provenance.Validate() != nil || provenance.Status() != app.CatalogProvenanceDocumentValid {
		return nil, ErrCatalogProvenanceCorrupt
	}
	bindings := provenance.Bindings()
	if len(bindings) > MaxCatalogProvenanceBindings {
		return nil, ErrCatalogProvenanceTooLarge
	}

	encodedBindings := make([]catalogProvenanceBindingDTO, 0, len(bindings))
	for _, binding := range bindings {
		owner := binding.Owner()
		encodedBindings = append(encodedBindings, catalogProvenanceBindingDTO{
			ProviderID:           owner.ProviderID().String(),
			AccountID:            owner.AccountID().String(),
			AccountKind:          owner.AccountKind().String(),
			ScopeKey:             owner.ScopeKey().String(),
			SemanticRevision:     binding.SemanticRevision().String(),
			CredentialGeneration: binding.CredentialGeneration().Uint64(),
			FetchedAt:            binding.FetchedAt().String(),
			SnapshotDigest:       binding.SnapshotDigest().String(),
		})
	}

	schemaVersion := 1
	dto := catalogProvenanceDTO{
		SchemaVersion: &schemaVersion,
		Bindings:      encodedBindings,
	}
	buffer := &bytes.Buffer{}
	encoder := json.NewEncoder(buffer)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(dto); err != nil {
		return nil, ErrCatalogProvenanceCorrupt
	}
	encoded := buffer.Bytes()
	if int64(len(encoded)) > MaxCatalogProvenanceDocumentBytes {
		return nil, ErrCatalogProvenanceTooLarge
	}
	if len(encoded) == 0 {
		return nil, ErrCatalogProvenanceCorrupt
	}
	return encoded, nil
}

func CanonicalCatalogSnapshotDigest(snapshot corecatalog.Snapshot) (app.CatalogSnapshotDigest, error) {
	dto, _, err := canonicalSnapshotDTO(snapshot)
	if err != nil {
		return app.CatalogSnapshotDigest{}, err
	}
	buffer := &bytes.Buffer{}
	encoder := json.NewEncoder(buffer)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(dto); err != nil {
		return app.CatalogSnapshotDigest{}, ErrCatalogProvenanceCorrupt
	}
	digestBytes := sha256.Sum256(buffer.Bytes())
	return app.ParseCatalogSnapshotDigest("sha256:" + hex.EncodeToString(digestBytes[:]))
}

func provenanceBindingForSnapshot(
	snapshot corecatalog.Snapshot,
	semanticRevision app.ModelCatalogSemanticRevision,
) (app.CatalogProvenanceBinding, error) {
	digest, err := CanonicalCatalogSnapshotDigest(snapshot)
	if err != nil {
		return app.CatalogProvenanceBinding{}, err
	}
	return app.NewCatalogProvenanceBinding(
		snapshot.Owner(),
		semanticRevision,
		snapshot.CredentialGeneration(),
		snapshot.FetchedAt(),
		digest,
	)
}

func provenanceBindingMatchesSnapshot(
	binding app.CatalogProvenanceBinding,
	snapshot corecatalog.Snapshot,
) bool {
	if binding.Validate() != nil || snapshot.Validate() != nil ||
		!binding.Owner().Equal(snapshot.Owner()) ||
		binding.CredentialGeneration() != snapshot.CredentialGeneration() ||
		binding.FetchedAt() != snapshot.FetchedAt() {
		return false
	}
	digest, err := CanonicalCatalogSnapshotDigest(snapshot)
	return err == nil && binding.SnapshotDigest() == digest
}

func expectJSONEOF(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return ErrCatalogProvenanceCorrupt
	}
	return nil
}

func scanProvenanceJSONBounds(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	tokens := 0
	objectKeys := 0
	depth := 0

	var scanValue func() error
	scanValue = func() error {
		token, err := decoder.Token()
		if err != nil {
			return ErrCatalogProvenanceCorrupt
		}
		tokens++
		if tokens > MaxProvenanceDocumentTokenCount {
			return ErrCatalogProvenanceTooLarge
		}

		switch typed := token.(type) {
		case json.Delim:
			switch typed {
			case '{':
				depth++
				if depth > MaxProvenanceDocumentNestingDepth {
					return ErrCatalogProvenanceTooLarge
				}
				seen := make(map[string]struct{})
				for decoder.More() {
					keyToken, err := decoder.Token()
					if err != nil {
						return ErrCatalogProvenanceCorrupt
					}
					tokens++
					if tokens > MaxProvenanceDocumentTokenCount {
						return ErrCatalogProvenanceTooLarge
					}
					key, ok := keyToken.(string)
					if !ok || !utf8.ValidString(key) {
						return ErrCatalogProvenanceCorrupt
					}
					if len(key) > MaxProvenanceObjectKeyLength {
						return ErrCatalogProvenanceTooLarge
					}
					objectKeys++
					if objectKeys > MaxProvenanceDocumentObjectKeyCount {
						return ErrCatalogProvenanceTooLarge
					}
					if _, duplicate := seen[key]; duplicate {
						return ErrCatalogProvenanceCorrupt
					}
					seen[key] = struct{}{}
					if err := scanValue(); err != nil {
						return err
					}
				}
				closing, err := decoder.Token()
				if err != nil || closing != json.Delim('}') {
					return ErrCatalogProvenanceCorrupt
				}
				tokens++
				if tokens > MaxProvenanceDocumentTokenCount {
					return ErrCatalogProvenanceTooLarge
				}
				depth--
			case '[':
				depth++
				if depth > MaxProvenanceDocumentNestingDepth {
					return ErrCatalogProvenanceTooLarge
				}
				for decoder.More() {
					if err := scanValue(); err != nil {
						return err
					}
				}
				closing, err := decoder.Token()
				if err != nil || closing != json.Delim(']') {
					return ErrCatalogProvenanceCorrupt
				}
				tokens++
				if tokens > MaxProvenanceDocumentTokenCount {
					return ErrCatalogProvenanceTooLarge
				}
				depth--
			default:
				return ErrCatalogProvenanceCorrupt
			}
		case string:
			if len(typed) > MaxProvenanceStringTokenLength || !utf8.ValidString(typed) {
				return ErrCatalogProvenanceTooLarge
			}
		case float64, bool, nil:
		default:
			return ErrCatalogProvenanceCorrupt
		}
		return nil
	}

	if err := scanValue(); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return ErrCatalogProvenanceCorrupt
	}
	return nil
}
