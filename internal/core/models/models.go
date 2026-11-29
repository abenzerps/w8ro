package models

import (
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type validationError struct {
	field string
	rule  string
}

func (err validationError) Error() string { return err.field + ": " + err.rule }

func invalid(field, rule string) error { return validationError{field: field, rule: rule} }

type HostModelID struct{ value string }

func ParseHostModelID(value string) (HostModelID, error) {
	if err := validateModelID(value); err != nil {
		return HostModelID{}, invalid("host_model_id", err.Error())
	}
	return HostModelID{value: value}, nil
}

func (id HostModelID) String() string { return id.value }
func (id HostModelID) Validate() error {
	_, err := ParseHostModelID(id.value)
	return err
}

type ProviderModelID struct{ value string }

func ParseProviderModelID(value string) (ProviderModelID, error) {
	if err := validateModelID(value); err != nil {
		return ProviderModelID{}, invalid("provider_model_id", err.Error())
	}
	return ProviderModelID{value: value}, nil
}

func (id ProviderModelID) String() string { return id.value }
func (id ProviderModelID) Validate() error {
	_, err := ParseProviderModelID(id.value)
	return err
}

type UpstreamExecutionModelID struct{ value string }

func ParseUpstreamExecutionModelID(value string) (UpstreamExecutionModelID, error) {
	if err := validateModelID(value); err != nil {
		return UpstreamExecutionModelID{}, invalid("upstream_execution_model_id", err.Error())
	}
	return UpstreamExecutionModelID{value: value}, nil
}

func (id UpstreamExecutionModelID) String() string { return id.value }
func (id UpstreamExecutionModelID) Validate() error {
	_, err := ParseUpstreamExecutionModelID(id.value)
	return err
}

func validateModelID(value string) error {
	if len(value) == 0 {
		return invalid("model_id", "must not be empty")
	}
	if len(value) > 255 {
		return invalid("model_id", "exceeds maximum byte length")
	}
	for index := range len(value) {
		if value[index] < 0x21 || value[index] > 0x7e {
			return invalid("model_id", "must contain only printable non-space ASCII")
		}
	}
	return nil
}

type FamilyID struct{ value string }

func ParseFamilyID(value string) (FamilyID, error) {
	if len(value) == 0 || len(value) > 64 {
		return FamilyID{}, invalid("family_id", "must contain 1..64 bytes")
	}
	for index := range len(value) {
		character := value[index]
		if index == 0 {
			if character < 'a' || character > 'z' {
				return FamilyID{}, invalid("family_id", "has invalid first character")
			}
			continue
		}
		if (character < 'a' || character > 'z') &&
			(character < '0' || character > '9') && character != '-' {
			return FamilyID{}, invalid("family_id", "has invalid character")
		}
	}
	return FamilyID{value: value}, nil
}

func (id FamilyID) String() string { return id.value }
func (id FamilyID) Validate() error {
	_, err := ParseFamilyID(id.value)
	return err
}

type QuotaBucketID struct{ value string }

func ParseQuotaBucketID(value string) (QuotaBucketID, error) {
	if err := validateQuotaOpaqueValue("quota_bucket_id", value, 256, false); err != nil {
		return QuotaBucketID{}, err
	}
	return QuotaBucketID{value: value}, nil
}

func (id QuotaBucketID) String() string { return id.value }
func (id QuotaBucketID) Validate() error {
	_, err := ParseQuotaBucketID(id.value)
	return err
}

type QuotaWindow struct{ value string }

func ParseQuotaWindow(value string) (QuotaWindow, error) {
	if err := validateQuotaOpaqueValue("quota_window", value, 64, false); err != nil {
		return QuotaWindow{}, err
	}
	return QuotaWindow{value: value}, nil
}

func (window QuotaWindow) String() string { return window.value }
func (window QuotaWindow) Validate() error {
	_, err := ParseQuotaWindow(window.value)
	return err
}

type QuotaLabel struct{ value string }

func ParseQuotaLabel(value string) (QuotaLabel, error) {
	if err := validateQuotaOpaqueValue("quota_label", value, 256, true); err != nil {
		return QuotaLabel{}, err
	}
	return QuotaLabel{value: value}, nil
}

func (label QuotaLabel) String() string { return label.value }
func (label QuotaLabel) Validate() error {
	_, err := ParseQuotaLabel(label.value)
	return err
}

func validateQuotaOpaqueValue(field, value string, maxBytes int, allowInternalWhitespace bool) error {
	if len(value) == 0 || len(value) > maxBytes || !utf8.ValidString(value) {
		return invalid(field, "must contain bounded valid UTF-8")
	}
	if strings.TrimSpace(value) != value {
		return invalid(field, "must not have surrounding whitespace")
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return invalid(field, "must not contain control characters")
		}
		if !allowInternalWhitespace && unicode.IsSpace(character) {
			return invalid(field, "must not contain whitespace")
		}
	}
	return nil
}

type Capability string

const (
	CapabilityImageInput Capability = "image_input"
	CapabilityText       Capability = "text"
	CapabilityThinking   Capability = "thinking"
)

func (capability Capability) Validate() error {
	switch capability {
	case CapabilityImageInput, CapabilityText, CapabilityThinking:
		return nil
	default:
		return invalid("capability", "must be an allowed value")
	}
}

type Freshness string

const (
	FreshnessFresh Freshness = "fresh"
	FreshnessStale Freshness = "stale"
)

func (freshness Freshness) Validate() error {
	switch freshness {
	case FreshnessFresh, FreshnessStale:
		return nil
	default:
		return invalid("freshness", "must be an allowed value")
	}
}

type DisplayName struct {
	value   string
	present bool
}

func AbsentDisplayName() DisplayName { return DisplayName{} }

func ParseDisplayName(value string) (DisplayName, error) {
	name := DisplayName{value: value, present: true}
	if err := name.Validate(); err != nil {
		return DisplayName{}, err
	}
	return name, nil
}

func (name DisplayName) Value() (string, bool) { return name.value, name.present }

func (name DisplayName) Validate() error {
	if !name.present {
		if name.value != "" {
			return invalid("display_name", "absent value must be empty")
		}
		return nil
	}
	if len(name.value) == 0 || len(name.value) > 256 || !utf8.ValidString(name.value) {
		return invalid("display_name", "must contain 1..256 valid UTF-8 bytes")
	}
	first, _ := utf8.DecodeRuneInString(name.value)
	last, _ := utf8.DecodeLastRuneInString(name.value)
	if unicode.IsSpace(first) || unicode.IsSpace(last) {
		return invalid("display_name", "must not have surrounding whitespace")
	}
	for _, character := range name.value {
		if unicode.IsControl(character) {
			return invalid("display_name", "must not contain control characters")
		}
	}
	return nil
}

type TokenLimit struct {
	value   uint64
	present bool
}

func AbsentTokenLimit() TokenLimit { return TokenLimit{} }

func NewTokenLimit(value uint64) (TokenLimit, error) {
	limit := TokenLimit{value: value, present: true}
	if err := limit.Validate(); err != nil {
		return TokenLimit{}, err
	}
	return limit, nil
}

func (limit TokenLimit) Value() (uint64, bool) { return limit.value, limit.present }

func (limit TokenLimit) Validate() error {
	if !limit.present {
		if limit.value != 0 {
			return invalid("token_limit", "absent value must be zero")
		}
		return nil
	}
	if limit.value == 0 {
		return invalid("token_limit", "present value must be at least one")
	}
	return nil
}

type ServingVariantInput struct {
	HostModelID              HostModelID
	ProviderModelID          ProviderModelID
	UpstreamExecutionModelID UpstreamExecutionModelID
	FamilyID                 FamilyID
	DisplayName              DisplayName
	Capabilities             []Capability
	ContextTokenLimit        TokenLimit
	OutputTokenLimit         TokenLimit
	Freshness                Freshness
}

type ServingVariant struct {
	hostModelID              HostModelID
	providerModelID          ProviderModelID
	upstreamExecutionModelID UpstreamExecutionModelID
	familyID                 FamilyID
	displayName              DisplayName
	capabilities             []Capability
	contextTokenLimit        TokenLimit
	outputTokenLimit         TokenLimit
	freshness                Freshness
}

func NewServingVariant(input ServingVariantInput) (ServingVariant, error) {
	capabilities := append([]Capability(nil), input.Capabilities...)
	sort.Slice(capabilities, func(left, right int) bool { return capabilities[left] < capabilities[right] })
	variant := ServingVariant{
		hostModelID:              input.HostModelID,
		providerModelID:          input.ProviderModelID,
		upstreamExecutionModelID: input.UpstreamExecutionModelID,
		familyID:                 input.FamilyID,
		displayName:              input.DisplayName,
		capabilities:             capabilities,
		contextTokenLimit:        input.ContextTokenLimit,
		outputTokenLimit:         input.OutputTokenLimit,
		freshness:                input.Freshness,
	}
	if err := variant.Validate(); err != nil {
		return ServingVariant{}, err
	}
	return variant, nil
}

func (variant ServingVariant) HostModelID() HostModelID         { return variant.hostModelID }
func (variant ServingVariant) ProviderModelID() ProviderModelID { return variant.providerModelID }
func (variant ServingVariant) UpstreamExecutionModelID() UpstreamExecutionModelID {
	return variant.upstreamExecutionModelID
}
func (variant ServingVariant) FamilyID() FamilyID            { return variant.familyID }
func (variant ServingVariant) DisplayName() DisplayName      { return variant.displayName }
func (variant ServingVariant) ContextTokenLimit() TokenLimit { return variant.contextTokenLimit }
func (variant ServingVariant) OutputTokenLimit() TokenLimit  { return variant.outputTokenLimit }
func (variant ServingVariant) Freshness() Freshness          { return variant.freshness }
func (variant ServingVariant) Capabilities() []Capability {
	return append([]Capability(nil), variant.capabilities...)
}

func (variant ServingVariant) HasCapability(capability Capability) bool {
	return slices.Contains(variant.capabilities, capability)
}

func (variant ServingVariant) Validate() error {
	if variant.hostModelID.Validate() != nil || variant.providerModelID.Validate() != nil ||
		variant.upstreamExecutionModelID.Validate() != nil || variant.familyID.Validate() != nil ||
		variant.displayName.Validate() != nil || variant.contextTokenLimit.Validate() != nil ||
		variant.outputTokenLimit.Validate() != nil || variant.freshness.Validate() != nil ||
		validateCapabilities(variant.capabilities) != nil {
		return invalid("serving_variant", "contains an invalid fact")
	}
	return nil
}

func (variant ServingVariant) Equal(other ServingVariant) bool {
	if variant.hostModelID != other.hostModelID || variant.providerModelID != other.providerModelID ||
		variant.upstreamExecutionModelID != other.upstreamExecutionModelID || variant.familyID != other.familyID ||
		variant.displayName != other.displayName || variant.contextTokenLimit != other.contextTokenLimit ||
		variant.outputTokenLimit != other.outputTokenLimit || variant.freshness != other.freshness ||
		len(variant.capabilities) != len(other.capabilities) {
		return false
	}
	for index := range variant.capabilities {
		if variant.capabilities[index] != other.capabilities[index] {
			return false
		}
	}
	return true
}

func validateCapabilities(capabilities []Capability) error {
	if len(capabilities) == 0 {
		return invalid("capabilities", "must not be empty")
	}
	hasText := false
	for index, capability := range capabilities {
		if capability.Validate() != nil || index > 0 && capabilities[index-1] >= capability {
			return invalid("capabilities", "must be sorted, unique, and allowlisted")
		}
		hasText = hasText || capability == CapabilityText
	}
	if !hasText {
		return invalid("capabilities", "must contain text")
	}
	return nil
}

type ServingVariants struct{ values []ServingVariant }

func NewServingVariants(values []ServingVariant) (ServingVariants, error) {
	result := ServingVariants{values: cloneVariants(values)}
	sort.Slice(result.values, func(left, right int) bool {
		return compareVariants(result.values[left], result.values[right]) < 0
	})
	if err := result.Validate(); err != nil {
		return ServingVariants{}, err
	}
	return result, nil
}

func (variants ServingVariants) Len() int                 { return len(variants.values) }
func (variants ServingVariants) Values() []ServingVariant { return cloneVariants(variants.values) }

func (variants ServingVariants) Validate() error {
	identities := make(map[string]struct{}, len(variants.values))
	hostOfferings := make(map[string]string, len(variants.values))
	offeringHosts := make(map[string]string, len(variants.values))
	for index, variant := range variants.values {
		if variant.Validate() != nil || index > 0 && compareVariants(variants.values[index-1], variant) >= 0 {
			return invalid("serving_variants", "contains invalid or unordered facts")
		}
		identity := variant.providerModelID.String() + "\x00" + variant.upstreamExecutionModelID.String()
		if _, exists := identities[identity]; exists {
			return invalid("serving_variants", "contains a duplicate identity")
		}
		identities[identity] = struct{}{}
		host := variant.hostModelID.String()
		offering := variant.providerModelID.String()
		if existing, ok := hostOfferings[host]; ok && existing != offering {
			return invalid("serving_variants", "host identity conflicts with offering")
		}
		if existing, ok := offeringHosts[offering]; ok && existing != host {
			return invalid("serving_variants", "offering conflicts with host identity")
		}
		hostOfferings[host] = offering
		offeringHosts[offering] = host
	}
	return nil
}

func (variants ServingVariants) Equal(other ServingVariants) bool {
	if len(variants.values) != len(other.values) {
		return false
	}
	for index := range variants.values {
		if !variants.values[index].Equal(other.values[index]) {
			return false
		}
	}
	return true
}

func compareVariants(left, right ServingVariant) int {
	leftValues := [...]string{left.hostModelID.String(), left.providerModelID.String(), left.upstreamExecutionModelID.String()}
	rightValues := [...]string{right.hostModelID.String(), right.providerModelID.String(), right.upstreamExecutionModelID.String()}
	for index := range leftValues {
		if leftValues[index] < rightValues[index] {
			return -1
		}
		if leftValues[index] > rightValues[index] {
			return 1
		}
	}
	return 0
}

var hostPresentationEffortSuffixes = [...]string{
	"extra-low",
	"low",
	"medium",
	"high",
	"xhigh",
	"max",
	"ultra",
	"ultracode",
}

type hostPresentationKey struct {
	stem       string
	raw        string
	effortRank int
	effort     bool
}

// CompareHostModelPresentation returns a provider-neutral presentation order
// without changing canonical ServingVariants storage order or model identity.
func CompareHostModelPresentation(left, right HostModelID) int {
	leftKey := newHostPresentationKey(left.String())
	rightKey := newHostPresentationKey(right.String())
	if compared := compareNaturalASCII(leftKey.stem, rightKey.stem); compared != 0 {
		return compared
	}
	if leftKey.effort != rightKey.effort {
		if leftKey.effort {
			return 1
		}
		return -1
	}
	if leftKey.effort && leftKey.effortRank != rightKey.effortRank {
		if leftKey.effortRank < rightKey.effortRank {
			return -1
		}
		return 1
	}
	if compared := compareNaturalASCII(leftKey.raw, rightKey.raw); compared != 0 {
		return compared
	}
	return strings.Compare(leftKey.raw, rightKey.raw)
}

func newHostPresentationKey(raw string) hostPresentationKey {
	// extra-high is intentionally outside the product-owned effort ladder; do
	// not reinterpret its trailing -high token as a recognized effort.
	if len(raw) > len("-extra-high") && strings.HasSuffix(raw, "-extra-high") {
		return hostPresentationKey{stem: raw, raw: raw}
	}
	for rank, suffix := range hostPresentationEffortSuffixes {
		marker := "-" + suffix
		if len(raw) > len(marker) && strings.HasSuffix(raw, marker) {
			return hostPresentationKey{
				stem:       raw[:len(raw)-len(marker)],
				raw:        raw,
				effortRank: rank,
				effort:     true,
			}
		}
	}
	return hostPresentationKey{stem: raw, raw: raw}
}

func compareNaturalASCII(left, right string) int {
	leftIndex := 0
	rightIndex := 0
	for leftIndex < len(left) && rightIndex < len(right) {
		leftDigit := asciiPresentationDigit(left[leftIndex])
		rightDigit := asciiPresentationDigit(right[rightIndex])
		if leftDigit && rightDigit {
			leftEnd := leftIndex
			for leftEnd < len(left) && asciiPresentationDigit(left[leftEnd]) {
				leftEnd++
			}
			rightEnd := rightIndex
			for rightEnd < len(right) && asciiPresentationDigit(right[rightEnd]) {
				rightEnd++
			}
			if compared := compareNaturalDigitRuns(
				left[leftIndex:leftEnd],
				right[rightIndex:rightEnd],
			); compared != 0 {
				return compared
			}
			leftIndex = leftEnd
			rightIndex = rightEnd
			continue
		}
		if left[leftIndex] != right[rightIndex] {
			if left[leftIndex] < right[rightIndex] {
				return -1
			}
			return 1
		}
		leftIndex++
		rightIndex++
	}
	if leftIndex < len(left) {
		return 1
	}
	if rightIndex < len(right) {
		return -1
	}
	return 0
}

func compareNaturalDigitRuns(left, right string) int {
	leftSignificant := 0
	for leftSignificant < len(left) && left[leftSignificant] == '0' {
		leftSignificant++
	}
	rightSignificant := 0
	for rightSignificant < len(right) && right[rightSignificant] == '0' {
		rightSignificant++
	}
	leftLength := len(left) - leftSignificant
	rightLength := len(right) - rightSignificant
	if leftLength != rightLength {
		if leftLength < rightLength {
			return -1
		}
		return 1
	}
	if compared := strings.Compare(left[leftSignificant:], right[rightSignificant:]); compared != 0 {
		return compared
	}
	if len(left) != len(right) {
		if len(left) < len(right) {
			return -1
		}
		return 1
	}
	return strings.Compare(left, right)
}

func asciiPresentationDigit(value byte) bool {
	return value >= '0' && value <= '9'
}

func cloneVariants(values []ServingVariant) []ServingVariant {
	result := make([]ServingVariant, len(values))
	for index := range values {
		result[index] = values[index]
		result[index].capabilities = append([]Capability(nil), values[index].capabilities...)
	}
	return result
}
