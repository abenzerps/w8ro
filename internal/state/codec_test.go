package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const testCredentialSentinel = "SENTINEL_STATE_CREDENTIAL_DO_NOT_ECHO"
const testManagementKeyRaw = "0123456789abcdef0123456789abcdef"
const testManagementKeyEncoded = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"

const minimumGolden = `{
  "schema_version": 2,
  "revision": 1,
  "accounts": [],
  "platform_credentials": [],
  "generic_api_keys": [],
  "management_credential": {
    "gateway_key": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
  }
}
`

const legacyV1FullGolden = `{
  "schema_version": 1,
  "revision": 7,
  "accounts": [
    {
      "account_id": "account-a",
      "provider_id": "provider-a",
      "account_kind": "kind-a",
      "scope_key": "scope:a",
      "display_label": "Account A",
      "manual_inactive": false,
      "authentication_state": "ready",
      "setup_state": "ready",
      "setup_reason": null,
      "created_at": "2026-07-13T12:00:00Z",
      "updated_at": "2026-07-13T12:00:00Z",
      "credential_generation": 1,
      "credential": {
        "version": 1,
        "payload": {
          "token": "SENTINEL_STATE_CREDENTIAL_DO_NOT_ECHO"
        }
      }
    }
  ],
  "platform_credentials": [
    {
      "platform_id": "platform-a",
      "generation": 1,
      "gateway_key": "MDEyMzQ1Njc4OWFiY2RlZg"
    }
  ]
}
`

const fullGolden = `{
  "schema_version": 2,
  "revision": 7,
  "accounts": [
    {
      "account_id": "account-a",
      "provider_id": "provider-a",
      "account_kind": "kind-a",
      "scope_key": "scope:a",
      "display_label": "Account A",
      "manual_inactive": false,
      "authentication_state": "ready",
      "setup_state": "ready",
      "setup_reason": null,
      "created_at": "2026-07-13T12:00:00Z",
      "updated_at": "2026-07-13T12:00:00Z",
      "credential_generation": 1,
      "credential": {
        "version": 1,
        "payload": {
          "token": "SENTINEL_STATE_CREDENTIAL_DO_NOT_ECHO"
        }
      }
    }
  ],
  "platform_credentials": [
    {
      "platform_id": "platform-a",
      "generation": 1,
      "gateway_key": "MDEyMzQ1Njc4OWFiY2RlZg"
    }
  ],
  "generic_api_keys": [],
  "management_credential": {
    "gateway_key": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
  }
}
`

type testCredential struct {
	token    string
	disposed atomic.Bool
}

func (*testCredential) String() string               { panic("generic credential formatting") }
func (*testCredential) GoString() string             { panic("generic credential formatting") }
func (*testCredential) Format(fmt.State, rune)       { panic("generic credential formatting") }
func (*testCredential) MarshalJSON() ([]byte, error) { panic("generic credential JSON") }
func (credential *testCredential) Dispose() {
	if credential != nil {
		credential.token = ""
		credential.disposed.Store(true)
	}
}

type testCodecBehavior struct {
	mu                sync.Mutex
	decodeError       error
	validateError     error
	encodeError       error
	decodePanic       bool
	validatePanic     bool
	encodePanic       bool
	returnNilDecoded  bool
	returnTypedNil    bool
	returnNilEncoded  bool
	encodedPayload    []byte
	decodeFailureAt   int64
	validateFailureAt int64
	validateCalls     atomic.Int64
	decodeCalls       atomic.Int64
	encodeAccounts    []accounts.Account
	decodeAccounts    []accounts.Account
	validateAccounts  []accounts.Account
	decodedValues     []*testCredential
	encodedValues     []*app.EncodedCredential
	decodedEnvelopes  []*app.EncodedCredential
}

type testCredentialCodec struct{ behavior *testCodecBehavior }

func (codec *testCredentialCodec) Encode(account accounts.Account, value app.ProviderCredential) (*app.EncodedCredential, error) {
	codec.behavior.recordAccount(&codec.behavior.encodeAccounts, account)
	if codec.behavior.encodePanic {
		panic(testCredentialSentinel)
	}
	if codec.behavior.encodeError != nil {
		return nil, codec.behavior.encodeError
	}
	if codec.behavior.returnNilEncoded {
		return nil, nil
	}
	credential, ok := value.(*testCredential)
	if !ok || credential == nil {
		return nil, errors.New("test_credential_invalid")
	}
	payload := codec.behavior.encodedPayload
	if payload == nil {
		encoded, err := json.Marshal(struct {
			Token string `json:"token"`
		}{Token: credential.token})
		if err != nil {
			return nil, errors.New("test_credential_invalid")
		}
		payload = encoded
	}
	encoded, err := app.NewEncodedCredential(1, payload)
	if encoded != nil {
		codec.behavior.recordEncoded(encoded)
	}
	return encoded, err
}

func (codec *testCredentialCodec) Decode(account accounts.Account, encoded *app.EncodedCredential) (app.ProviderCredential, error) {
	codec.behavior.recordAccount(&codec.behavior.decodeAccounts, account)
	codec.behavior.recordDecodedEnvelope(encoded)
	decodeCall := codec.behavior.decodeCalls.Add(1)
	if codec.behavior.decodePanic {
		panic(testCredentialSentinel)
	}
	if codec.behavior.decodeError != nil {
		return nil, codec.behavior.decodeError
	}
	if codec.behavior.decodeFailureAt == decodeCall {
		return nil, errors.New("test_credential_decode_failed")
	}
	if codec.behavior.returnNilDecoded {
		return nil, nil
	}
	if codec.behavior.returnTypedNil {
		var credential *testCredential
		return credential, nil
	}
	if encoded == nil || encoded.Version() != 1 {
		return nil, errors.New("test_credential_invalid")
	}
	var decoded struct {
		Token *string `json:"token"`
	}
	err := encoded.UsePayload(func(payload []byte) error {
		decoder := json.NewDecoder(bytes.NewReader(payload))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&decoded); err != nil || decoded.Token == nil {
			return errors.New("test_credential_invalid")
		}
		var trailing any
		if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
			return errors.New("test_credential_invalid")
		}
		return nil
	})
	if err != nil {
		return nil, errors.New("test_credential_invalid")
	}
	credential := &testCredential{token: *decoded.Token}
	codec.behavior.recordDecoded(credential)
	return credential, nil
}

func (codec *testCredentialCodec) Validate(account accounts.Account, value app.ProviderCredential) error {
	validateCall := codec.behavior.validateCalls.Add(1)
	codec.behavior.recordAccount(&codec.behavior.validateAccounts, account)
	if codec.behavior.validatePanic {
		panic(testCredentialSentinel)
	}
	if codec.behavior.validateError != nil {
		return codec.behavior.validateError
	}
	if codec.behavior.validateFailureAt == validateCall {
		return errors.New("test_credential_validation_failed")
	}
	credential, ok := value.(*testCredential)
	if !ok || credential == nil || credential.token == "" {
		return errors.New("test_credential_invalid")
	}
	return nil
}

type testResolver struct {
	mu           sync.Mutex
	codec        app.CredentialCodec
	err          error
	panic        bool
	failProvider string
	providers    []accounts.ProviderID
}

func (resolver *testResolver) ResolveCredentialCodec(providerID accounts.ProviderID) (app.CredentialCodec, error) {
	resolver.mu.Lock()
	resolver.providers = append(resolver.providers, providerID)
	resolver.mu.Unlock()
	if resolver.panic {
		panic("resolver panic")
	}
	if providerID.String() == resolver.failProvider {
		return nil, errors.New("credential codec unavailable")
	}
	return resolver.codec, resolver.err
}

func (behavior *testCodecBehavior) recordAccount(target *[]accounts.Account, account accounts.Account) {
	behavior.mu.Lock()
	defer behavior.mu.Unlock()
	*target = append(*target, account)
}

func (behavior *testCodecBehavior) recordDecoded(credential *testCredential) {
	behavior.mu.Lock()
	defer behavior.mu.Unlock()
	behavior.decodedValues = append(behavior.decodedValues, credential)
}

func (behavior *testCodecBehavior) recordEncoded(credential *app.EncodedCredential) {
	behavior.mu.Lock()
	defer behavior.mu.Unlock()
	behavior.encodedValues = append(behavior.encodedValues, credential)
}

func (behavior *testCodecBehavior) recordDecodedEnvelope(credential *app.EncodedCredential) {
	behavior.mu.Lock()
	defer behavior.mu.Unlock()
	behavior.decodedEnvelopes = append(behavior.decodedEnvelopes, credential)
}

func (behavior *testCodecBehavior) recordedDecoded() []*testCredential {
	behavior.mu.Lock()
	defer behavior.mu.Unlock()
	return append([]*testCredential(nil), behavior.decodedValues...)
}

func (behavior *testCodecBehavior) recordedEncoded() []*app.EncodedCredential {
	behavior.mu.Lock()
	defer behavior.mu.Unlock()
	return append([]*app.EncodedCredential(nil), behavior.encodedValues...)
}

func (behavior *testCodecBehavior) recordedDecodedEnvelopes() []*app.EncodedCredential {
	behavior.mu.Lock()
	defer behavior.mu.Unlock()
	return append([]*app.EncodedCredential(nil), behavior.decodedEnvelopes...)
}

func (behavior *testCodecBehavior) recordedAccounts(source []accounts.Account) []accounts.Account {
	behavior.mu.Lock()
	defer behavior.mu.Unlock()
	return append([]accounts.Account(nil), source...)
}

func (behavior *testCodecBehavior) resetContexts() {
	behavior.mu.Lock()
	defer behavior.mu.Unlock()
	behavior.encodeAccounts = nil
	behavior.decodeAccounts = nil
	behavior.validateAccounts = nil
}

func (resolver *testResolver) recordedProviders() []accounts.ProviderID {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	return append([]accounts.ProviderID(nil), resolver.providers...)
}

func (resolver *testResolver) resetProviders() {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	resolver.providers = nil
}

func TestGoldenMinimumAndFullRoundTrip(t *testing.T) {
	t.Parallel()
	codec, behavior := newTestCodec(t, &testCodecBehavior{})
	mgmt, err := app.NewManagementCredential([]byte(testManagementKeyRaw))
	if err != nil {
		t.Fatal(err)
	}
	defer mgmt.Dispose()
	minimum := app.StateSnapshot{SchemaVersion: 2, Revision: 1, ManagementCredential: mgmt}
	encoded, err := codec.Encode(minimum)
	if err != nil {
		t.Fatalf("Encode(minimum) error = %v", err)
	}
	if string(encoded) != minimumGolden {
		t.Fatalf("minimum golden mismatch:\n%s", encoded)
	}
	decoded, err := codec.Decode(encoded)
	if err != nil || decoded.SchemaVersion != 2 || decoded.Revision != 1 || len(decoded.Accounts) != 0 || len(decoded.PlatformCredentials) != 0 {
		t.Fatalf("minimum Decode() mismatch: %v", err)
	}
	decoded.Dispose()

	full := validSnapshot(t)
	defer full.Dispose()
	encoded, err = codec.Encode(full)
	if err != nil {
		t.Fatalf("Encode(full) error = %v", err)
	}
	if string(encoded) != fullGolden {
		t.Fatal("full golden bytes mismatch")
	}
	decoded, err = codec.Decode(encoded)
	if err != nil {
		t.Fatalf("Decode(full) error = %v", err)
	}
	defer decoded.Dispose()
	reencoded, err := codec.Encode(decoded)
	if err != nil || !bytes.Equal(encoded, reencoded) {
		t.Fatal("Decode/Encode round-trip was not byte-stable")
	}
	if behavior.validateCalls.Load() < 3 {
		t.Fatal("credential validation was not called on encode and decode paths")
	}

	// Legacy v1 documents remain readable for migration, while v1 encoding is rejected.
	legacyDecoded, err := codec.Decode([]byte(legacyV1FullGolden))
	if err != nil {
		t.Fatalf("Decode(legacyV1FullGolden) error = %v", err)
	}
	defer legacyDecoded.Dispose()
	if legacyDecoded.SchemaVersion != 1 || legacyDecoded.Revision != 7 ||
		len(legacyDecoded.Accounts) != 1 || len(legacyDecoded.PlatformCredentials) != 1 {
		t.Fatalf("Decode(legacyV1FullGolden) mismatch: %+v", legacyDecoded)
	}
	_, err = codec.Encode(legacyDecoded)
	assertStateCode(t, err, CodeStateInvalidValue)
}

func TestCanonicalOrderingNormalizationAndNoMutation(t *testing.T) {
	t.Parallel()
	codec, _ := newTestCodec(t, &testCodecBehavior{})
	snapshot := twoAccountSnapshot(t)
	originalAccounts := accountOrder(snapshot.Accounts)
	originalPlatforms := platformOrder(snapshot.PlatformCredentials)
	canonical, err := codec.Encode(snapshot)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	if !equalStrings(accountOrder(snapshot.Accounts), originalAccounts) ||
		!equalStrings(platformOrder(snapshot.PlatformCredentials), originalPlatforms) {
		t.Fatal("Encode mutated caller slice order")
	}

	var persisted persistentStateV2
	if err := json.Unmarshal(canonical, &persisted); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	slices.Reverse(persisted.Accounts)
	slices.Reverse(persisted.PlatformCredentials)
	noncanonical, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil {
		t.Fatalf("json.MarshalIndent() error = %v", err)
	}
	noncanonical = append(noncanonical, '\n')
	inputCopy := bytes.Clone(noncanonical)
	decoded, err := codec.Decode(noncanonical)
	if err != nil {
		t.Fatalf("Decode(noncanonical) error = %v", err)
	}
	if !bytes.Equal(noncanonical, inputCopy) {
		t.Fatal("Decode mutated input bytes")
	}
	if !sort.StringsAreSorted(accountOrder(decoded.Accounts)) ||
		!sort.StringsAreSorted(platformOrder(decoded.PlatformCredentials)) {
		t.Fatal("Decode did not normalize array order")
	}
	reencoded, err := codec.Encode(decoded)
	if err != nil || !bytes.Equal(reencoded, canonical) {
		t.Fatal("normalized encode was not canonical")
	}
}

func TestCredentialContextPropagationAndResolverSelection(t *testing.T) {
	t.Parallel()
	behavior := &testCodecBehavior{}
	resolver := &testResolver{codec: &testCredentialCodec{behavior: behavior}}
	codec, err := NewCodec(resolver)
	if err != nil {
		t.Fatalf("NewCodec() error = %v", err)
	}
	snapshot := twoAccountSnapshot(t)

	encoded, err := codec.Encode(snapshot)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	assertAccountContextSet(t, behavior.recordedAccounts(behavior.encodeAccounts), snapshot.Accounts)
	assertAccountContextSet(t, behavior.recordedAccounts(behavior.validateAccounts), snapshot.Accounts)
	assertProviderSet(t, resolver.recordedProviders(), snapshot.Accounts)

	behavior.resetContexts()
	resolver.resetProviders()
	decoded, err := codec.Decode(encoded)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	assertAccountContextSet(t, behavior.recordedAccounts(behavior.decodeAccounts), decoded.Accounts)
	assertAccountContextSet(t, behavior.recordedAccounts(behavior.validateAccounts), decoded.Accounts)
	assertProviderSet(t, resolver.recordedProviders(), decoded.Accounts)
}

func TestDecodeRejectsInvalidOuterMetadataBeforeResolver(t *testing.T) {
	t.Parallel()
	resolver := &testResolver{panic: true}
	codec, err := NewCodec(resolver)
	if err != nil {
		t.Fatalf("NewCodec() error = %v", err)
	}
	input := strings.Replace(compactFullState(), `"account_id":"account-a"`, `"account_id":"/invalid"`, 1)

	_, err = codec.Decode([]byte(input))
	assertStateCode(t, err, CodeStateInvalidValue)
	if providers := resolver.recordedProviders(); len(providers) != 0 {
		t.Fatalf("resolver called before outer metadata validation: %v", providers)
	}
}

func TestStrictJSONClassifications(t *testing.T) {
	t.Parallel()
	codec, _ := newTestCodec(t, &testCodecBehavior{})
	valid := compactFullState()
	tests := []struct {
		name  string
		input string
		code  Code
	}{
		{name: "empty", input: "", code: CodeStateCorrupt},
		{name: "truncated", input: valid[:len(valid)-2], code: CodeStateCorrupt},
		{name: "malformed", input: `{]`, code: CodeStateCorrupt},
		{name: "duplicate top", input: strings.Replace(valid, `"revision":7`, `"revision":7,"revision":7`, 1), code: CodeStateDuplicateField},
		{name: "duplicate account", input: strings.Replace(valid, `"account_id":"account-a","provider_id"`, `"account_id":"account-a","account_id":"account-a","provider_id"`, 1), code: CodeStateDuplicateField},
		{name: "duplicate envelope", input: strings.Replace(valid, `"version":1,"payload"`, `"version":1,"version":1,"payload"`, 1), code: CodeStateDuplicateField},
		{name: "duplicate payload", input: strings.Replace(valid, `"token":"`+testCredentialSentinel+`"`, `"token":"`+testCredentialSentinel+`","token":"`+testCredentialSentinel+`"`, 1), code: CodeStateDuplicateField},
		{name: "duplicate platform", input: strings.Replace(valid, `"platform_id":"platform-a","generation"`, `"platform_id":"platform-a","platform_id":"platform-a","generation"`, 1), code: CodeStateDuplicateField},
		{name: "unknown top", input: strings.Replace(valid, `"revision":7`, `"unknown":1,"revision":7`, 1), code: CodeStateUnknownField},
		{name: "legacy empty preferred accounts", input: strings.Replace(valid, `"revision":7`, `"revision":7,"preferred_accounts":[]`, 1), code: CodeStateUnknownField},
		{name: "legacy nonempty preferred accounts", input: strings.Replace(valid, `"revision":7`, `"revision":7,"preferred_accounts":[{"provider_id":"provider-a","account_id":"account-a"}]`, 1), code: CodeStateUnknownField},
		{name: "unknown account", input: strings.Replace(valid, `"account_id":"account-a","provider_id"`, `"unknown":1,"account_id":"account-a","provider_id"`, 1), code: CodeStateUnknownField},
		{name: "unknown envelope", input: strings.Replace(valid, `"version":1,"payload"`, `"unknown":1,"version":1,"payload"`, 1), code: CodeStateUnknownField},
		{name: "unknown platform", input: strings.Replace(valid, `"platform_id":"platform-a","generation"`, `"unknown":1,"platform_id":"platform-a","generation"`, 1), code: CodeStateUnknownField},
		{name: "payload unknown owned by codec", input: strings.Replace(valid, `"token":"`+testCredentialSentinel+`"`, `"token":"`+testCredentialSentinel+`","unknown":1`, 1), code: CodeStateCredentialInvalid},
		{name: "second value", input: valid + `{}`, code: CodeStateTrailingData},
		{name: "trailing garbage", input: valid + `x`, code: CodeStateTrailingData},
		{name: "missing accounts", input: `{"schema_version":1,"revision":1,"platform_credentials":[]}`, code: CodeStateInvalidValue},
		{name: "missing platform credentials", input: `{"schema_version":1,"revision":1,"accounts":[]}`, code: CodeStateInvalidValue},
		{name: "missing account field", input: strings.Replace(valid, `"display_label":"Account A",`, "", 1), code: CodeStateInvalidValue},
		{name: "null accounts", input: `{"schema_version":1,"revision":1,"accounts":null,"platform_credentials":[]}`, code: CodeStateInvalidValue},
		{name: "null platform credentials", input: `{"schema_version":1,"revision":1,"accounts":[],"platform_credentials":null}`, code: CodeStateInvalidValue},
		{name: "null scalar", input: strings.Replace(valid, `"revision":7`, `"revision":null`, 1), code: CodeStateInvalidValue},
		{name: "null credential", input: strings.Replace(valid, `"credential":{"version"`, `"credential":null,"discard":{"version"`, 1), code: CodeStateInvalidValue},
		{name: "null payload", input: strings.Replace(valid, `"payload":{"token":"`+testCredentialSentinel+`"}`, `"payload":null`, 1), code: CodeStateInvalidValue},
		{name: "unsupported schema", input: strings.Replace(valid, `"schema_version":2`, `"schema_version":3`, 1), code: CodeStateUnsupportedVersion},
		{name: "fractional schema", input: strings.Replace(valid, `"schema_version":2`, `"schema_version":2.5`, 1), code: CodeStateInvalidValue},
		{name: "negative schema", input: strings.Replace(valid, `"schema_version":2`, `"schema_version":-1`, 1), code: CodeStateInvalidValue},
		{name: "overflow schema", input: strings.Replace(valid, `"schema_version":2`, `"schema_version":18446744073709551616`, 1), code: CodeStateInvalidValue},
		{name: "fractional revision", input: strings.Replace(valid, `"revision":7`, `"revision":1.5`, 1), code: CodeStateInvalidValue},
		{name: "negative revision", input: strings.Replace(valid, `"revision":7`, `"revision":-1`, 1), code: CodeStateInvalidValue},
		{name: "zero revision", input: strings.Replace(valid, `"revision":7`, `"revision":0`, 1), code: CodeStateInvalidValue},
		{name: "overflow revision", input: strings.Replace(valid, `"revision":7`, `"revision":18446744073709551616`, 1), code: CodeStateInvalidValue},
		{name: "zero credential version", input: strings.Replace(valid, `"version":1`, `"version":0`, 1), code: CodeStateInvalidValue},
		{name: "negative credential version", input: strings.Replace(valid, `"version":1`, `"version":-1`, 1), code: CodeStateInvalidValue},
		{name: "fractional credential version", input: strings.Replace(valid, `"version":1`, `"version":1.5`, 1), code: CodeStateInvalidValue},
		{name: "overflow credential version", input: strings.Replace(valid, `"version":1`, `"version":4294967296`, 1), code: CodeStateInvalidValue},
		{name: "zero account generation", input: strings.Replace(valid, `"credential_generation":1`, `"credential_generation":0`, 1), code: CodeStateInvalidValue},
		{name: "negative account generation", input: strings.Replace(valid, `"credential_generation":1`, `"credential_generation":-1`, 1), code: CodeStateInvalidValue},
		{name: "fractional account generation", input: strings.Replace(valid, `"credential_generation":1`, `"credential_generation":1.5`, 1), code: CodeStateInvalidValue},
		{name: "overflow account generation", input: strings.Replace(valid, `"credential_generation":1`, `"credential_generation":18446744073709551616`, 1), code: CodeStateInvalidValue},
		{name: "zero platform generation", input: strings.Replace(valid, `"generation":1`, `"generation":0`, 1), code: CodeStateInvalidValue},
		{name: "negative platform generation", input: strings.Replace(valid, `"generation":1`, `"generation":-1`, 1), code: CodeStateInvalidValue},
		{name: "fractional platform generation", input: strings.Replace(valid, `"generation":1`, `"generation":1.5`, 1), code: CodeStateInvalidValue},
		{name: "overflow platform generation", input: strings.Replace(valid, `"generation":1`, `"generation":18446744073709551616`, 1), code: CodeStateInvalidValue},
		{name: "invalid account id", input: strings.Replace(valid, `"account_id":"account-a"`, `"account_id":"/invalid"`, 1), code: CodeStateInvalidValue},
		{name: "invalid provider id", input: strings.Replace(valid, `"provider_id":"provider-a"`, `"provider_id":"Invalid"`, 1), code: CodeStateInvalidValue},
		{name: "invalid platform id", input: strings.Replace(valid, `"platform_id":"platform-a"`, `"platform_id":"Invalid"`, 1), code: CodeStateInvalidValue},
		{name: "invalid enum", input: strings.Replace(valid, `"authentication_state":"ready"`, `"authentication_state":"other"`, 1), code: CodeStateInvalidValue},
		{name: "ready scope unavailable coupling", input: strings.Replace(valid, `"setup_reason":null`, `"setup_reason":"scope_unavailable"`, 1), code: CodeStateInvalidValue},
		{name: "incomplete null coupling", input: strings.Replace(valid, `"setup_state":"ready"`, `"setup_state":"setup_incomplete"`, 1), code: CodeStateInvalidValue},
		{name: "legacy project unavailable", input: strings.Replace(valid, `"setup_state":"ready","setup_reason":null`, `"setup_state":"setup_incomplete","setup_reason":"project_unavailable"`, 1), code: CodeStateInvalidValue},
		{name: "invalid timestamp", input: strings.Replace(valid, `"created_at":"2026-07-13T12:00:00Z"`, `"created_at":"2026-07-13T15:00:00+03:00"`, 1), code: CodeStateInvalidValue},
		{name: "timestamp ordering", input: strings.Replace(valid, `"created_at":"2026-07-13T12:00:00Z"`, `"created_at":"2026-07-13T13:00:00Z"`, 1), code: CodeStateInvalidValue},
		{name: "padded gateway", input: strings.Replace(valid, `MDEyMzQ1Njc4OWFiY2RlZg`, `MDEyMzQ1Njc4OWFiY2RlZg==`, 1), code: CodeStateInvalidValue},
		{name: "standard alphabet gateway", input: strings.Replace(valid, `MDEyMzQ1Njc4OWFiY2RlZg`, `++++++++++++++++++++++`, 1), code: CodeStateInvalidValue},
		{name: "short gateway", input: strings.Replace(valid, `MDEyMzQ1Njc4OWFiY2RlZg`, `c2hvcnQ`, 1), code: CodeStateInvalidValue},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := codec.Decode([]byte(test.input))
			assertStateCode(t, err, test.code)
			if err != nil && strings.Contains(err.Error(), testCredentialSentinel) {
				t.Fatal("error leaked credential sentinel")
			}
		})
	}
}

func TestScopeUnavailableDecodeContract(t *testing.T) {
	t.Parallel()
	codec, _ := newTestCodec(t, &testCodecBehavior{})
	document := strings.Replace(
		compactFullState(),
		`"setup_state":"ready","setup_reason":null`,
		`"setup_state":"setup_incomplete","setup_reason":"scope_unavailable"`,
		1,
	)
	decoded, err := codec.Decode([]byte(document))
	if err != nil {
		t.Fatalf("Decode(scope_unavailable) error = %v", err)
	}
	if decoded.Accounts[0].Account.SetupState != accounts.SetupIncomplete ||
		decoded.Accounts[0].Account.SetupReason != accounts.SetupReasonScopeUnavailable {
		t.Fatal("Decode(scope_unavailable) did not preserve setup state and reason")
	}
}

func TestDocumentAndPayloadBounds(t *testing.T) {
	t.Parallel()
	codec, _ := newTestCodec(t, &testCodecBehavior{})
	minimum := []byte(`{"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[]}`)
	boundary := append(bytes.Clone(minimum), bytes.Repeat([]byte(" "), maxStateBytes-len(minimum))...)
	if snap, err := codec.Decode(boundary); err != nil {
		t.Fatalf("file-size boundary rejected: %v", err)
	} else {
		snap.Dispose()
	}
	assertDecodeCode(t, codec, append(boundary, ' '), CodeStateTooLarge)

	arrayCases := []struct {
		field string
		limit int
	}{
		{field: "accounts", limit: maxAccounts},
		{field: "platform_credentials", limit: maxPlatformCredentials},
	}
	for _, test := range arrayCases {
		atLimit := stateWithArray(test.field, test.limit)
		if snap, err := codec.Decode([]byte(atLimit)); err != nil {
			t.Fatalf("%s boundary rejected: %v", test.field, err)
		} else {
			snap.Dispose()
		}
		assertDecodeCode(t, codec, []byte(stateWithArray(test.field, test.limit+1)), CodeStateTooLarge)
	}

	assertArbitraryBoundary(t, nestedArrays(maxDocumentDepth), nestedArrays(maxDocumentDepth+1))
	assertArbitraryBoundary(t, numericArray(maxDocumentTokens-2), numericArray(maxDocumentTokens-1))
	assertArbitraryBoundary(t, objectWithKeys(maxDocumentKeys, "k"), objectWithKeys(maxDocumentKeys+1, "k"))
	assertArbitraryBoundary(t, `{"`+strings.Repeat("k", maxObjectKeyBytes)+`":0}`, `{"`+strings.Repeat("k", maxObjectKeyBytes+1)+`":0}`)
	assertArbitraryBoundary(t, `"`+strings.Repeat("s", maxStringTokenBytes)+`"`, `"`+strings.Repeat("s", maxStringTokenBytes+1)+`"`)

	assertPayloadBoundary(t, payloadWithDepth(maxCredentialPayloadDepth), payloadWithDepth(maxCredentialPayloadDepth+1))
	assertPayloadBoundary(t, payloadWithTokens(maxCredentialPayloadTokens), payloadWithTokens(maxCredentialPayloadTokens+1))
	assertPayloadBoundary(t, objectWithKeys(maxCredentialPayloadKeys, "p"), objectWithKeys(maxCredentialPayloadKeys+1, "p"))
	assertPayloadBoundary(t, payloadWithSize(maxCredentialPayloadEncoded), payloadWithSize(maxCredentialPayloadEncoded+1))
	if _, err := scanStateDocument([]byte(stateWithPayloads(
		payloadWithTokens(maxCredentialPayloadTokens),
		payloadWithTokens(maxCredentialPayloadTokens),
	))); err != nil {
		t.Fatalf("individually bounded credential payloads rejected cumulatively: %v", err)
	}
}

func TestReferentialAndDuplicateInvariants(t *testing.T) {
	t.Parallel()
	codec, _ := newTestCodec(t, &testCodecBehavior{})
	tests := []struct {
		name   string
		mutate func(*app.StateSnapshot)
	}{
		{name: "duplicate account", mutate: func(snapshot *app.StateSnapshot) { snapshot.Accounts = append(snapshot.Accounts, snapshot.Accounts[0]) }},
		{name: "duplicate platform", mutate: func(snapshot *app.StateSnapshot) {
			snapshot.PlatformCredentials = append(snapshot.PlatformCredentials, snapshot.PlatformCredentials[0])
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			snapshot := validSnapshot(t)
			test.mutate(&snapshot)
			_, err := codec.Encode(snapshot)
			assertStateCode(t, err, CodeStateInvalidValue)
		})
	}

	t.Run("scope unavailable remains valid when setup is incomplete", func(t *testing.T) {
		t.Parallel()
		snapshot := validSnapshot(t)
		snapshot.Accounts[0].Account.SetupState = accounts.SetupIncomplete
		snapshot.Accounts[0].Account.SetupReason = accounts.SetupReasonScopeUnavailable
		if _, err := codec.Encode(snapshot); err != nil {
			t.Fatalf("valid incomplete setup rejected: %v", err)
		}
	})
}

func TestCredentialFailureClassificationAndValidation(t *testing.T) {
	t.Parallel()
	secretCause := errors.New("provider failure " + testCredentialSentinel)
	tests := []struct {
		name     string
		behavior *testCodecBehavior
		encode   bool
	}{
		{name: "decode failure", behavior: &testCodecBehavior{decodeError: secretCause}},
		{name: "decode validate failure", behavior: &testCodecBehavior{validateError: secretCause}},
		{name: "nil decoded credential", behavior: &testCodecBehavior{returnNilDecoded: true}},
		{name: "typed nil decoded credential", behavior: &testCodecBehavior{returnTypedNil: true}},
		{name: "encode validate failure", behavior: &testCodecBehavior{validateError: secretCause}, encode: true},
		{name: "encode failure", behavior: &testCodecBehavior{encodeError: secretCause}, encode: true},
		{name: "nil encoded credential", behavior: &testCodecBehavior{returnNilEncoded: true}, encode: true},
		{name: "malformed encoded payload", behavior: &testCodecBehavior{encodedPayload: []byte(`[]`)}, encode: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			codec, _ := newTestCodec(t, test.behavior)
			var err error
			if test.encode {
				_, err = codec.Encode(validSnapshot(t))
			} else {
				_, err = codec.Decode([]byte(fullGolden))
			}
			assertStateCode(t, err, CodeStateCredentialInvalid)
			if strings.Contains(err.Error(), testCredentialSentinel) {
				t.Fatal("credential error leaked provider sentinel")
			}
		})
	}

	panicTests := []struct {
		name     string
		behavior *testCodecBehavior
		encode   bool
	}{
		{name: "decode panic", behavior: &testCodecBehavior{decodePanic: true}},
		{name: "decode validate panic", behavior: &testCodecBehavior{validatePanic: true}},
		{name: "encode validate panic", behavior: &testCodecBehavior{validatePanic: true}, encode: true},
		{name: "encode panic", behavior: &testCodecBehavior{encodePanic: true}, encode: true},
	}
	for _, test := range panicTests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			codec, _ := newTestCodec(t, test.behavior)
			panicked := false
			func() {
				defer func() {
					if recover() != nil {
						panicked = true
					}
				}()
				if test.encode {
					_, _ = codec.Encode(validSnapshot(t))
				} else {
					_, _ = codec.Decode([]byte(fullGolden))
				}
			}()
			if !panicked {
				t.Fatal("codec panic did not propagate")
			}
		})
	}

	missingResolvers := []app.CredentialResolver{
		&testResolver{},
		&testResolver{err: secretCause},
	}
	for _, resolver := range missingResolvers {
		codec, err := NewCodec(resolver)
		if err != nil {
			t.Fatalf("NewCodec() error = %v", err)
		}
		_, err = codec.Decode([]byte(fullGolden))
		assertStateCode(t, err, CodeStateCodecUnavailable)
	}
	t.Run("resolver panic propagates", func(t *testing.T) {
		t.Parallel()
		codec, err := NewCodec(&testResolver{panic: true})
		if err != nil {
			t.Fatalf("NewCodec() error = %v", err)
		}
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_, _ = codec.Decode([]byte(fullGolden))
		}()
		if !panicked {
			t.Fatal("resolver panic did not propagate")
		}
	})

	codec, _ := newTestCodec(t, &testCodecBehavior{})
	snapshot := validSnapshot(t)
	var typedNil *testCredential
	snapshot.Accounts[0].Credential = typedNil
	_, err := codec.Encode(snapshot)
	assertStateCode(t, err, CodeStateInvalidValue)

	t.Run("decode rejects typed nil before provider validate", func(t *testing.T) {
		t.Parallel()
		behavior := &testCodecBehavior{returnTypedNil: true}
		decodeCodec, _ := newTestCodec(t, behavior)
		_, decodeErr := decodeCodec.Decode([]byte(fullGolden))
		assertStateCode(t, decodeErr, CodeStateCredentialInvalid)
		if behavior.validateCalls.Load() != 0 {
			t.Fatalf("Decode called provider Validate %d times for typed-nil credential", behavior.validateCalls.Load())
		}
	})
}

func TestCredentialPayloadCleanupOwnership(t *testing.T) {
	t.Parallel()

	t.Run("cleanup helper zeros every payload", func(t *testing.T) {
		first := []byte(`{"token":"` + testCredentialSentinel + `-first"}`)
		second := []byte(`{"token":"` + testCredentialSentinel + `-second"}`)
		accounts := []persistentAccount{
			{Credential: persistentCredential{Payload: json.RawMessage(first)}},
			{Credential: persistentCredential{Payload: json.RawMessage(second)}},
		}

		zeroPersistentCredentialPayloads(accounts)

		assertZeroed(t, first)
		assertZeroed(t, second)
		if accounts[0].Credential.Payload != nil || accounts[1].Credential.Payload != nil {
			t.Fatal("cleanup retained a persistence payload reference")
		}
	})

	t.Run("marshal success preserves output then zeros source", func(t *testing.T) {
		payload := []byte(`{"token":"` + testCredentialSentinel + `"}`)
		persisted := persistentStateWithPayload(payload)

		output, err := marshalPersistentStateV2(&persisted)
		if err != nil {
			t.Fatalf("marshalPersistentStateV2() error = %v", err)
		}
		if !bytes.Contains(output, []byte(testCredentialSentinel)) {
			t.Fatal("canonical output lost the credential payload")
		}
		assertZeroed(t, payload)
		if persisted.Accounts[0].Credential.Payload != nil {
			t.Fatal("marshal cleanup retained a persistence payload reference")
		}
	})

	t.Run("marshal error zeros source", func(t *testing.T) {
		payload := []byte(`{`)
		persisted := persistentStateWithPayload(payload)

		_, err := marshalPersistentStateV2(&persisted)
		assertStateCode(t, err, CodeStateInvalidValue)
		assertZeroed(t, payload)
		if persisted.Accounts[0].Credential.Payload != nil {
			t.Fatal("marshal error cleanup retained a persistence payload reference")
		}
	})

	t.Run("marshal oversize and scan failure zero source payload", func(t *testing.T) {
		oversizeToken := strings.Repeat("a", maxStateBytes)
		oversizePayload := []byte(`{"token":"` + oversizeToken + `"}`)
		oversizePersisted := persistentStateWithPayload(oversizePayload)
		if _, err := marshalPersistentStateV2(&oversizePersisted); err == nil {
			t.Fatal("expected oversize marshalPersistentStateV2 to fail")
		} else {
			assertStateCode(t, err, CodeStateTooLarge)
		}
		assertZeroed(t, oversizePayload)

		scanFailPayload := []byte(`{"token":"` + testCredentialSentinel + `"}`)
		scanFailPersisted := persistentStateWithPayload(scanFailPayload)
		scanFailPersisted.SchemaVersion = 99
		if _, err := marshalPersistentStateV2(&scanFailPersisted); err == nil {
			t.Fatal("expected invalid schema_version to fail scanStateDocument")
		} else {
			assertStateCode(t, err, CodeStateUnsupportedVersion)
		}
		assertZeroed(t, scanFailPayload)
	})

	t.Run("appendFinalNewline zeros old backing array on reallocation", func(t *testing.T) {
		exact := make([]byte, len(testCredentialSentinel))
		copy(exact, testCredentialSentinel)
		if len(exact) != cap(exact) {
			t.Fatalf("expected cap==len, got len=%d cap=%d", len(exact), cap(exact))
		}
		out := appendFinalNewline(exact)
		if string(out) != testCredentialSentinel+"\n" {
			t.Fatalf("unexpected output: %q", out)
		}
		assertZeroed(t, exact)

		spare := make([]byte, len(testCredentialSentinel), len(testCredentialSentinel)+1)
		copy(spare, testCredentialSentinel)
		inPlace := appendFinalNewline(spare)
		if string(inPlace) != testCredentialSentinel+"\n" {
			t.Fatalf("unexpected in-place output: %q", inPlace)
		}
		if &inPlace[0] != &spare[0] {
			t.Fatal("expected in-place append when spare capacity exists")
		}
	})

	t.Run("decode preserves caller input on provider failure", func(t *testing.T) {
		codec, _ := newTestCodec(t, &testCodecBehavior{decodeError: errors.New("provider failure")})
		input := []byte(fullGolden)
		original := bytes.Clone(input)

		_, err := codec.Decode(input)
		assertStateCode(t, err, CodeStateCredentialInvalid)
		if !bytes.Equal(input, original) {
			t.Fatal("Decode mutated caller-owned input on provider failure")
		}
	})
}

func TestCredentialLifecycleCleanupOwnership(t *testing.T) {
	t.Parallel()
	sourceCodec, _ := newTestCodec(t, &testCodecBehavior{})
	document, err := sourceCodec.Encode(twoAccountSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		behavior *testCodecBehavior
		resolver func(*testCodecBehavior) *testResolver
	}{
		{
			name:     "later resolver failure",
			behavior: &testCodecBehavior{},
			resolver: func(behavior *testCodecBehavior) *testResolver {
				return &testResolver{codec: &testCredentialCodec{behavior: behavior}, failProvider: "provider-b"}
			},
		},
		{
			name:     "later decode failure",
			behavior: &testCodecBehavior{decodeFailureAt: 2},
			resolver: func(behavior *testCodecBehavior) *testResolver {
				return &testResolver{codec: &testCredentialCodec{behavior: behavior}}
			},
		},
		{
			name:     "later validation failure",
			behavior: &testCodecBehavior{validateFailureAt: 2},
			resolver: func(behavior *testCodecBehavior) *testResolver {
				return &testResolver{codec: &testCredentialCodec{behavior: behavior}}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			codec, err := NewCodec(test.resolver(test.behavior))
			if err != nil {
				t.Fatal(err)
			}
			_, err = codec.Decode(document)
			if err == nil {
				t.Fatal("partial decode failure was accepted")
			}
			decoded := test.behavior.recordedDecoded()
			if len(decoded) == 0 {
				t.Fatal("test did not decode an owned credential before failure")
			}
			assertDisposedCredentials(t, decoded)
			assertDisposedEncodedCredentials(t, test.behavior.recordedDecodedEnvelopes())
		})
	}

	t.Run("successful snapshot transfers ownership", func(t *testing.T) {
		behavior := &testCodecBehavior{}
		codec, _ := newTestCodec(t, behavior)
		snapshot, err := codec.Decode(document)
		if err != nil {
			t.Fatal(err)
		}
		for _, credential := range behavior.recordedDecoded() {
			if credential.disposed.Load() || credential.token == "" {
				t.Fatal("successful decode disposed snapshot-owned credential")
			}
		}
		assertDisposedEncodedCredentials(t, behavior.recordedDecodedEnvelopes())
		snapshot.Dispose()
		assertDisposedCredentials(t, behavior.recordedDecoded())
	})

	t.Run("encode and comparison dispose temporaries only", func(t *testing.T) {
		behavior := &testCodecBehavior{}
		codec, _ := newTestCodec(t, behavior)
		snapshot := validSnapshot(t)
		callerCredential := snapshot.Accounts[0].Credential.(*testCredential)
		if _, err := codec.Encode(snapshot); err != nil {
			t.Fatal(err)
		}
		for _, encoded := range behavior.recordedEncoded() {
			if encoded.Validate() == nil || encoded.Version() != 0 {
				t.Fatal("state encode retained a usable encoded credential")
			}
		}
		if callerCredential.disposed.Load() || callerCredential.token == "" {
			t.Fatal("state encode disposed caller-owned credential")
		}

		behavior = &testCodecBehavior{}
		codec, _ = newTestCodec(t, behavior)
		left := &testCredential{token: testCredentialSentinel}
		right := &testCredential{token: testCredentialSentinel}
		account := snapshot.Accounts[0].Account
		equal, err := codec.credentialsEqual(account, left, account, right)
		if err != nil || !equal {
			t.Fatalf("credentialsEqual() = %v, %v", equal, err)
		}
		for _, encoded := range behavior.recordedEncoded() {
			if encoded.Validate() == nil || encoded.Version() != 0 {
				t.Fatal("credential comparison retained a usable encoded credential")
			}
		}
		if left.disposed.Load() || right.disposed.Load() {
			t.Fatal("credential comparison disposed caller-owned credential")
		}

		behavior = &testCodecBehavior{encodedPayload: []byte(`[]`)}
		codec, _ = newTestCodec(t, behavior)
		failedCaller := validSnapshot(t).Accounts[0].Credential.(*testCredential)
		failedSnapshot := validSnapshot(t)
		failedSnapshot.Accounts[0].Credential = failedCaller
		if _, err := codec.Encode(failedSnapshot); err == nil {
			t.Fatal("malformed encoded payload was accepted")
		}
		for _, encoded := range behavior.recordedEncoded() {
			if encoded.Validate() == nil || encoded.Version() != 0 {
				t.Fatal("failed state encode retained a usable encoded credential")
			}
		}
		if failedCaller.disposed.Load() {
			t.Fatal("failed state encode disposed caller-owned credential")
		}

		behavior = &testCodecBehavior{encodedPayload: []byte(`[]`)}
		codec, _ = newTestCodec(t, behavior)
		left = &testCredential{token: testCredentialSentinel}
		right = &testCredential{token: testCredentialSentinel}
		if _, err := codec.credentialsEqual(account, left, account, right); err == nil {
			t.Fatal("malformed comparison payload was accepted")
		}
		for _, encoded := range behavior.recordedEncoded() {
			if encoded.Validate() == nil || encoded.Version() != 0 {
				t.Fatal("failed comparison retained a usable encoded credential")
			}
		}
		if left.disposed.Load() || right.disposed.Load() {
			t.Fatal("failed comparison disposed caller-owned credential")
		}
	})
}

func assertDisposedCredentials(t *testing.T, credentials []*testCredential) {
	t.Helper()
	for _, credential := range credentials {
		if !credential.disposed.Load() || credential.token != "" {
			t.Fatal("state codec retained an owned credential after failure")
		}
	}
}

func assertDisposedEncodedCredentials(t *testing.T, credentials []*app.EncodedCredential) {
	t.Helper()
	for _, credential := range credentials {
		if credential != nil && (credential.Validate() == nil || credential.Version() != 0) {
			t.Fatal("state codec retained a usable encoded credential")
		}
	}
}

func TestCredentialCanonicalComparison(t *testing.T) {
	t.Parallel()
	codec, behavior := newTestCodec(t, &testCodecBehavior{})
	accountA := validSnapshot(t).Accounts[0].Account
	providerB, _ := accounts.ParseProviderID("provider-b")
	accountB := accountA
	accountB.ProviderID = providerB
	accountContextB := accountA
	accountContextB.ID, _ = accounts.ParseAccountID("account-b")

	equal, err := codec.credentialsEqual(
		accountA,
		&testCredential{token: testCredentialSentinel},
		accountA,
		&testCredential{token: testCredentialSentinel},
	)
	if err != nil || !equal {
		t.Fatalf("equivalent canonical credentials mismatch: %v", err)
	}
	behavior.resetContexts()
	equal, err = codec.credentialsEqual(
		accountA,
		&testCredential{token: testCredentialSentinel},
		accountContextB,
		&testCredential{token: testCredentialSentinel},
	)
	if err != nil || !equal {
		t.Fatalf("credential comparison with distinct contexts mismatch: %v", err)
	}
	assertAccountContextSet(t, behavior.recordedAccounts(behavior.encodeAccounts), []app.StateAccount{
		{Account: accountA},
		{Account: accountContextB},
	})
	assertAccountContextSet(t, behavior.recordedAccounts(behavior.validateAccounts), []app.StateAccount{
		{Account: accountA},
		{Account: accountContextB},
	})
	equal, err = codec.credentialsEqual(
		accountA,
		&testCredential{token: testCredentialSentinel},
		accountA,
		&testCredential{token: testCredentialSentinel + "-changed"},
	)
	if err != nil || equal {
		t.Fatalf("different canonical credentials matched: %v", err)
	}
	equal, err = codec.credentialsEqual(
		accountA,
		&testCredential{token: testCredentialSentinel},
		accountB,
		&testCredential{token: testCredentialSentinel},
	)
	if err != nil || equal {
		t.Fatalf("different provider incarnations matched: %v", err)
	}
}

func TestNilCodecZeroSnapshotDeterminismAndSafety(t *testing.T) {
	t.Parallel()
	if _, err := NewCodec(nil); stateCode(err) != CodeStateCodecUnavailable {
		t.Fatal("nil resolver accepted")
	}
	var nilCodec *Codec
	assertNoPanic(t, func() {
		_, err := nilCodec.Decode([]byte(minimumGolden))
		assertStateCode(t, err, CodeStateCodecUnavailable)
		_, err = nilCodec.Encode(app.StateSnapshot{SchemaVersion: 1, Revision: 1})
		assertStateCode(t, err, CodeStateCodecUnavailable)
	})

	codec, _ := newTestCodec(t, &testCodecBehavior{})
	if _, err := codec.Encode(app.StateSnapshot{}); stateCode(err) != CodeStateInvalidValue {
		t.Fatal("zero snapshot accepted")
	}
	snapshot := validSnapshot(t)
	first, err := codec.Encode(snapshot)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	second, err := codec.Encode(snapshot)
	if err != nil || !bytes.Equal(first, second) {
		t.Fatal("Encode was not deterministic")
	}
}

func newTestCodec(t *testing.T, behavior *testCodecBehavior) (*Codec, *testCodecBehavior) {
	t.Helper()
	if behavior == nil {
		behavior = &testCodecBehavior{}
	}
	codec, err := NewCodec(&testResolver{codec: &testCredentialCodec{behavior: behavior}})
	if err != nil {
		t.Fatalf("NewCodec() error = %v", err)
	}
	return codec, behavior
}

func validSnapshot(t *testing.T) app.StateSnapshot {
	t.Helper()
	accountID, _ := accounts.ParseAccountID("account-a")
	providerID, _ := accounts.ParseProviderID("provider-a")
	kind, _ := accounts.ParseAccountKind("kind-a")
	scope, _ := accounts.ParseScopeKey("scope:a")
	label, _ := accounts.ParseDisplayLabel("Account A")
	generation, _ := accounts.NewGeneration(1)
	timestamp, _ := accounts.ParseTimestamp("2026-07-13T12:00:00Z")
	platformID, _ := app.ParsePlatformID("platform-a")
	key, err := app.NewPlatformGatewayKey([]byte("0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewPlatformGatewayKey() error = %v", err)
	}
	mgmt, err := app.NewManagementCredential([]byte(testManagementKeyRaw))
	if err != nil {
		t.Fatalf("NewManagementCredential() error = %v", err)
	}
	return app.StateSnapshot{
		SchemaVersion: 2,
		Revision:      7,
		Accounts: []app.StateAccount{{
			Account: accounts.Account{
				ID: accountID, ProviderID: providerID, Kind: kind, ScopeKey: scope, DisplayLabel: label,
				AuthenticationState: accounts.AuthenticationReady, SetupState: accounts.SetupReady,
				CredentialGeneration: generation, CreatedAt: timestamp, UpdatedAt: timestamp,
			},
			Credential: &testCredential{token: testCredentialSentinel},
		}},
		PlatformCredentials: []app.PlatformCredential{{
			PlatformID: platformID, Generation: generation, GatewayKey: key,
		}},
		ManagementCredential: mgmt,
	}
}

func twoAccountSnapshot(t *testing.T) app.StateSnapshot {
	t.Helper()
	snapshot := validSnapshot(t)
	second := validSnapshot(t)
	second.Accounts[0].Account.ID, _ = accounts.ParseAccountID("account-b")
	second.Accounts[0].Account.ProviderID, _ = accounts.ParseProviderID("provider-b")
	second.Accounts[0].Account.Kind, _ = accounts.ParseAccountKind("kind-b")
	second.Accounts[0].Account.ScopeKey, _ = accounts.ParseScopeKey("scope:b")
	second.Accounts[0].Account.DisplayLabel, _ = accounts.ParseDisplayLabel("Account B")
	second.PlatformCredentials[0].PlatformID, _ = app.ParsePlatformID("platform-b")
	snapshot.Accounts = append(second.Accounts, snapshot.Accounts...)
	snapshot.PlatformCredentials = append(second.PlatformCredentials, snapshot.PlatformCredentials...)
	return snapshot
}

func compactFullState() string {
	var buffer bytes.Buffer
	if err := json.Compact(&buffer, []byte(fullGolden)); err != nil {
		panic("invalid test fixture")
	}
	return buffer.String()
}

func persistentStateWithPayload(payload []byte) persistentStateV2 {
	return persistentStateV2{
		SchemaVersion:       2,
		Revision:            1,
		PlatformCredentials: []persistentPlatformCredential{},
		GenericAPIKeys:      []persistentGenericAPIKey{},
		ManagementCredential: persistentManagementCredential{
			GatewayKey: testManagementKeyEncoded,
		},
		Accounts: []persistentAccount{{
			AccountID:            "account-a",
			ProviderID:           "provider-a",
			AccountKind:          "kind-a",
			ScopeKey:             "scope:a",
			DisplayLabel:         "Account A",
			AuthenticationState:  "ready",
			SetupState:           "ready",
			CreatedAt:            "2026-07-13T12:00:00Z",
			UpdatedAt:            "2026-07-13T12:00:00Z",
			CredentialGeneration: 1,
			Credential: persistentCredential{
				Version: 1,
				Payload: json.RawMessage(payload),
			},
		}},
	}
}

func stateWithArray(field string, count int) string {
	var stateAccounts strings.Builder
	var platforms strings.Builder
	stateAccounts.WriteByte('[')
	platforms.WriteByte('[')
	switch field {
	case "accounts":
		for index := 0; index < count; index++ {
			appendAccountFixture(&stateAccounts, index)
		}
	case "platform_credentials":
		for index := 0; index < count; index++ {
			appendComma(&platforms, index)
			fmt.Fprintf(&platforms, `{"platform_id":"platform-%03d","generation":1,"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZg"}`, index)
		}
	}
	stateAccounts.WriteByte(']')
	platforms.WriteByte(']')
	return `{"schema_version":1,"revision":1,"accounts":` + stateAccounts.String() +
		`,"platform_credentials":` + platforms.String() + `}`
}

func stateWithPayloads(payloads ...string) string {
	var stateAccounts strings.Builder
	stateAccounts.WriteByte('[')
	for index, payload := range payloads {
		appendComma(&stateAccounts, index)
		fmt.Fprintf(&stateAccounts, `{"account_id":"account-%03d","provider_id":"provider-%03d","account_kind":"kind-a","scope_key":"scope:a","display_label":"Account %03d","manual_inactive":false,"authentication_state":"ready","setup_state":"ready","setup_reason":null,"created_at":"2026-07-13T12:00:00Z","updated_at":"2026-07-13T12:00:00Z","credential_generation":1,"credential":{"version":1,"payload":%s}}`, index, index, index, payload)
	}
	stateAccounts.WriteByte(']')
	return `{"schema_version":1,"revision":1,"accounts":` +
		stateAccounts.String() + `,"platform_credentials":[]}`
}

func appendAccountFixture(builder *strings.Builder, index int) {
	appendComma(builder, index)
	fmt.Fprintf(builder, `{"account_id":"account-%03d","provider_id":"provider-%03d","account_kind":"kind-a","scope_key":"scope:a","display_label":"Account %03d","manual_inactive":false,"authentication_state":"ready","setup_state":"ready","setup_reason":null,"created_at":"2026-07-13T12:00:00Z","updated_at":"2026-07-13T12:00:00Z","credential_generation":1,"credential":{"version":1,"payload":{"token":"%s"}}}`, index, index, index, testCredentialSentinel)
}

func appendComma(builder *strings.Builder, index int) {
	if index > 0 {
		builder.WriteByte(',')
	}
}

func assertArbitraryBoundary(t *testing.T, boundary, overflow string) {
	t.Helper()
	scanner := newStructuralScanner([]byte(boundary))
	if err := scanner.scanExpected(valueAny, schemaPayload, false, false); err != nil {
		t.Fatalf("arbitrary boundary rejected: %v", err)
	}
	if err := scanner.rejectTrailing(); err != nil {
		t.Fatalf("arbitrary boundary trailing error: %v", err)
	}
	scanner = newStructuralScanner([]byte(overflow))
	err := scanner.scanExpected(valueAny, schemaPayload, false, false)
	assertStateCode(t, err, CodeStateTooLarge)
}

func assertPayloadBoundary(t *testing.T, boundary, overflow string) {
	t.Helper()
	if err := scanCredentialPayload([]byte(boundary)); err != nil {
		t.Fatalf("payload boundary rejected: %v", err)
	}
	assertStateCode(t, scanCredentialPayload([]byte(overflow)), CodeStateTooLarge)
}

func nestedArrays(depth int) string {
	return strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth)
}

func numericArray(tokens int) string {
	count := tokens
	return "[" + strings.TrimSuffix(strings.Repeat("0,", count), ",") + "]"
}

func objectWithKeys(count int, prefix string) string {
	var builder strings.Builder
	builder.WriteByte('{')
	for index := 0; index < count; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		fmt.Fprintf(&builder, `"%s%d":0`, prefix, index)
	}
	builder.WriteByte('}')
	return builder.String()
}

func payloadWithDepth(depth int) string {
	return `{"a":` + strings.Repeat("[", depth-1) + "0" + strings.Repeat("]", depth-1) + `}`
}

func payloadWithTokens(tokens int) string {
	values := tokens - 5
	return `{"a":[` + strings.TrimSuffix(strings.Repeat("0,", values), ",") + `]}`
}

func payloadWithSize(size int) string {
	return `{"a":"` + strings.Repeat("x", size-8) + `"}`
}

func assertDecodeCode(t *testing.T, codec *Codec, input []byte, code Code) {
	t.Helper()
	_, err := codec.Decode(input)
	assertStateCode(t, err, code)
}

func assertAccountContextSet(t *testing.T, got []accounts.Account, expected []app.StateAccount) {
	t.Helper()
	wanted := make(map[accounts.Account]struct{}, len(expected))
	for _, stateAccount := range expected {
		wanted[stateAccount.Account] = struct{}{}
	}
	seen := make(map[accounts.Account]struct{}, len(got))
	for _, account := range got {
		if _, ok := wanted[account]; !ok {
			t.Fatalf("unexpected credential account context: %+v", account)
		}
		seen[account] = struct{}{}
	}
	if len(seen) != len(wanted) {
		t.Fatalf("credential contexts = %d unique, want %d", len(seen), len(wanted))
	}
}

func assertProviderSet(t *testing.T, got []accounts.ProviderID, expected []app.StateAccount) {
	t.Helper()
	wanted := make(map[accounts.ProviderID]struct{}, len(expected))
	for _, stateAccount := range expected {
		wanted[stateAccount.Account.ProviderID] = struct{}{}
	}
	seen := make(map[accounts.ProviderID]struct{}, len(got))
	for _, providerID := range got {
		if _, ok := wanted[providerID]; !ok {
			t.Fatalf("unexpected resolver provider: %s", providerID)
		}
		seen[providerID] = struct{}{}
	}
	if len(seen) != len(wanted) {
		t.Fatalf("resolver providers = %d unique, want %d", len(seen), len(wanted))
	}
}

func assertStateCode(t *testing.T, err error, code Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want %s", code)
	}
	if stateCode(err) != code || err.Error() != string(code) {
		t.Fatalf("error code = %s, error = %q, want %s", stateCode(err), err.Error(), code)
	}
}

func stateCode(err error) Code {
	var stateErr *Error
	if errors.As(err, &stateErr) {
		return stateErr.Code()
	}
	return ""
}

func assertNoPanic(t *testing.T, action func()) {
	t.Helper()
	defer func() {
		if recover() != nil {
			t.Fatal("operation panicked")
		}
	}()
	action()
}

func assertZeroed(t *testing.T, value []byte) {
	t.Helper()
	for index := range value {
		if value[index] != 0 {
			t.Fatalf("byte %d was not zeroed", index)
		}
	}
}

func accountOrder(values []app.StateAccount) []string {
	result := make([]string, len(values))
	for index := range values {
		result[index] = values[index].Account.ID.String()
	}
	return result
}

func platformOrder(values []app.PlatformCredential) []string {
	result := make([]string, len(values))
	for index := range values {
		result[index] = values[index].PlatformID.String()
	}
	return result
}

func equalStrings(left, right []string) bool {
	return strings.Join(left, "\x00") == strings.Join(right, "\x00")
}

func TestV2SchemaFloatVersionLexicalRejection(t *testing.T) {
	t.Parallel()
	codec, _ := newTestCodec(t, &testCodecBehavior{})

	// Float representations: 1.0, 1e0, 2.0, 2e0
	floatPayloads := []string{
		`{"schema_version":1.0,"revision":1,"accounts":[],"platform_credentials":[]}`,
		`{"schema_version":1e0,"revision":1,"accounts":[],"platform_credentials":[]}`,
		`{"schema_version":2.0,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`,
		`{"schema_version":2e0,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`,
	}

	for _, payload := range floatPayloads {
		_, err := codec.Decode([]byte(payload))
		assertStateCode(t, err, CodeStateInvalidValue)
	}
}

func TestV2DuplicateGenericKeyRejection(t *testing.T) {
	t.Parallel()
	codec, _ := newTestCodec(t, &testCodecBehavior{})

	dupJSON := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[` +
		`{"key_id":"key-dup","name":"Key A","created_at":"2026-10-10T00:00:00Z","verifier":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},` +
		`{"key_id":"key-dup","name":"Key B","created_at":"2026-10-10T00:00:00Z","verifier":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}` +
		`],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`

	_, err := codec.Decode([]byte(dupJSON))
	assertStateCode(t, err, CodeStateInvalidValue)
}

func TestV2GenericKeysCanonicalOrdering(t *testing.T) {
	t.Parallel()
	codec, _ := newTestCodec(t, &testCodecBehavior{})

	raw := bytes.Repeat([]byte("m"), 32)
	mgmt, err := app.NewManagementCredential(raw)
	if err != nil {
		t.Fatal(err)
	}

	keyID1, _ := app.ParseGenericAPIKeyID("key-bbb")
	keyID2, _ := app.ParseGenericAPIKeyID("key-aaa")
	name, _ := accounts.ParseDisplayLabel("Key")
	now, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	verifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 32))

	// Out-of-order in snapshot: key-bbb before key-aaa
	snap := app.StateSnapshot{
		SchemaVersion:        2,
		Revision:             1,
		ManagementCredential: mgmt,
		GenericAPIKeys: []app.GenericAPIKey{
			{ID: keyID1, Name: name, CreatedAt: now, Verifier: verifier},
			{ID: keyID2, Name: name, CreatedAt: now, Verifier: verifier},
		},
	}

	encoded, err := codec.Encode(snap)
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	// Verify that in encoded JSON, key-aaa appears before key-bbb
	idxAAA := bytes.Index(encoded, []byte(`"key_id": "key-aaa"`))
	idxBBB := bytes.Index(encoded, []byte(`"key_id": "key-bbb"`))
	if idxAAA == -1 || idxBBB == -1 || idxAAA >= idxBBB {
		t.Fatalf("canonical ordering not enforced: aaa at %d, bbb at %d", idxAAA, idxBBB)
	}

	// Decoding must produce sorted order
	decoded, err := codec.Decode(encoded)
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}
	if len(decoded.GenericAPIKeys) != 2 ||
		decoded.GenericAPIKeys[0].ID.String() != "key-aaa" ||
		decoded.GenericAPIKeys[1].ID.String() != "key-bbb" {
		t.Fatalf("decoded keys not sorted: %#v", decoded.GenericAPIKeys)
	}
	decoded.Dispose()
}

func TestV2CombinedCapacityRoundTrip(t *testing.T) {
	t.Parallel()
	codec, _ := newTestCodec(t, &testCodecBehavior{})

	// Construct snapshot with maximum capacities:
	// 256 accounts, 64 platforms, 64 generic keys, 1 management credential
	mgmt, err := app.NewManagementCredential(bytes.Repeat([]byte("m"), 32))
	if err != nil {
		t.Fatal(err)
	}

	snap := app.StateSnapshot{
		SchemaVersion:        2,
		Revision:             1,
		ManagementCredential: mgmt,
		Accounts:             make([]app.StateAccount, 256),
		PlatformCredentials:  make([]app.PlatformCredential, 64),
		GenericAPIKeys:       make([]app.GenericAPIKey, 64),
	}

	for i := 0; i < 256; i++ {
		accID, _ := accounts.ParseAccountID(fmt.Sprintf("account-%03d", i))
		provID, _ := accounts.ParseProviderID("provider-a")
		kind, _ := accounts.ParseAccountKind("personal")
		scope, _ := accounts.ParseScopeKey("scope-a")
		label, _ := accounts.ParseDisplayLabel(fmt.Sprintf("Account %d", i))
		gen, _ := accounts.NewGeneration(1)
		ts, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
		snap.Accounts[i] = app.StateAccount{
			Account: accounts.Account{
				ID:                   accID,
				ProviderID:           provID,
				Kind:                 kind,
				ScopeKey:             scope,
				DisplayLabel:         label,
				CredentialGeneration: gen,
				AuthenticationState:  accounts.AuthenticationReady,
				SetupState:           accounts.SetupReady,
				CreatedAt:            ts,
				UpdatedAt:            ts,
			},
			Credential: &testCredential{token: testCredentialSentinel},
		}
	}

	for i := 0; i < 64; i++ {
		pID, _ := app.ParsePlatformID(fmt.Sprintf("platform-%02d", i))
		gen, _ := accounts.NewGeneration(1)
		key, _ := app.NewPlatformGatewayKey(bytes.Repeat([]byte("p"), 16))
		snap.PlatformCredentials[i] = app.PlatformCredential{
			PlatformID: pID,
			Generation: gen,
			GatewayKey: key,
		}
	}

	keyVerifier, _ := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("k"), 32))
	now, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
	for i := 0; i < 64; i++ {
		kID, _ := app.ParseGenericAPIKeyID(fmt.Sprintf("key-%02d", i))
		kName, _ := accounts.ParseDisplayLabel(fmt.Sprintf("Key %d", i))
		snap.GenericAPIKeys[i] = app.GenericAPIKey{
			ID:        kID,
			Name:      kName,
			CreatedAt: now,
			Verifier:  keyVerifier,
		}
	}

	// Encode at exact maximum capacity
	encoded, err := codec.Encode(snap)
	if err != nil {
		t.Fatalf("Encode at maximum capacity failed: %v", err)
	}

	// Decode at exact maximum capacity
	decoded, err := codec.Decode(encoded)
	if err != nil {
		t.Fatalf("Decode at maximum capacity failed: %v", err)
	}

	if len(decoded.Accounts) != 256 ||
		len(decoded.PlatformCredentials) != 64 ||
		len(decoded.GenericAPIKeys) != 64 ||
		decoded.ManagementCredential == nil {
		t.Fatalf("decoded capacity mismatch: acc=%d plat=%d key=%d mgmt=%v",
			len(decoded.Accounts), len(decoded.PlatformCredentials), len(decoded.GenericAPIKeys), decoded.ManagementCredential)
	}

	// 65th generic key must be rejected with CodeStateTooLarge
	extraKeyID, _ := app.ParseGenericAPIKeyID("key-extra")
	extraKeyName, _ := accounts.ParseDisplayLabel("Extra Key")
	snapOverKey := snap
	snapOverKey.GenericAPIKeys = append(slices.Clone(snap.GenericAPIKeys), app.GenericAPIKey{
		ID:        extraKeyID,
		Name:      extraKeyName,
		CreatedAt: now,
		Verifier:  keyVerifier,
	})
	_, err = codec.Encode(snapOverKey)
	assertStateCode(t, err, CodeStateTooLarge)
	decoded.Dispose()
	snap.Dispose()
}

func TestCodecPartialDecodeIntermediateDisposal(t *testing.T) {
	codec, _ := newTestCodec(t, &testCodecBehavior{})

	t.Run("disposeSnapshotCredentials contract thoroughly disposes all credentials", func(t *testing.T) {
		cred := &testCredential{token: "active-token"}
		platKey, err := app.NewPlatformGatewayKey(bytes.Repeat([]byte("p"), 16))
		if err != nil {
			t.Fatal(err)
		}
		mgmt, err := app.NewManagementCredential(bytes.Repeat([]byte("m"), 32))
		if err != nil {
			t.Fatal(err)
		}
		verifier, err := app.NewGenericAPIKeyVerifierFromRaw(bytes.Repeat([]byte("v"), 32))
		if err != nil {
			t.Fatal(err)
		}
		keyID, _ := app.ParseGenericAPIKeyID("key-contract-01")
		keyName, _ := accounts.ParseDisplayLabel("Contract Key")
		keyNow, _ := accounts.ParseTimestamp("2026-10-10T00:00:00Z")
		platID, _ := app.ParsePlatformID("hermes")
		pGen, _ := accounts.NewGeneration(1)

		snap := app.StateSnapshot{
			SchemaVersion: 2,
			Revision:      1,
			Accounts: []app.StateAccount{
				{Credential: cred},
			},
			PlatformCredentials: []app.PlatformCredential{
				{PlatformID: platID, Generation: pGen, GatewayKey: platKey},
			},
			GenericAPIKeys: []app.GenericAPIKey{
				{ID: keyID, Name: keyName, CreatedAt: keyNow, Verifier: verifier},
			},
			ManagementCredential: mgmt,
		}

		disposeSnapshotCredentials(&snap)

		if !cred.disposed.Load() {
			t.Fatal("expected account credential to be disposed")
		}
		if err := platKey.Validate(); err == nil {
			t.Fatal("expected platform gateway key to be disposed")
		}
		if err := mgmt.Validate(); err == nil {
			t.Fatal("expected management credential to be disposed")
		}
		if snap.Accounts != nil || snap.PlatformCredentials != nil || snap.GenericAPIKeys != nil || snap.ManagementCredential != nil {
			t.Fatalf("expected all snapshot fields to be nil after dispose: %#v", snap)
		}
	})

	t.Run("decodeAccountsAndPlatforms partial decode failure cleans up intermediate snapshot", func(t *testing.T) {
		var captured []*app.PlatformGatewayKey
		obs := withPlatformKeyObserver(func(k *app.PlatformGatewayKey) {
			captured = append(captured, k)
		})
		c, err := newCodecForTest(&testResolver{}, obs)
		if err != nil {
			t.Fatal(err)
		}
		v1Doc := legacyV1State{
			SchemaVersion: 1,
			Revision:      1,
			PlatformCredentials: []persistentPlatformCredential{
				{PlatformID: "hermes", Generation: 1, GatewayKey: "MDEyMzQ1Njc4OWFiY2RlZg"},
				{PlatformID: "openclaw", Generation: 1, GatewayKey: "invalid-key!"},
			},
		}
		snap, _, err := c.decodeAccountsAndPlatforms(1, v1Doc.Revision, v1Doc.Accounts, v1Doc.PlatformCredentials)
		if err == nil {
			t.Fatal("expected error from decodeAccountsAndPlatforms with invalid second platform")
		}
		assertStateCode(t, err, CodeStateInvalidValue)
		if len(captured) != 1 {
			t.Fatalf("expected 1 platform key captured before error, got %d", len(captured))
		}
		if err := captured[0].Validate(); err == nil {
			t.Fatal("expected captured platform gateway key to be disposed on decodeAccountsAndPlatforms failure")
		}
		if snap.PlatformCredentials != nil || snap.Accounts != nil {
			t.Fatal("expected intermediate snapshot to be cleared on decodeAccountsAndPlatforms failure")
		}
	})

	t.Run("decodeDomainV2 duplicate key cleans up intermediate snapshot", func(t *testing.T) {
		var captured []*app.PlatformGatewayKey
		obs := withPlatformKeyObserver(func(k *app.PlatformGatewayKey) {
			captured = append(captured, k)
		})
		c, err := newCodecForTest(&testResolver{}, obs)
		if err != nil {
			t.Fatal(err)
		}
		validVerifier := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		v2Doc := persistentStateV2{
			SchemaVersion: 2,
			Revision:      1,
			PlatformCredentials: []persistentPlatformCredential{
				{PlatformID: "hermes", Generation: 1, GatewayKey: "MDEyMzQ1Njc4OWFiY2RlZg"},
			},
			GenericAPIKeys: []persistentGenericAPIKey{
				{KeyID: "key-dup", Name: "Key 1", CreatedAt: "2026-10-10T00:00:00Z", Verifier: validVerifier},
				{KeyID: "key-dup", Name: "Key 2", CreatedAt: "2026-10-10T00:00:00Z", Verifier: validVerifier},
			},
			ManagementCredential: persistentManagementCredential{GatewayKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"},
		}
		snap, _, err := c.decodeDomainV2(v2Doc)
		if err == nil {
			t.Fatal("expected error from decodeDomainV2 with duplicate generic key")
		}
		assertStateCode(t, err, CodeStateInvalidValue)
		if len(captured) != 1 {
			t.Fatalf("expected 1 platform key captured before duplicate key failure, got %d", len(captured))
		}
		if err := captured[0].Validate(); err == nil {
			t.Fatal("expected captured platform gateway key to be disposed on decodeDomainV2 duplicate key failure")
		}
		if snap.PlatformCredentials != nil || snap.GenericAPIKeys != nil || snap.ManagementCredential != nil {
			t.Fatal("expected intermediate snapshot to be cleared on decodeDomainV2 duplicate key failure")
		}
	})

	t.Run("decodeDomainV2 invalid management credential cleans up intermediate snapshot", func(t *testing.T) {
		var captured []*app.PlatformGatewayKey
		obs := withPlatformKeyObserver(func(k *app.PlatformGatewayKey) {
			captured = append(captured, k)
		})
		c, err := newCodecForTest(&testResolver{}, obs)
		if err != nil {
			t.Fatal(err)
		}
		validVerifier := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		v2Doc := persistentStateV2{
			SchemaVersion: 2,
			Revision:      1,
			PlatformCredentials: []persistentPlatformCredential{
				{PlatformID: "hermes", Generation: 1, GatewayKey: "MDEyMzQ1Njc4OWFiY2RlZg"},
			},
			GenericAPIKeys: []persistentGenericAPIKey{
				{KeyID: "key-001", Name: "Key 1", CreatedAt: "2026-10-10T00:00:00Z", Verifier: validVerifier},
			},
			ManagementCredential: persistentManagementCredential{GatewayKey: "MDEyMzQ1Njc4OWFi"}, // too short
		}
		snap, _, err := c.decodeDomainV2(v2Doc)
		if err == nil {
			t.Fatal("expected error from decodeDomainV2 with invalid management credential")
		}
		assertStateCode(t, err, CodeStateInvalidValue)
		if len(captured) != 1 {
			t.Fatalf("expected 1 platform key captured before invalid mgmt failure, got %d", len(captured))
		}
		if err := captured[0].Validate(); err == nil {
			t.Fatal("expected captured platform gateway key to be disposed on decodeDomainV2 invalid mgmt failure")
		}
		if snap.PlatformCredentials != nil || snap.GenericAPIKeys != nil || snap.ManagementCredential != nil {
			t.Fatal("expected intermediate snapshot to be cleared on decodeDomainV2 invalid mgmt failure")
		}
	})

	t.Run("v2 account decode failure disposes snapshot and credentials", func(t *testing.T) {
		behavior := &testCodecBehavior{decodeError: errors.New("simulated decode failure")}
		var capturedPlat []*app.PlatformGatewayKey
		var capturedMgmt []*app.ManagementCredential
		obsPlat := withPlatformKeyObserver(func(k *app.PlatformGatewayKey) {
			capturedPlat = append(capturedPlat, k)
		})
		obsMgmt := withManagementCredentialObserver(func(m *app.ManagementCredential) {
			capturedMgmt = append(capturedMgmt, m)
		})
		resolver := &testResolver{codec: &testCredentialCodec{behavior: behavior}}
		failCodec, err := newCodecForTest(resolver, obsPlat, obsMgmt)
		if err != nil {
			t.Fatal(err)
		}

		jsonDoc := `{"schema_version":2,"revision":1,` +
			`"accounts":[{"account_id":"acc-001","provider_id":"provider-a","account_kind":"personal","scope_key":"s","display_label":"Acc","manual_inactive":false,"authentication_state":"ready","setup_state":"ready","setup_reason":null,"created_at":"2026-10-10T00:00:00Z","updated_at":"2026-10-10T00:00:00Z","credential_generation":1,"credential":{"version":1,"payload":{"token":"sentinel"}}}],` +
			`"platform_credentials":[{"platform_id":"hermes","generation":1,"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZg"}],` +
			`"generic_api_keys":[],` +
			`"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`
		snap, err := failCodec.Decode([]byte(jsonDoc))
		if err == nil {
			t.Fatal("expected error from failCodec")
		}
		if len(capturedPlat) != 1 || len(capturedMgmt) != 1 {
			t.Fatalf("expected 1 plat and 1 mgmt key captured before account decode error, got plat=%d mgmt=%d", len(capturedPlat), len(capturedMgmt))
		}
		if err := capturedPlat[0].Validate(); err == nil {
			t.Fatal("expected captured platform gateway key to be disposed on account decode failure")
		}
		if err := capturedMgmt[0].Validate(); err == nil {
			t.Fatal("expected captured management credential to be disposed on account decode failure")
		}
		if snap.Accounts != nil || snap.PlatformCredentials != nil || snap.ManagementCredential != nil {
			t.Fatal("expected returned snapshot to be empty on decode failure")
		}
	})

	_ = codec
}

func TestCodecObserverPanicDisposalRegression(t *testing.T) {
	t.Parallel()

	t.Run("platform key observer panic disposes intermediate credential", func(t *testing.T) {
		var captured *app.PlatformGatewayKey
		obs := withPlatformKeyObserver(func(k *app.PlatformGatewayKey) {
			captured = k
			panic("sentinel platform observer panic")
		})
		c, err := newCodecForTest(&testResolver{}, obs)
		if err != nil {
			t.Fatal(err)
		}
		v1Doc := legacyV1State{
			SchemaVersion: 1,
			Revision:      1,
			PlatformCredentials: []persistentPlatformCredential{
				{PlatformID: "hermes", Generation: 1, GatewayKey: "MDEyMzQ1Njc4OWFiY2RlZg"},
			},
		}

		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("expected panic from observer callback")
				}
			}()
			_, _, _ = c.decodeAccountsAndPlatforms(1, v1Doc.Revision, v1Doc.Accounts, v1Doc.PlatformCredentials)
		}()

		if captured == nil {
			t.Fatal("expected platform gateway key to be captured before panic")
		}
		if err := captured.Validate(); err == nil {
			t.Fatal("expected platform gateway key to be disposed after observer panic")
		}
	})

	t.Run("management credential observer panic disposes intermediate credential", func(t *testing.T) {
		var captured *app.ManagementCredential
		obs := withManagementCredentialObserver(func(m *app.ManagementCredential) {
			captured = m
			panic("sentinel management observer panic")
		})
		c, err := newCodecForTest(&testResolver{}, obs)
		if err != nil {
			t.Fatal(err)
		}
		v2Doc := persistentStateV2{
			SchemaVersion: 2,
			Revision:      1,
			PlatformCredentials: []persistentPlatformCredential{
				{PlatformID: "hermes", Generation: 1, GatewayKey: "MDEyMzQ1Njc4OWFiY2RlZg"},
			},
			ManagementCredential: persistentManagementCredential{GatewayKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"},
		}

		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("expected panic from observer callback")
				}
			}()
			_, _, _ = c.decodeDomainV2(v2Doc)
		}()

		if captured == nil {
			t.Fatal("expected management credential to be captured before panic")
		}
		if err := captured.Validate(); err == nil {
			t.Fatal("expected management credential to be disposed after observer panic")
		}
	})
}

func TestStrictV2DTONegatives(t *testing.T) {
	t.Parallel()
	codec, _ := newTestCodec(t, &testCodecBehavior{})

	validV2JSON := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`

	// 1. Unknown field in root
	unknownRoot := `{"schema_version":2,"revision":1,"extra":"field","accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`
	_, err := codec.Decode([]byte(unknownRoot))
	assertStateCode(t, err, CodeStateUnknownField)

	// 2. Unknown field in generic_api_keys
	unknownKey := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[{"key_id":"k1","name":"N","created_at":"2026-10-10T00:00:00Z","verifier":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","extra":"field"}],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`
	_, err = codec.Decode([]byte(unknownKey))
	assertStateCode(t, err, CodeStateUnknownField)

	// 3. Unknown field in management_credential
	unknownMgmt := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY","extra":"field"}}`
	_, err = codec.Decode([]byte(unknownMgmt))
	assertStateCode(t, err, CodeStateUnknownField)

	// 4. Missing/null generic_api_keys
	nullKeys := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":null,"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`
	_, err = codec.Decode([]byte(nullKeys))
	assertStateCode(t, err, CodeStateInvalidValue)

	// 5. Missing/null management_credential
	nullMgmt := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":null}`
	_, err = codec.Decode([]byte(nullMgmt))
	assertStateCode(t, err, CodeStateInvalidValue)

	// 6. Missing/null gateway_key inside management_credential
	nullGatewayKey := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":null}}`
	_, err = codec.Decode([]byte(nullGatewayKey))
	assertStateCode(t, err, CodeStateInvalidValue)

	// 7. Non-canonical scalar negatives:
	// a) key_id invalid characters
	invalidKeyID := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[{"key_id":"!bad-id","name":"N","created_at":"2026-10-10T00:00:00Z","verifier":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`
	_, err = codec.Decode([]byte(invalidKeyID))
	assertStateCode(t, err, CodeStateInvalidValue)

	// b) verifier uppercase or wrong length
	upperVerifier := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[{"key_id":"valid-id","name":"N","created_at":"2026-10-10T00:00:00Z","verifier":"0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef"}],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`
	_, err = codec.Decode([]byte(upperVerifier))
	assertStateCode(t, err, CodeStateInvalidValue)

	shortVerifier := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[{"key_id":"valid-id","name":"N","created_at":"2026-10-10T00:00:00Z","verifier":"0123456789abcdef"}],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`
	_, err = codec.Decode([]byte(shortVerifier))
	assertStateCode(t, err, CodeStateInvalidValue)

	// c) gateway_key with base64 padding '='
	paddedGatewayKey := `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="}}`
	_, err = codec.Decode([]byte(paddedGatewayKey))
	assertStateCode(t, err, CodeStateInvalidValue)

	// 8. Version position variations:
	// a) First field
	snap1, err := codec.Decode([]byte(validV2JSON))
	if err != nil {
		t.Fatalf("valid v2 with version first failed: %v", err)
	}
	snap1.Dispose()

	// b) Middle field
	versionMiddle := `{"revision":1,"accounts":[],"schema_version":2,"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"}}`
	snap2, err := codec.Decode([]byte(versionMiddle))
	if err != nil {
		t.Fatalf("valid v2 with version middle failed: %v", err)
	}
	snap2.Dispose()

	// c) Last field
	versionLast := `{"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"},"schema_version":2}`
	snap3, err := codec.Decode([]byte(versionLast))
	if err != nil {
		t.Fatalf("valid v2 with version last failed: %v", err)
	}
	snap3.Dispose()

	// 9. JSON whitespace compatibility (leading/trailing whitespace, newlines, tabs)
	whitespaceDoc := "  \n\t  " + validV2JSON + "  \n\t  "
	snap4, err := codec.Decode([]byte(whitespaceDoc))
	if err != nil {
		t.Fatalf("valid v2 with leading/trailing whitespace failed: %v", err)
	}
	snap4.Dispose()
}

func TestScanStateDocumentSinglePassAndErrorParity(t *testing.T) {
	t.Parallel()
	const mgmtKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"

	validCases := []struct {
		name        string
		input       string
		wantVersion uint64
	}{
		{"v1_first", `{"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[]}`, 1},
		{"v1_middle", `{"revision":1,"schema_version":1,"accounts":[],"platform_credentials":[]}`, 1},
		{"v1_last", `{"revision":1,"accounts":[],"platform_credentials":[],"schema_version":1}`, 1},
		{"v2_first", `{"schema_version":2,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"` + mgmtKey + `"}}`, 2},
		{"v2_middle", `{"revision":1,"accounts":[],"schema_version":2,"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"` + mgmtKey + `"}}`, 2},
		{"v2_last", `{"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"` + mgmtKey + `"},"schema_version":2}`, 2},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			version, err := scanStateDocument([]byte(tc.input))
			if err != nil || version != tc.wantVersion {
				t.Fatalf("scanStateDocument() = (%d, %v), want (%d, nil)", version, err, tc.wantVersion)
			}
		})
	}

	errorCases := []struct {
		name  string
		input string
		code  Code
	}{
		{
			name:  "v3_with_future_field_after_version",
			input: `{"schema_version":3,"future_field":1,"revision":1,"accounts":[],"platform_credentials":[]}`,
			code:  CodeStateUnsupportedVersion,
		},
		{
			name:  "v3_with_future_field_before_version",
			input: `{"future_field":1,"schema_version":3}`,
			code:  CodeStateUnsupportedVersion,
		},
		{
			name:  "v1_with_invalid_v2_field_before_version",
			input: `{"generic_api_keys":123,"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[]}`,
			code:  CodeStateUnknownField,
		},
		{
			name:  "v1_with_valid_v2_field_before_version",
			input: `{"generic_api_keys":[],"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[]}`,
			code:  CodeStateUnknownField,
		},
		{
			name:  "v1_with_v2_field_after_version",
			input: `{"schema_version":1,"revision":1,"accounts":[],"platform_credentials":[],"generic_api_keys":[]}`,
			code:  CodeStateUnknownField,
		},
		{
			name:  "root_duplicate_after_nested_unknown",
			input: `{"schema_version":2,"accounts":[{"unknown":1}],"revision":1,"revision":1,"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"` + mgmtKey + `"}}`,
			code:  CodeStateDuplicateField,
		},
		{
			name:  "trailing_data_after_nested_unknown",
			input: `{"schema_version":2,"accounts":[{"unknown":1}],"revision":1,"platform_credentials":[],"generic_api_keys":[],"management_credential":{"gateway_key":"` + mgmtKey + `"}} trailing`,
			code:  CodeStateTrailingData,
		},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			version, err := scanStateDocument([]byte(tc.input))
			if version != 0 {
				t.Fatalf("version = %d, want 0 on error", version)
			}
			assertStateCode(t, err, tc.code)
		})
	}
}

func (*testCredential) Usable() bool { return true }

func withPlatformKeyObserver(fn func(*app.PlatformGatewayKey)) codecOption {
	return func(c *Codec) {
		c.onPlatformKey = fn
	}
}

func withManagementCredentialObserver(fn func(*app.ManagementCredential)) codecOption {
	return func(c *Codec) {
		c.onManagementKey = fn
	}
}

func newCodecForTest(resolver app.CredentialResolver, opts ...codecOption) (*Codec, error) {
	codec, err := NewCodec(resolver)
	if err != nil {
		return nil, err
	}
	for _, opt := range opts {
		if opt != nil {
			opt(codec)
		}
	}
	return codec, nil
}

type codecOption func(*Codec)
