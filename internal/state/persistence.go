package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
)

const (
	maxStateBytes               = 1_048_576
	maxAccounts                 = 256
	maxPlatformCredentials      = 64
	maxGenericAPIKeys           = 64
	maxManagementCredentials    = 1
	maxDocumentDepth            = 16
	maxDocumentTokens           = 65_536
	maxDocumentKeys             = 16_384
	maxObjectKeyBytes           = 64
	maxStringTokenBytes         = 65_536
	maxCredentialPayloadEncoded = 65_536
	maxCredentialPayloadDepth   = 8
	maxCredentialPayloadTokens  = 4_096
	maxCredentialPayloadKeys    = 1_024
)

type Code string

const (
	CodeStateTooLarge             Code = "state_too_large"
	CodeStateCorrupt              Code = "state_corrupt"
	CodeStateDuplicateField       Code = "state_duplicate_field"
	CodeStateUnknownField         Code = "state_unknown_field"
	CodeStateTrailingData         Code = "state_trailing_data"
	CodeStateUnsupportedVersion   Code = "state_unsupported_version"
	CodeStateInvalidValue         Code = "state_invalid_value"
	CodeStateCodecUnavailable     Code = "state_codec_unavailable"
	CodeStateCredentialInvalid    Code = "state_credential_invalid" //nolint:gosec // This constant is an allowlisted public error code, not a credential.
	CodeStateLockDeadlineRequired Code = "state_lock_deadline_required"
	CodeStateLockCanceled         Code = "state_lock_canceled"
	CodeStateLockTimeout          Code = "state_lock_timeout"
	CodeStateStaleRevision        Code = "state_stale_revision"
	CodeStateStaleGeneration      Code = "state_stale_generation"
	CodeStateRevisionOverflow     Code = "state_revision_overflow"
	CodeStateGenerationOverflow   Code = "state_generation_overflow"
	CodeStateCommitUncertain      Code = "state_commit_uncertain"
	CodeStateIOUnavailable        Code = "state_io_unavailable"
)

type Error struct {
	code  Code
	cause error
}

func (err *Error) Error() string {
	if err == nil {
		return string(CodeStateInvalidValue)
	}
	return string(err.code)
}

func (err *Error) Code() Code {
	if err == nil {
		return CodeStateInvalidValue
	}
	return err.code
}

func (err *Error) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.cause
}

func stateError(code Code, cause error) error {
	return &Error{code: code, cause: cause}
}

type legacyV1State struct {
	SchemaVersion       uint64                         `json:"schema_version"`
	Revision            uint64                         `json:"revision"`
	Accounts            []persistentAccount            `json:"accounts"`
	PlatformCredentials []persistentPlatformCredential `json:"platform_credentials"`
}

type persistentGenericAPIKey struct {
	KeyID     string `json:"key_id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
	Verifier  string `json:"verifier"`
}

type persistentManagementCredential struct {
	GatewayKey string `json:"gateway_key"`
}

type persistentStateV2 struct {
	SchemaVersion        uint64                         `json:"schema_version"`
	Revision             uint64                         `json:"revision"`
	Accounts             []persistentAccount            `json:"accounts"`
	PlatformCredentials  []persistentPlatformCredential `json:"platform_credentials"`
	GenericAPIKeys       []persistentGenericAPIKey      `json:"generic_api_keys"`
	ManagementCredential persistentManagementCredential `json:"management_credential"`
}

type persistentAccount struct {
	AccountID            string               `json:"account_id"`
	ProviderID           string               `json:"provider_id"`
	AccountKind          string               `json:"account_kind"`
	ScopeKey             string               `json:"scope_key"`
	DisplayLabel         string               `json:"display_label"`
	ManualInactive       bool                 `json:"manual_inactive"`
	AuthenticationState  string               `json:"authentication_state"`
	SetupState           string               `json:"setup_state"`
	SetupReason          *string              `json:"setup_reason"`
	CreatedAt            string               `json:"created_at"`
	UpdatedAt            string               `json:"updated_at"`
	CredentialGeneration uint64               `json:"credential_generation"`
	Credential           persistentCredential `json:"credential"`
}

type persistentCredential struct {
	Version uint64          `json:"version"`
	Payload json.RawMessage `json:"payload"`
}

type persistentPlatformCredential struct {
	PlatformID string `json:"platform_id"`
	Generation uint64 `json:"generation"`
	GatewayKey string `json:"gateway_key"`
}

type schemaKind uint8

const (
	schemaRootV1 schemaKind = iota
	schemaRootV2
	schemaAccount
	schemaCredential
	schemaPlatformCredential
	schemaGenericAPIKey
	schemaManagementCredential
	schemaPayload
)

type valueKind uint8

const (
	valueScalar valueKind = iota
	valueObject
	valueArray
	valueAny
)

type fieldRule struct {
	kind     valueKind
	schema   schemaKind
	nullable bool
}

type structuralScanner struct {
	decoder       *json.Decoder
	input         []byte
	depth         int
	tokens        int
	keys          int
	payloadDepth  int
	payloadTokens int
	payloadKeys   int
}

func skipValue(decoder *json.Decoder, tokens *int, depth *int) error {
	tok, err := decoder.Token()
	if err != nil {
		return stateError(CodeStateCorrupt, err)
	}
	*tokens++
	if *tokens > maxDocumentTokens {
		return stateError(CodeStateTooLarge, nil)
	}
	if str, ok := tok.(string); ok && len(str) > maxStringTokenBytes {
		return stateError(CodeStateTooLarge, nil)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if delim != '{' && delim != '[' {
		return stateError(CodeStateCorrupt, nil)
	}
	*depth++
	if *depth > maxDocumentDepth {
		return stateError(CodeStateTooLarge, nil)
	}
	isObject := delim == '{'
	targetClose := json.Delim('}')
	if !isObject {
		targetClose = json.Delim(']')
	}
	for decoder.More() {
		if isObject {
			keyTok, err := decoder.Token()
			if err != nil {
				return stateError(CodeStateCorrupt, err)
			}
			*tokens++
			if *tokens > maxDocumentTokens {
				return stateError(CodeStateTooLarge, nil)
			}
			keyStr, ok := keyTok.(string)
			if !ok {
				return stateError(CodeStateCorrupt, nil)
			}
			if len(keyStr) > maxObjectKeyBytes {
				return stateError(CodeStateTooLarge, nil)
			}
		}
		if err := skipValue(decoder, tokens, depth); err != nil {
			return err
		}
	}
	closeTok, err := decoder.Token()
	if err != nil {
		return stateError(CodeStateCorrupt, err)
	}
	*tokens++
	if *tokens > maxDocumentTokens {
		return stateError(CodeStateTooLarge, nil)
	}
	if cDelim, ok := closeTok.(json.Delim); !ok || cDelim != targetClose {
		return stateError(CodeStateCorrupt, nil)
	}
	*depth--
	return nil
}

func probeSchemaVersion(input []byte) (uint64, error) {
	if len(input) > maxStateBytes {
		return 0, stateError(CodeStateTooLarge, nil)
	}
	if len(input) == 0 {
		return 0, stateError(CodeStateCorrupt, nil)
	}
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()

	tok, err := decoder.Token()
	if err != nil {
		return 0, stateError(CodeStateCorrupt, err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return 0, stateError(CodeStateInvalidValue, nil)
	}

	tokens := 1
	keys := 0
	depth := 1
	seen := make(map[string]struct{})
	var foundVersion bool
	var version uint64
	var versionErr error

	for decoder.More() {
		tok, err := decoder.Token()
		if err != nil {
			return 0, stateError(CodeStateCorrupt, err)
		}
		tokens++
		if tokens > maxDocumentTokens {
			return 0, stateError(CodeStateTooLarge, nil)
		}
		key, ok := tok.(string)
		if !ok {
			return 0, stateError(CodeStateCorrupt, nil)
		}
		if len(key) > maxObjectKeyBytes {
			return 0, stateError(CodeStateTooLarge, nil)
		}
		keys++
		if keys > maxDocumentKeys {
			return 0, stateError(CodeStateTooLarge, nil)
		}
		if _, exists := seen[key]; exists {
			return 0, stateError(CodeStateDuplicateField, nil)
		}
		seen[key] = struct{}{}

		if key == "schema_version" {
			foundVersion = true
			valTok, err := decoder.Token()
			if err != nil {
				return 0, stateError(CodeStateCorrupt, err)
			}
			tokens++
			if tokens > maxDocumentTokens {
				return 0, stateError(CodeStateTooLarge, nil)
			}
			num, ok := valTok.(json.Number)
			if !ok {
				return 0, stateError(CodeStateInvalidValue, nil)
			}
			v, err := parseStrictSchemaVersion(string(num))
			if err != nil {
				var classified *Error
				if errors.As(err, &classified) && classified.Code() == CodeStateUnsupportedVersion {
					versionErr = err
				} else {
					return 0, err
				}
			} else {
				version = v
			}
		} else {
			if err := skipValue(decoder, &tokens, &depth); err != nil {
				return 0, err
			}
		}
	}

	closing, err := decoder.Token()
	if err != nil {
		return 0, stateError(CodeStateCorrupt, err)
	}
	if delim, ok := closing.(json.Delim); !ok || delim != '}' {
		return 0, stateError(CodeStateCorrupt, nil)
	}

	offset := decoder.InputOffset()
	if offset < int64(len(input)) && len(bytes.TrimSpace(input[offset:])) != 0 {
		return 0, stateError(CodeStateTrailingData, nil)
	}

	if !foundVersion {
		return 0, stateError(CodeStateInvalidValue, nil)
	}
	if versionErr != nil {
		return 0, versionErr
	}
	return version, nil
}

func parseStrictSchemaVersion(raw string) (uint64, error) {
	if len(raw) == 0 {
		return 0, stateError(CodeStateInvalidValue, nil)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, stateError(CodeStateInvalidValue, nil)
		}
	}
	version, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, stateError(CodeStateInvalidValue, nil)
	}
	if version != 1 && version != 2 {
		return 0, stateError(CodeStateUnsupportedVersion, nil)
	}
	return version, nil
}

func scanStateDocument(input []byte) (uint64, error) {
	if len(input) > maxStateBytes {
		return 0, stateError(CodeStateTooLarge, nil)
	}
	if len(input) == 0 {
		return 0, stateError(CodeStateCorrupt, nil)
	}
	scanner := newStructuralScanner(input)
	version, err := scanner.scanRootDocument()
	if err == nil {
		return version, nil
	}
	return reconcileScanStateError(input, err)
}

func reconcileScanStateError(input []byte, scanErr error) (uint64, error) {
	version, probeErr := probeSchemaVersion(input)
	if probeErr != nil {
		return 0, probeErr
	}
	var rootSchema schemaKind
	switch version {
	case 1:
		rootSchema = schemaRootV1
	case 2:
		rootSchema = schemaRootV2
	default:
		return 0, stateError(CodeStateUnsupportedVersion, nil)
	}
	scanner := newStructuralScanner(input)
	if err := scanner.scanExpected(valueObject, rootSchema, false, false); err != nil {
		return 0, err
	}
	if err := scanner.rejectTrailing(); err != nil {
		return 0, err
	}
	return 0, scanErr
}

func (scanner *structuralScanner) scanRootDocument() (uint64, error) {
	token, err := scanner.nextToken(false)
	if err != nil {
		return 0, err
	}
	delimiter, isDelimiter := token.(json.Delim)
	if !isDelimiter || delimiter != '{' {
		return 0, stateError(CodeStateInvalidValue, nil)
	}
	if err := scanner.enterContainer(false); err != nil {
		return 0, err
	}

	seen := make(map[string]struct{}, 6)
	var foundVersion bool
	var version uint64
	var sawV2Only bool

	for scanner.decoder.More() {
		keyToken, err := scanner.nextToken(false)
		if err != nil {
			return 0, err
		}
		key, ok := keyToken.(string)
		if !ok {
			return 0, stateError(CodeStateCorrupt, nil)
		}
		if len(key) > maxObjectKeyBytes {
			return 0, stateError(CodeStateTooLarge, nil)
		}
		scanner.keys++
		if scanner.keys > maxDocumentKeys {
			return 0, stateError(CodeStateTooLarge, nil)
		}
		if _, exists := seen[key]; exists {
			return 0, stateError(CodeStateDuplicateField, nil)
		}
		seen[key] = struct{}{}

		if key == "schema_version" {
			foundVersion = true
			parsedVersion, err := scanner.scanSchemaVersionValue()
			if err != nil {
				return 0, err
			}
			version = parsedVersion
			if version == 1 && sawV2Only {
				return 0, stateError(CodeStateUnknownField, nil)
			}
			continue
		}

		activeSchema := schemaRootV2
		if foundVersion && version == 1 {
			activeSchema = schemaRootV1
		}
		rule, known := schemaField(activeSchema, key)
		if !known {
			return 0, stateError(CodeStateUnknownField, nil)
		}
		if !foundVersion && (key == "generic_api_keys" || key == "management_credential") {
			sawV2Only = true
		}
		if err := scanner.scanExpected(rule.kind, rule.schema, rule.nullable, false); err != nil {
			return 0, err
		}
	}

	closing, err := scanner.nextToken(false)
	if err != nil {
		return 0, err
	}
	if delimiter, ok := closing.(json.Delim); !ok || delimiter != '}' {
		return 0, stateError(CodeStateCorrupt, nil)
	}
	scanner.leaveContainer(false)

	if !foundVersion {
		return 0, stateError(CodeStateInvalidValue, nil)
	}
	rootSchema := schemaRootV2
	if version == 1 {
		if sawV2Only {
			return 0, stateError(CodeStateUnknownField, nil)
		}
		rootSchema = schemaRootV1
	}
	if len(seen) != schemaFieldCount(rootSchema) {
		return 0, stateError(CodeStateInvalidValue, nil)
	}
	if err := scanner.rejectTrailing(); err != nil {
		return 0, err
	}
	return version, nil
}

func (scanner *structuralScanner) scanSchemaVersionValue() (uint64, error) {
	valTok, err := scanner.nextToken(false)
	if err != nil {
		return 0, err
	}
	num, ok := valTok.(json.Number)
	if !ok {
		return 0, stateError(CodeStateInvalidValue, nil)
	}
	return parseStrictSchemaVersion(string(num))
}

func scanCredentialPayload(input []byte) error {
	if len(input) > maxCredentialPayloadEncoded {
		return stateError(CodeStateTooLarge, nil)
	}
	if len(input) == 0 {
		return stateError(CodeStateCredentialInvalid, nil)
	}
	scanner := newStructuralScanner(input)
	if err := scanner.scanExpected(valueObject, schemaPayload, false, true); err != nil {
		return err
	}
	return scanner.rejectTrailing()
}

func newStructuralScanner(input []byte) *structuralScanner {
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	return &structuralScanner{decoder: decoder, input: input}
}

func (scanner *structuralScanner) scanExpected(
	kind valueKind,
	schema schemaKind,
	nullable bool,
	payload bool,
) error {
	start := scanner.decoder.InputOffset()
	payloadRoot := payload && schema == schemaPayload && kind == valueObject && scanner.payloadDepth == 0
	if payloadRoot {
		scanner.payloadTokens = 0
		scanner.payloadKeys = 0
		start = scanner.payloadValueStart(start)
	}
	token, err := scanner.nextToken(payload)
	if err != nil {
		return err
	}
	if token == nil {
		if nullable && kind == valueScalar {
			return nil
		}
		return stateError(CodeStateInvalidValue, nil)
	}

	delimiter, isDelimiter := token.(json.Delim)
	switch kind {
	case valueScalar:
		if isDelimiter {
			return stateError(CodeStateInvalidValue, nil)
		}
	case valueObject:
		if !isDelimiter || delimiter != '{' {
			return stateError(CodeStateInvalidValue, nil)
		}
		if err := scanner.enterContainer(payload); err != nil {
			return err
		}
		if err := scanner.scanObject(schema, payload); err != nil {
			return err
		}
		scanner.leaveContainer(payload)
	case valueArray:
		if !isDelimiter || delimiter != '[' {
			return stateError(CodeStateInvalidValue, nil)
		}
		if err := scanner.enterContainer(payload); err != nil {
			return err
		}
		if err := scanner.scanArray(schema, payload); err != nil {
			return err
		}
		scanner.leaveContainer(payload)
	case valueAny:
		if isDelimiter {
			if err := scanner.enterContainer(payload); err != nil {
				return err
			}
			switch delimiter {
			case '{':
				err = scanner.scanObject(schemaPayload, payload)
			case '[':
				err = scanner.scanArray(schemaPayload, payload)
			default:
				err = stateError(CodeStateCorrupt, nil)
			}
			if err != nil {
				return err
			}
			scanner.leaveContainer(payload)
		}
	}

	if payloadRoot {
		if scanner.decoder.InputOffset()-start > maxCredentialPayloadEncoded {
			return stateError(CodeStateTooLarge, nil)
		}
	}
	return nil
}

func (scanner *structuralScanner) payloadValueStart(offset int64) int64 {
	index := int(offset)
	if index < len(scanner.input) && scanner.input[index] == ':' {
		index++
	}
	for index < len(scanner.input) {
		switch scanner.input[index] {
		case ' ', '\t', '\r', '\n':
			index++
		default:
			return int64(index)
		}
	}
	return int64(index)
}

func (scanner *structuralScanner) scanObject(schema schemaKind, payload bool) error {
	seen := make(map[string]struct{})
	for scanner.decoder.More() {
		token, err := scanner.nextToken(payload)
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return stateError(CodeStateCorrupt, nil)
		}
		if len(key) > maxObjectKeyBytes {
			return stateError(CodeStateTooLarge, nil)
		}
		scanner.keys++
		if scanner.keys > maxDocumentKeys {
			return stateError(CodeStateTooLarge, nil)
		}
		if payload {
			scanner.payloadKeys++
			if scanner.payloadKeys > maxCredentialPayloadKeys {
				return stateError(CodeStateTooLarge, nil)
			}
		}
		if _, exists := seen[key]; exists {
			return stateError(CodeStateDuplicateField, nil)
		}
		seen[key] = struct{}{}

		rule, known := schemaField(schema, key)
		if !known {
			if schema != schemaPayload {
				return stateError(CodeStateUnknownField, nil)
			}
			rule = fieldRule{kind: valueAny, schema: schemaPayload}
		}
		childPayload := payload || (schema != schemaPayload && rule.schema == schemaPayload)
		if err := scanner.scanExpected(rule.kind, rule.schema, rule.nullable, childPayload); err != nil {
			return err
		}
	}
	closing, err := scanner.nextToken(payload)
	if err != nil {
		return err
	}
	if delimiter, ok := closing.(json.Delim); !ok || delimiter != '}' {
		return stateError(CodeStateCorrupt, nil)
	}
	if schema != schemaPayload && len(seen) != schemaFieldCount(schema) {
		return stateError(CodeStateInvalidValue, nil)
	}
	return nil
}

func (scanner *structuralScanner) scanArray(itemSchema schemaKind, payload bool) error {
	count := 0
	for scanner.decoder.More() {
		count++
		if limit := arrayLimit(itemSchema); limit > 0 && count > limit {
			return stateError(CodeStateTooLarge, nil)
		}
		if itemSchema == schemaPayload {
			if err := scanner.scanExpected(valueAny, schemaPayload, false, payload); err != nil {
				return err
			}
			continue
		}
		if err := scanner.scanExpected(valueObject, itemSchema, false, payload); err != nil {
			return err
		}
	}
	closing, err := scanner.nextToken(payload)
	if err != nil {
		return err
	}
	if delimiter, ok := closing.(json.Delim); !ok || delimiter != ']' {
		return stateError(CodeStateCorrupt, nil)
	}
	return nil
}

func (scanner *structuralScanner) nextToken(payload bool) (json.Token, error) {
	token, err := scanner.decoder.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, stateError(CodeStateCorrupt, err)
		}
		return nil, stateError(CodeStateCorrupt, err)
	}
	scanner.tokens++
	if scanner.tokens > maxDocumentTokens {
		return nil, stateError(CodeStateTooLarge, nil)
	}
	if payload {
		scanner.payloadTokens++
		if scanner.payloadTokens > maxCredentialPayloadTokens {
			return nil, stateError(CodeStateTooLarge, nil)
		}
	}
	if value, ok := token.(string); ok && len(value) > maxStringTokenBytes {
		return nil, stateError(CodeStateTooLarge, nil)
	}
	return token, nil
}

func (scanner *structuralScanner) enterContainer(payload bool) error {
	scanner.depth++
	if scanner.depth > maxDocumentDepth {
		return stateError(CodeStateTooLarge, nil)
	}
	if payload {
		scanner.payloadDepth++
		if scanner.payloadDepth > maxCredentialPayloadDepth {
			return stateError(CodeStateTooLarge, nil)
		}
	}
	return nil
}

func (scanner *structuralScanner) leaveContainer(payload bool) {
	scanner.depth--
	if payload {
		scanner.payloadDepth--
	}
}

func (scanner *structuralScanner) rejectTrailing() error {
	offset := scanner.decoder.InputOffset()
	if offset < int64(len(scanner.input)) && len(bytes.TrimSpace(scanner.input[offset:])) != 0 {
		return stateError(CodeStateTrailingData, nil)
	}
	return nil
}

func schemaField(schema schemaKind, key string) (fieldRule, bool) {
	switch schema {
	case schemaRootV1:
		switch key {
		case "schema_version", "revision":
			return fieldRule{kind: valueScalar}, true
		case "accounts":
			return fieldRule{kind: valueArray, schema: schemaAccount}, true
		case "platform_credentials":
			return fieldRule{kind: valueArray, schema: schemaPlatformCredential}, true
		}
	case schemaRootV2:
		switch key {
		case "schema_version", "revision":
			return fieldRule{kind: valueScalar}, true
		case "accounts":
			return fieldRule{kind: valueArray, schema: schemaAccount}, true
		case "platform_credentials":
			return fieldRule{kind: valueArray, schema: schemaPlatformCredential}, true
		case "generic_api_keys":
			return fieldRule{kind: valueArray, schema: schemaGenericAPIKey}, true
		case "management_credential":
			return fieldRule{kind: valueObject, schema: schemaManagementCredential}, true
		}
	case schemaAccount:
		switch key {
		case "account_id", "provider_id", "account_kind", "scope_key", "display_label",
			"manual_inactive", "authentication_state", "setup_state", "created_at", "updated_at",
			"credential_generation":
			return fieldRule{kind: valueScalar}, true
		case "setup_reason":
			return fieldRule{kind: valueScalar, nullable: true}, true
		case "credential":
			return fieldRule{kind: valueObject, schema: schemaCredential}, true
		}
	case schemaCredential:
		switch key {
		case "version":
			return fieldRule{kind: valueScalar}, true
		case "payload":
			return fieldRule{kind: valueObject, schema: schemaPayload}, true
		}
	case schemaPlatformCredential:
		switch key {
		case "platform_id", "generation", "gateway_key":
			return fieldRule{kind: valueScalar}, true
		}
	case schemaGenericAPIKey:
		switch key {
		case "key_id", "name", "created_at", "verifier":
			return fieldRule{kind: valueScalar}, true
		}
	case schemaManagementCredential:
		switch key {
		case "gateway_key":
			return fieldRule{kind: valueScalar}, true
		}
	}
	return fieldRule{}, false
}

func schemaFieldCount(schema schemaKind) int {
	switch schema {
	case schemaRootV1:
		return 4
	case schemaRootV2:
		return 6
	case schemaAccount:
		return 13
	case schemaCredential:
		return 2
	case schemaPlatformCredential:
		return 3
	case schemaGenericAPIKey:
		return 4
	case schemaManagementCredential:
		return 1
	default:
		return 0
	}
}

func arrayLimit(itemSchema schemaKind) int {
	switch itemSchema {
	case schemaAccount:
		return maxAccounts
	case schemaPlatformCredential:
		return maxPlatformCredentials
	case schemaGenericAPIKey:
		return maxGenericAPIKeys
	default:
		return 0
	}
}
