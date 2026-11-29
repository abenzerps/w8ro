package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	MaxQuotaDocumentBytes      int64 = 4 * 1024 * 1024 // 4 MiB
	MaxQuotaOwners             int   = 256
	MaxQuotaBucketsPerOwner    int   = 64
	MaxQuotaBucketRows         int   = 4096
	MaxQuotaOwnerPreconditions int   = app.MaxQuotaOwnerPreconditions
	MaxQuotaDepth              int   = 16
	MaxQuotaTokenCount         int   = 262144
	MaxQuotaObjectKeyCount     int   = 65536
	MaxQuotaObjectKeyLength    int   = 64
	MaxQuotaStringTokenLength  int   = 65536
)

var (
	ErrQuotaCorrupt     = app.ErrQuotaUnavailable
	ErrQuotaTooLarge    = app.ErrQuotaUnavailable
	ErrQuotaUnavailable = app.ErrQuotaUnavailable
)

type quotaDTO struct {
	SchemaVersion int        `json:"schema_version"`
	Revision      uint64     `json:"revision"`
	Owners        []ownerDTO `json:"owners"`
}

type ownerDTO struct {
	ProviderID           string      `json:"provider_id"`
	AccountID            string      `json:"account_id"`
	CredentialGeneration uint64      `json:"credential_generation"`
	CapturedAt           string      `json:"captured_at"`
	Freshness            string      `json:"freshness"`
	Buckets              []bucketDTO `json:"buckets"`
}

type bucketDTO struct {
	BucketID        string          `json:"bucket_id"`
	Window          *string         `json:"window"`
	GroupLabel      *string         `json:"group_label"`
	GroupOrdinal    json.RawMessage `json:"group_ordinal"`
	BucketLabel     *string         `json:"bucket_label"`
	RemainingMicros *int64          `json:"remaining_micros"`
	ResetAt         *string         `json:"reset_at"`
}

func StrictDecodeQuota(data []byte) (app.QuotaSnapshot, error) {
	if int64(len(data)) > MaxQuotaDocumentBytes {
		return app.QuotaSnapshot{}, ErrQuotaTooLarge
	}
	if len(data) == 0 || !utf8.Valid(data) {
		return app.QuotaSnapshot{}, ErrQuotaCorrupt
	}
	if err := scanJSONBounds(data); err != nil {
		return app.QuotaSnapshot{}, err
	}
	var dto quotaDTO
	if err := strictDecodeJSON(data, &dto); err != nil ||
		dto.SchemaVersion != 3 || dto.Revision == 0 || dto.Owners == nil {
		return app.QuotaSnapshot{}, ErrQuotaCorrupt
	}
	return decodeQuotaDTO(dto)
}

func decodeQuotaDTO(dto quotaDTO) (app.QuotaSnapshot, error) {
	if dto.SchemaVersion != 3 || dto.Revision == 0 || dto.Owners == nil {
		return app.QuotaSnapshot{}, ErrQuotaCorrupt
	}
	if len(dto.Owners) > MaxQuotaOwners {
		return app.QuotaSnapshot{}, ErrQuotaTooLarge
	}
	totalBuckets := 0
	owners := make([]app.QuotaOwnerEnvelope, 0, len(dto.Owners))
	var lastOwnerKey string
	for index, oDTO := range dto.Owners {
		pID, err := accounts.ParseProviderID(oDTO.ProviderID)
		if err != nil {
			return app.QuotaSnapshot{}, ErrQuotaCorrupt
		}
		aID, err := accounts.ParseAccountID(oDTO.AccountID)
		if err != nil {
			return app.QuotaSnapshot{}, ErrQuotaCorrupt
		}
		gen, err := accounts.NewGeneration(oDTO.CredentialGeneration)
		if err != nil {
			return app.QuotaSnapshot{}, ErrQuotaCorrupt
		}
		ts, err := accounts.ParseTimestamp(oDTO.CapturedAt)
		if err != nil {
			return app.QuotaSnapshot{}, ErrQuotaCorrupt
		}
		fresh := models.Freshness(oDTO.Freshness)
		if err := fresh.Validate(); err != nil {
			return app.QuotaSnapshot{}, ErrQuotaCorrupt
		}
		ownerKey := pID.String() + "\x00" + aID.String()
		if index > 0 && ownerKey <= lastOwnerKey {
			return app.QuotaSnapshot{}, ErrQuotaCorrupt
		}
		lastOwnerKey = ownerKey
		if oDTO.Buckets == nil {
			return app.QuotaSnapshot{}, ErrQuotaCorrupt
		}
		if len(oDTO.Buckets) > MaxQuotaBucketsPerOwner {
			return app.QuotaSnapshot{}, ErrQuotaTooLarge
		}
		totalBuckets += len(oDTO.Buckets)
		if totalBuckets > MaxQuotaBucketRows {
			return app.QuotaSnapshot{}, ErrQuotaTooLarge
		}
		buckets := make([]app.QuotaBucketRow, 0, len(oDTO.Buckets))
		var lastBucketKey string
		for bucketIndex, bDTO := range oDTO.Buckets {
			bucketID, err := models.ParseQuotaBucketID(bDTO.BucketID)
			if err != nil {
				return app.QuotaSnapshot{}, ErrQuotaCorrupt
			}
			if bucketIndex > 0 && bucketID.String() <= lastBucketKey {
				return app.QuotaSnapshot{}, ErrQuotaCorrupt
			}
			lastBucketKey = bucketID.String()
			window, err := decodeQuotaWindow(bDTO.Window)
			if err != nil {
				return app.QuotaSnapshot{}, ErrQuotaCorrupt
			}
			groupLabel, err := decodeQuotaLabel(bDTO.GroupLabel)
			if err != nil {
				return app.QuotaSnapshot{}, ErrQuotaCorrupt
			}
			groupOrdinal, err := decodeQuotaGroupOrdinal(bDTO.GroupOrdinal)
			if err != nil {
				return app.QuotaSnapshot{}, ErrQuotaCorrupt
			}
			bucketLabel, err := decodeQuotaLabel(bDTO.BucketLabel)
			if err != nil {
				return app.QuotaSnapshot{}, ErrQuotaCorrupt
			}
			if bDTO.RemainingMicros == nil && bDTO.ResetAt == nil {
				return app.QuotaSnapshot{}, ErrQuotaCorrupt
			}
			var micros *int64
			if bDTO.RemainingMicros != nil {
				value := *bDTO.RemainingMicros
				if value < 0 || value > 1_000_000 {
					return app.QuotaSnapshot{}, ErrQuotaCorrupt
				}
				micros = &value
			}
			var resetAt *accounts.Timestamp
			if bDTO.ResetAt != nil {
				value, err := accounts.ParseTimestamp(*bDTO.ResetAt)
				if err != nil {
					return app.QuotaSnapshot{}, ErrQuotaCorrupt
				}
				resetAt = &value
			}
			buckets = append(buckets, app.QuotaBucketRow{
				BucketID:        bucketID,
				Window:          window,
				GroupLabel:      groupLabel,
				GroupOrdinal:    groupOrdinal,
				BucketLabel:     bucketLabel,
				RemainingMicros: micros,
				ResetAt:         resetAt,
			})
		}
		owners = append(owners, app.QuotaOwnerEnvelope{
			ProviderID:           pID,
			AccountID:            aID,
			CredentialGeneration: gen,
			CapturedAt:           ts,
			Freshness:            fresh,
			Buckets:              buckets,
		})
	}
	snapshot := app.QuotaSnapshot{Revision: dto.Revision, Owners: owners}
	if err := snapshot.Validate(); err != nil {
		return app.QuotaSnapshot{}, ErrQuotaCorrupt
	}
	return snapshot, nil
}

func CanonicalEncodeQuota(snapshot app.QuotaSnapshot) ([]byte, error) {
	if err := snapshot.Validate(); err != nil {
		return nil, err
	}
	if snapshot.Revision == 0 {
		return nil, fmt.Errorf("invalid encode revision 0")
	}
	sortedOwners := make([]app.QuotaOwnerEnvelope, len(snapshot.Owners))
	copy(sortedOwners, snapshot.Owners)
	sort.Slice(sortedOwners, func(i, j int) bool {
		k1 := sortedOwners[i].ProviderID.String() + "\x00" + sortedOwners[i].AccountID.String()
		k2 := sortedOwners[j].ProviderID.String() + "\x00" + sortedOwners[j].AccountID.String()
		return k1 < k2
	})

	ownerDTOs := make([]ownerDTO, 0, len(sortedOwners))
	for _, env := range sortedOwners {
		sortedBuckets := make([]app.QuotaBucketRow, len(env.Buckets))
		copy(sortedBuckets, env.Buckets)
		sort.Slice(sortedBuckets, func(i, j int) bool {
			return sortedBuckets[i].BucketID.String() < sortedBuckets[j].BucketID.String()
		})
		bucketDTOs := make([]bucketDTO, 0, len(sortedBuckets))
		for _, bucket := range sortedBuckets {
			window := encodeQuotaWindow(bucket.Window)
			groupLabel := encodeQuotaLabel(bucket.GroupLabel)
			bucketLabel := encodeQuotaLabel(bucket.BucketLabel)
			var resetStrPtr *string
			if bucket.ResetAt != nil {
				s := bucket.ResetAt.String()
				resetStrPtr = &s
			}
			bucketDTOs = append(bucketDTOs, bucketDTO{
				BucketID:        bucket.BucketID.String(),
				Window:          window,
				GroupLabel:      groupLabel,
				GroupOrdinal:    encodeQuotaGroupOrdinal(bucket.GroupOrdinal),
				BucketLabel:     bucketLabel,
				RemainingMicros: bucket.RemainingMicros,
				ResetAt:         resetStrPtr,
			})
		}
		ownerDTOs = append(ownerDTOs, ownerDTO{
			ProviderID:           env.ProviderID.String(),
			AccountID:            env.AccountID.String(),
			CredentialGeneration: env.CredentialGeneration.Uint64(),
			CapturedAt:           env.CapturedAt.String(),
			Freshness:            string(env.Freshness),
			Buckets:              bucketDTOs,
		})
	}
	dto := quotaDTO{
		SchemaVersion: 3,
		Revision:      snapshot.Revision,
		Owners:        ownerDTOs,
	}

	buffer := &bytes.Buffer{}
	encoder := json.NewEncoder(buffer)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(dto); err != nil {
		return nil, err
	}

	encoded := buffer.Bytes()
	if int64(len(encoded)) > MaxQuotaDocumentBytes {
		return nil, ErrQuotaTooLarge
	}
	if len(encoded) == 0 {
		return nil, ErrQuotaCorrupt
	}
	return encoded, nil
}

func strictDecodeJSON(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return ErrQuotaCorrupt
	}
	return requireJSONEOF(decoder)
}

func requireJSONEOF(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return ErrQuotaCorrupt
	}
	return nil
}

func decodeQuotaWindow(value *string) (*models.QuotaWindow, error) {
	if value == nil {
		return nil, nil
	}
	window, err := models.ParseQuotaWindow(*value)
	if err != nil {
		return nil, err
	}
	return &window, nil
}

func decodeQuotaLabel(value *string) (*models.QuotaLabel, error) {
	if value == nil {
		return nil, nil
	}
	label, err := models.ParseQuotaLabel(*value)
	if err != nil {
		return nil, err
	}
	return &label, nil
}

func decodeQuotaGroupOrdinal(value json.RawMessage) (*uint16, error) {
	if len(value) == 0 {
		return nil, ErrQuotaCorrupt
	}
	if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		return nil, nil
	}
	var ordinal uint16
	if err := strictDecodeJSON(value, &ordinal); err != nil || ordinal > app.MaxQuotaGroupOrdinal {
		return nil, ErrQuotaCorrupt
	}
	return &ordinal, nil
}

func encodeQuotaWindow(value *models.QuotaWindow) *string {
	if value == nil {
		return nil
	}
	encoded := value.String()
	return &encoded
}

func encodeQuotaLabel(value *models.QuotaLabel) *string {
	if value == nil {
		return nil
	}
	encoded := value.String()
	return &encoded
}

func encodeQuotaGroupOrdinal(value *uint16) json.RawMessage {
	if value == nil {
		return json.RawMessage("null")
	}
	return json.RawMessage(strconv.AppendUint(nil, uint64(*value), 10))
}

type quotaSchemaKind uint8

const (
	quotaSchemaDocument quotaSchemaKind = iota
	quotaSchemaOwner
	quotaSchemaBucket
)

type quotaValueKind uint8

const (
	quotaValueScalar quotaValueKind = iota
	quotaValueArray
)

type quotaFieldRule struct {
	kind        quotaValueKind
	childSchema quotaSchemaKind
	nullable    bool
}

func quotaSchemaField(schema quotaSchemaKind, key string) (quotaFieldRule, bool) {
	switch schema {
	case quotaSchemaDocument:
		switch key {
		case "schema_version", "revision":
			return quotaFieldRule{kind: quotaValueScalar}, true
		case "owners":
			return quotaFieldRule{kind: quotaValueArray, childSchema: quotaSchemaOwner}, true
		}
	case quotaSchemaOwner:
		switch key {
		case "provider_id", "account_id", "credential_generation", "captured_at", "freshness":
			return quotaFieldRule{kind: quotaValueScalar}, true
		case "buckets":
			return quotaFieldRule{kind: quotaValueArray, childSchema: quotaSchemaBucket}, true
		}
	case quotaSchemaBucket:
		switch key {
		case "bucket_id":
			return quotaFieldRule{kind: quotaValueScalar}, true
		case "window", "group_label", "group_ordinal", "bucket_label", "remaining_micros", "reset_at":
			return quotaFieldRule{kind: quotaValueScalar, nullable: true}, true
		}
	}
	return quotaFieldRule{}, false
}

func quotaSchemaFieldCount(schema quotaSchemaKind) int {
	switch schema {
	case quotaSchemaDocument:
		return 3
	case quotaSchemaOwner:
		return 6
	case quotaSchemaBucket:
		return 7
	default:
		return 0
	}
}

func scanJSONBounds(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	tokens := 0
	objectKeys := 0
	depth := 0

	nextToken := func() (json.Token, error) {
		token, err := decoder.Token()
		if err != nil {
			return nil, ErrQuotaCorrupt
		}
		tokens++
		if tokens > MaxQuotaTokenCount {
			return nil, ErrQuotaCorrupt
		}
		return token, nil
	}

	var scanObject func(schema quotaSchemaKind) error
	var scanArray func(childSchema quotaSchemaKind) error
	var scanScalar func(nullable bool) error

	scanScalar = func(nullable bool) error {
		token, err := nextToken()
		if err != nil {
			return err
		}
		switch typed := token.(type) {
		case nil:
			if !nullable {
				return ErrQuotaCorrupt
			}
		case string:
			if len(typed) > MaxQuotaStringTokenLength || !utf8.ValidString(typed) {
				return ErrQuotaCorrupt
			}
		case json.Number, bool:
			// valid scalar tokens
		default:
			return ErrQuotaCorrupt
		}
		return nil
	}

	scanArray = func(childSchema quotaSchemaKind) error {
		token, err := nextToken()
		if err != nil {
			return err
		}
		if delim, ok := token.(json.Delim); !ok || delim != '[' {
			return ErrQuotaCorrupt
		}
		depth++
		if depth > MaxQuotaDepth {
			return ErrQuotaCorrupt
		}
		for decoder.More() {
			if err := scanObject(childSchema); err != nil {
				return err
			}
		}
		closing, err := nextToken()
		if err != nil || closing != json.Delim(']') {
			return ErrQuotaCorrupt
		}
		depth--
		return nil
	}

	scanObject = func(schema quotaSchemaKind) error {
		token, err := nextToken()
		if err != nil {
			return err
		}
		if delim, ok := token.(json.Delim); !ok || delim != '{' {
			return ErrQuotaCorrupt
		}
		depth++
		if depth > MaxQuotaDepth {
			return ErrQuotaCorrupt
		}
		seen := make(map[string]struct{}, quotaSchemaFieldCount(schema))
		for decoder.More() {
			keyToken, err := nextToken()
			if err != nil {
				return err
			}
			keyStr, ok := keyToken.(string)
			if !ok || len(keyStr) > MaxQuotaObjectKeyLength || !utf8.ValidString(keyStr) {
				return ErrQuotaCorrupt
			}
			objectKeys++
			if objectKeys > MaxQuotaObjectKeyCount {
				return ErrQuotaCorrupt
			}
			if _, exists := seen[keyStr]; exists {
				return ErrQuotaCorrupt
			}
			rule, known := quotaSchemaField(schema, keyStr)
			if !known {
				return ErrQuotaCorrupt
			}
			seen[keyStr] = struct{}{}

			switch rule.kind {
			case quotaValueScalar:
				if err := scanScalar(rule.nullable); err != nil {
					return err
				}
			case quotaValueArray:
				if err := scanArray(rule.childSchema); err != nil {
					return err
				}
			default:
				return ErrQuotaCorrupt
			}
		}
		closing, err := nextToken()
		if err != nil || closing != json.Delim('}') {
			return ErrQuotaCorrupt
		}
		depth--
		if len(seen) != quotaSchemaFieldCount(schema) {
			return ErrQuotaCorrupt
		}
		return nil
	}

	if err := scanObject(quotaSchemaDocument); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return ErrQuotaCorrupt
	}
	return nil
}
