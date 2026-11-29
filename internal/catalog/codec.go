package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	corecatalog "github.com/abenzerps/w8ro/internal/core/catalog"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	MaxCatalogDocumentBytes   int64 = 16 * 1024 * 1024 // 16 MiB
	MaxOwnerSnapshots         int   = 256
	MaxVariantsPerSnapshot    int   = 1024
	MaxVariantsPerDocument    int   = 4096
	MaxPreconditions          int   = app.MaxCatalogOwnerPreconditions
	MaxDocumentNestingDepth   int   = 16
	MaxDocumentTokenCount     int   = 1048576
	MaxDocumentObjectKeyCount int   = 262144
	MaxObjectKeyLength        int   = 64
	MaxStringTokenLength      int   = 65536
)

var (
	ErrCatalogCorrupt     = errors.New("catalog_corrupt")
	ErrCatalogTooLarge    = errors.New("catalog_too_large")
	ErrCatalogUnavailable = app.ErrCatalogUnavailable
)

type catalogDTO struct {
	SchemaVersion int           `json:"schema_version"`
	Revision      uint64        `json:"revision"`
	Snapshots     []snapshotDTO `json:"snapshots"`
}

type snapshotDTO struct {
	ProviderID           string       `json:"provider_id"`
	AccountID            string       `json:"account_id"`
	AccountKind          string       `json:"account_kind"`
	ScopeKey             string       `json:"scope_key"`
	CredentialGeneration uint64       `json:"credential_generation"`
	FetchedAt            string       `json:"fetched_at"`
	Freshness            string       `json:"freshness"`
	Variants             []variantDTO `json:"variants"`
}

type variantDTO struct {
	HostModelID       string   `json:"host_model_id"`
	ProviderModelID   string   `json:"provider_model_id"`
	ExecutionModelID  string   `json:"execution_model_id"`
	FamilyID          string   `json:"family_id"`
	DisplayName       *string  `json:"display_name"`
	Capabilities      []string `json:"capabilities"`
	ContextTokenLimit *uint64  `json:"context_token_limit"`
	OutputTokenLimit  *uint64  `json:"output_token_limit"`
}

func StrictDecodeCatalog(data []byte) (*corecatalog.Catalog, uint64, error) {
	if int64(len(data)) > MaxCatalogDocumentBytes {
		return nil, 0, ErrCatalogTooLarge
	}
	if len(data) == 0 || !utf8.Valid(data) {
		return nil, 0, ErrCatalogCorrupt
	}
	missingField, err := scanJSONBounds(data)
	if err != nil {
		return nil, 0, err
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var dto catalogDTO
	if err := decoder.Decode(&dto); err != nil {
		return nil, 0, ErrCatalogCorrupt
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, 0, ErrCatalogCorrupt
	}
	if dto.SchemaVersion != 1 {
		return nil, 0, ErrCatalogCorrupt
	}
	if dto.Revision == 0 {
		return nil, 0, ErrCatalogCorrupt
	}
	if dto.Snapshots == nil {
		return nil, 0, ErrCatalogCorrupt
	}
	if len(dto.Snapshots) > MaxOwnerSnapshots {
		return nil, 0, ErrCatalogTooLarge
	}
	if missingField {
		return nil, 0, ErrCatalogCorrupt
	}

	cat := corecatalog.NewCatalog()
	totalVariants := 0
	var lastOwnerKey string
	for index, sDTO := range dto.Snapshots {
		snap, ownerKey, err := decodeCatalogSnapshot(sDTO, lastOwnerKey, index, &totalVariants)
		if err != nil {
			return nil, 0, err
		}
		lastOwnerKey = ownerKey
		if err := cat.Put(snap); err != nil {
			return nil, 0, ErrCatalogCorrupt
		}
	}
	return cat, dto.Revision, nil
}

func decodeCatalogSnapshot(
	sDTO snapshotDTO, lastOwnerKey string, index int, totalVariants *int,
) (corecatalog.Snapshot, string, error) {
	pID, err := accounts.ParseProviderID(sDTO.ProviderID)
	if err != nil {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	aID, err := accounts.ParseAccountID(sDTO.AccountID)
	if err != nil {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	aKind, err := accounts.ParseAccountKind(sDTO.AccountKind)
	if err != nil {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	sKey, err := accounts.ParseScopeKey(sDTO.ScopeKey)
	if err != nil {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	gen, err := accounts.NewGeneration(sDTO.CredentialGeneration)
	if err != nil {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	ts, err := accounts.ParseTimestamp(sDTO.FetchedAt)
	if err != nil {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	fresh := models.Freshness(sDTO.Freshness)
	if err := fresh.Validate(); err != nil {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	owner, err := corecatalog.NewOwner(pID, aID, aKind, sKey)
	if err != nil {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	ownerKey := pID.String() + "\x00" + aID.String() + "\x00" + aKind.String() + "\x00" + sKey.String()
	if index > 0 && ownerKey <= lastOwnerKey {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	if sDTO.Variants == nil {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	if len(sDTO.Variants) > MaxVariantsPerSnapshot {
		return corecatalog.Snapshot{}, "", ErrCatalogTooLarge
	}
	*totalVariants += len(sDTO.Variants)
	if *totalVariants > MaxVariantsPerDocument {
		return corecatalog.Snapshot{}, "", ErrCatalogTooLarge
	}

	servingVariants, err := decodeCatalogVariants(sDTO.Variants, fresh)
	if err != nil {
		return corecatalog.Snapshot{}, "", err
	}
	snap, err := corecatalog.NewSnapshot(owner, gen, ts, fresh, servingVariants)
	if err != nil {
		return corecatalog.Snapshot{}, "", ErrCatalogCorrupt
	}
	return snap, ownerKey, nil
}

func decodeCatalogVariants(dtos []variantDTO, fresh models.Freshness) (models.ServingVariants, error) {
	variantValues := make([]models.ServingVariant, 0, len(dtos))
	var lastVariantKey string
	for index, dto := range dtos {
		variant, variantKey, err := decodeCatalogVariant(dto, fresh, lastVariantKey, index)
		if err != nil {
			return models.ServingVariants{}, err
		}
		lastVariantKey = variantKey
		variantValues = append(variantValues, variant)
	}
	servingVariants, err := models.NewServingVariants(variantValues)
	if err != nil {
		return models.ServingVariants{}, ErrCatalogCorrupt
	}
	return servingVariants, nil
}

func decodeCatalogVariant(
	dto variantDTO, fresh models.Freshness, lastVariantKey string, index int,
) (models.ServingVariant, string, error) {
	hostID, err := models.ParseHostModelID(dto.HostModelID)
	if err != nil {
		return models.ServingVariant{}, "", ErrCatalogCorrupt
	}
	provID, err := models.ParseProviderModelID(dto.ProviderModelID)
	if err != nil {
		return models.ServingVariant{}, "", ErrCatalogCorrupt
	}
	execID, err := models.ParseUpstreamExecutionModelID(dto.ExecutionModelID)
	if err != nil {
		return models.ServingVariant{}, "", ErrCatalogCorrupt
	}
	famID, err := models.ParseFamilyID(dto.FamilyID)
	if err != nil {
		return models.ServingVariant{}, "", ErrCatalogCorrupt
	}
	variantKey := hostID.String() + "\x00" + provID.String() + "\x00" + execID.String()
	if index > 0 && variantKey <= lastVariantKey {
		return models.ServingVariant{}, "", ErrCatalogCorrupt
	}
	input, err := decodeCatalogVariantFacts(dto)
	if err != nil {
		return models.ServingVariant{}, "", err
	}
	input.HostModelID = hostID
	input.ProviderModelID = provID
	input.UpstreamExecutionModelID = execID
	input.FamilyID = famID
	input.Freshness = fresh
	variant, err := models.NewServingVariant(input)
	if err != nil {
		return models.ServingVariant{}, "", ErrCatalogCorrupt
	}
	return variant, variantKey, nil
}

func decodeCatalogVariantFacts(dto variantDTO) (models.ServingVariantInput, error) {
	input := models.ServingVariantInput{
		DisplayName:       models.AbsentDisplayName(),
		ContextTokenLimit: models.AbsentTokenLimit(),
		OutputTokenLimit:  models.AbsentTokenLimit(),
	}
	if dto.DisplayName != nil {
		dn, err := models.ParseDisplayName(*dto.DisplayName)
		if err != nil {
			return models.ServingVariantInput{}, ErrCatalogCorrupt
		}
		input.DisplayName = dn
	}
	if dto.ContextTokenLimit != nil {
		tl, err := models.NewTokenLimit(*dto.ContextTokenLimit)
		if err != nil {
			return models.ServingVariantInput{}, ErrCatalogCorrupt
		}
		input.ContextTokenLimit = tl
	}
	if dto.OutputTokenLimit != nil {
		tl, err := models.NewTokenLimit(*dto.OutputTokenLimit)
		if err != nil {
			return models.ServingVariantInput{}, ErrCatalogCorrupt
		}
		input.OutputTokenLimit = tl
	}
	caps, err := decodeCatalogCapabilities(dto.Capabilities)
	if err != nil {
		return models.ServingVariantInput{}, err
	}
	input.Capabilities = caps
	return input, nil
}

func decodeCatalogCapabilities(values []string) ([]models.Capability, error) {
	if len(values) == 0 {
		return nil, ErrCatalogCorrupt
	}
	caps := make([]models.Capability, 0, len(values))
	hasText := false
	var lastCap string
	for index, value := range values {
		capVal := models.Capability(value)
		if err := capVal.Validate(); err != nil {
			return nil, ErrCatalogCorrupt
		}
		if capVal == models.CapabilityText {
			hasText = true
		}
		if index > 0 && string(capVal) <= lastCap {
			return nil, ErrCatalogCorrupt
		}
		lastCap = string(capVal)
		caps = append(caps, capVal)
	}
	if !hasText {
		return nil, ErrCatalogCorrupt
	}
	return caps, nil
}

func CanonicalEncodeCatalog(cat *corecatalog.Catalog, revision uint64) ([]byte, error) {
	if cat == nil || revision == 0 {
		return nil, fmt.Errorf("invalid encode arguments")
	}

	snapshots := cat.Snapshots()
	if len(snapshots) > MaxOwnerSnapshots {
		return nil, ErrCatalogTooLarge
	}

	snapshotDTOs := make([]snapshotDTO, 0, len(snapshots))
	totalVariants := 0

	for _, snap := range snapshots {
		snapshotValue, variantCount, err := canonicalSnapshotDTO(snap)
		if err != nil {
			return nil, err
		}
		totalVariants += variantCount
		if totalVariants > MaxVariantsPerDocument {
			return nil, ErrCatalogTooLarge
		}
		snapshotDTOs = append(snapshotDTOs, snapshotValue)
	}

	dto := catalogDTO{
		SchemaVersion: 1,
		Revision:      revision,
		Snapshots:     snapshotDTOs,
	}

	buffer := &bytes.Buffer{}
	encoder := json.NewEncoder(buffer)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(dto); err != nil {
		return nil, err
	}

	encoded := buffer.Bytes()
	if int64(len(encoded)) > MaxCatalogDocumentBytes {
		return nil, ErrCatalogTooLarge
	}
	if len(encoded) == 0 {
		return nil, ErrCatalogCorrupt
	}
	return encoded, nil
}

func canonicalSnapshotDTO(snap corecatalog.Snapshot) (snapshotDTO, int, error) {
	if snap.Validate() != nil {
		return snapshotDTO{}, 0, ErrCatalogCorrupt
	}
	owner := snap.Owner()
	variants := snap.Variants().Values()
	if len(variants) > MaxVariantsPerSnapshot {
		return snapshotDTO{}, 0, ErrCatalogTooLarge
	}

	variantDTOs := make([]variantDTO, 0, len(variants))

	for _, v := range variants {
		var dnPtr *string
		if val, ok := v.DisplayName().Value(); ok {
			dnPtr = &val
		}

		var ctxLimitPtr *uint64
		if val, ok := v.ContextTokenLimit().Value(); ok {
			ctxLimitPtr = &val
		}

		var outLimitPtr *uint64
		if val, ok := v.OutputTokenLimit().Value(); ok {
			outLimitPtr = &val
		}

		caps := v.Capabilities()
		capStrs := make([]string, len(caps))
		for i, c := range caps {
			capStrs[i] = string(c)
		}
		sort.Strings(capStrs)

		variantDTOs = append(variantDTOs, variantDTO{
			HostModelID:       v.HostModelID().String(),
			ProviderModelID:   v.ProviderModelID().String(),
			ExecutionModelID:  v.UpstreamExecutionModelID().String(),
			FamilyID:          v.FamilyID().String(),
			DisplayName:       dnPtr,
			Capabilities:      capStrs,
			ContextTokenLimit: ctxLimitPtr,
			OutputTokenLimit:  outLimitPtr,
		})
	}

	return snapshotDTO{
		ProviderID:           owner.ProviderID().String(),
		AccountID:            owner.AccountID().String(),
		AccountKind:          owner.AccountKind().String(),
		ScopeKey:             owner.ScopeKey().String(),
		CredentialGeneration: snap.CredentialGeneration().Uint64(),
		FetchedAt:            snap.FetchedAt().String(),
		Freshness:            string(snap.Freshness()),
		Variants:             variantDTOs,
	}, len(variants), nil
}

type catalogSchemaKind uint8

const (
	catalogSchemaDocument catalogSchemaKind = iota
	catalogSchemaSnapshot
	catalogSchemaVariant
)

type catalogValueKind uint8

const (
	catalogValueScalar catalogValueKind = iota
	catalogValueArray
	catalogValueStringArray
)

type catalogFieldRule struct {
	kind        catalogValueKind
	childSchema catalogSchemaKind
	nullable    bool
}

func catalogSchemaField(schema catalogSchemaKind, key string) (catalogFieldRule, bool) {
	switch schema {
	case catalogSchemaDocument:
		switch key {
		case "schema_version", "revision":
			return catalogFieldRule{kind: catalogValueScalar}, true
		case "snapshots":
			return catalogFieldRule{kind: catalogValueArray, childSchema: catalogSchemaSnapshot}, true
		}
	case catalogSchemaSnapshot:
		switch key {
		case "provider_id", "account_id", "account_kind", "scope_key",
			"credential_generation", "fetched_at", "freshness":
			return catalogFieldRule{kind: catalogValueScalar}, true
		case "variants":
			return catalogFieldRule{kind: catalogValueArray, childSchema: catalogSchemaVariant}, true
		}
	case catalogSchemaVariant:
		switch key {
		case "host_model_id", "provider_model_id", "execution_model_id", "family_id":
			return catalogFieldRule{kind: catalogValueScalar}, true
		case "display_name", "context_token_limit", "output_token_limit":
			return catalogFieldRule{kind: catalogValueScalar, nullable: true}, true
		case "capabilities":
			return catalogFieldRule{kind: catalogValueStringArray}, true
		}
	}
	return catalogFieldRule{}, false
}

func catalogSchemaFieldCount(schema catalogSchemaKind) int {
	switch schema {
	case catalogSchemaDocument:
		return 3
	case catalogSchemaSnapshot:
		return 8
	case catalogSchemaVariant:
		return 8
	default:
		return 0
	}
}

func scanJSONBounds(data []byte) (bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	tokens := 0
	objectKeys := 0
	depth := 0
	missingField := false

	nextToken := func() (json.Token, error) {
		token, err := decoder.Token()
		if err != nil {
			return nil, ErrCatalogCorrupt
		}
		tokens++
		if tokens > MaxDocumentTokenCount {
			return nil, ErrCatalogCorrupt
		}
		return token, nil
	}

	var scanObject func(schema catalogSchemaKind) error
	var scanArray func(childSchema catalogSchemaKind) error
	var scanStringArray func() error
	var scanScalar func(nullable bool) error

	scanScalar = func(nullable bool) error {
		token, err := nextToken()
		if err != nil {
			return err
		}
		switch typed := token.(type) {
		case nil:
			if !nullable {
				return ErrCatalogCorrupt
			}
		case string:
			if len(typed) > MaxStringTokenLength || !utf8.ValidString(typed) {
				return ErrCatalogCorrupt
			}
		case json.Number, bool:
			// valid scalar tokens
		default:
			return ErrCatalogCorrupt
		}
		return nil
	}

	scanStringArray = func() error {
		token, err := nextToken()
		if err != nil {
			return err
		}
		if delim, ok := token.(json.Delim); !ok || delim != '[' {
			return ErrCatalogCorrupt
		}
		depth++
		if depth > MaxDocumentNestingDepth {
			return ErrCatalogCorrupt
		}
		for decoder.More() {
			item, err := nextToken()
			if err != nil {
				return err
			}
			str, ok := item.(string)
			if !ok || len(str) > MaxStringTokenLength || !utf8.ValidString(str) {
				return ErrCatalogCorrupt
			}
		}
		closing, err := nextToken()
		if err != nil || closing != json.Delim(']') {
			return ErrCatalogCorrupt
		}
		depth--
		return nil
	}

	scanArray = func(childSchema catalogSchemaKind) error {
		token, err := nextToken()
		if err != nil {
			return err
		}
		if delim, ok := token.(json.Delim); !ok || delim != '[' {
			return ErrCatalogCorrupt
		}
		depth++
		if depth > MaxDocumentNestingDepth {
			return ErrCatalogCorrupt
		}
		for decoder.More() {
			if err := scanObject(childSchema); err != nil {
				return err
			}
		}
		closing, err := nextToken()
		if err != nil || closing != json.Delim(']') {
			return ErrCatalogCorrupt
		}
		depth--
		return nil
	}

	scanObject = func(schema catalogSchemaKind) error {
		token, err := nextToken()
		if err != nil {
			return err
		}
		if delim, ok := token.(json.Delim); !ok || delim != '{' {
			return ErrCatalogCorrupt
		}
		depth++
		if depth > MaxDocumentNestingDepth {
			return ErrCatalogCorrupt
		}
		seen := make(map[string]struct{}, catalogSchemaFieldCount(schema))
		for decoder.More() {
			keyToken, err := nextToken()
			if err != nil {
				return err
			}
			keyStr, ok := keyToken.(string)
			if !ok || len(keyStr) > MaxObjectKeyLength || !utf8.ValidString(keyStr) {
				return ErrCatalogCorrupt
			}
			objectKeys++
			if objectKeys > MaxDocumentObjectKeyCount {
				return ErrCatalogCorrupt
			}
			if _, exists := seen[keyStr]; exists {
				return ErrCatalogCorrupt
			}
			rule, known := catalogSchemaField(schema, keyStr)
			if !known {
				return ErrCatalogCorrupt
			}
			seen[keyStr] = struct{}{}

			switch rule.kind {
			case catalogValueScalar:
				if err := scanScalar(rule.nullable); err != nil {
					return err
				}
			case catalogValueArray:
				if err := scanArray(rule.childSchema); err != nil {
					return err
				}
			case catalogValueStringArray:
				if err := scanStringArray(); err != nil {
					return err
				}
			default:
				return ErrCatalogCorrupt
			}
		}
		closing, err := nextToken()
		if err != nil || closing != json.Delim('}') {
			return ErrCatalogCorrupt
		}
		depth--
		if len(seen) != catalogSchemaFieldCount(schema) {
			missingField = true
		}
		return nil
	}

	if err := scanObject(catalogSchemaDocument); err != nil {
		return false, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return false, ErrCatalogCorrupt
	}
	return missingField, nil
}
