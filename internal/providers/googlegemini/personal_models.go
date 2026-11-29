package googlegemini

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	maxModelDiscoveryResponseBytes     = 1 << 20
	maxPersonalDiscoveryTopLevelFields = 4_096
	maxPersonalDiscoveryJSONDepth      = 64
	maxPersonalDiscoveryJSONTokens     = 262_144
	maxPersonalModelMembers            = 16_384
	maxPersonalModelFields             = 256
	maxPersonalGeminiDisplayNameBytes  = 256
)

type PersonalDiscoveryFailureReason string

const (
	PersonalDiscoveryFailureNone                            PersonalDiscoveryFailureReason = "none"
	PersonalDiscoveryFailureResponseEmpty                   PersonalDiscoveryFailureReason = "response_empty"
	PersonalDiscoveryFailureResponseOversize                PersonalDiscoveryFailureReason = "response_oversize"
	PersonalDiscoveryFailureTopLevelInvalid                 PersonalDiscoveryFailureReason = "top_level_invalid"
	PersonalDiscoveryFailureModelsMissing                   PersonalDiscoveryFailureReason = "models_missing"
	PersonalDiscoveryFailureModelsDuplicate                 PersonalDiscoveryFailureReason = "models_duplicate"
	PersonalDiscoveryFailureModelsNotObject                 PersonalDiscoveryFailureReason = "models_not_object"
	PersonalDiscoveryFailureModelsStructureInvalid          PersonalDiscoveryFailureReason = "models_structure_invalid"
	PersonalDiscoveryFailureModelsMemberLimit               PersonalDiscoveryFailureReason = "models_member_limit"
	PersonalDiscoveryFailureModelsDuplicateID               PersonalDiscoveryFailureReason = "models_duplicate_id"
	PersonalDiscoveryFailureAgentModelSortsMissing          PersonalDiscoveryFailureReason = "agent_model_sorts_missing"
	PersonalDiscoveryFailureAgentModelSortsDuplicate        PersonalDiscoveryFailureReason = "agent_model_sorts_duplicate"
	PersonalDiscoveryFailureAgentModelSortsStructureInvalid PersonalDiscoveryFailureReason = "agent_model_sorts_structure_invalid"
	PersonalDiscoveryFailureAgentModelSelectorInvalid       PersonalDiscoveryFailureReason = "agent_model_selector_invalid"
)

type personalDiscoverySkipReason string

const (
	personalDiscoverySkipEntryNotObject  personalDiscoverySkipReason = "entry_not_object"
	personalDiscoverySkipInvalidFacts    personalDiscoverySkipReason = "invalid_facts"
	personalDiscoverySkipInvalidIdentity personalDiscoverySkipReason = "invalid_identity"
	personalDiscoverySkipDisabled        personalDiscoverySkipReason = "disabled"
	personalDiscoverySkipInvalidDisabled personalDiscoverySkipReason = "invalid_disabled"
)

type PersonalDiscoveryDiagnostics struct {
	responseBytes         int
	entriesSeen           int
	entriesSkipped        int
	entryNotObjectCount   int
	invalidFactsCount     int
	invalidIdentityCount  int
	disabledCount         int
	invalidDisabledCount  int
	selectorIDsCount      int
	selectorExcludedCount int
	failureReason         PersonalDiscoveryFailureReason
}

func (diagnostics PersonalDiscoveryDiagnostics) ResponseBytes() int {
	return diagnostics.responseBytes
}

func (diagnostics PersonalDiscoveryDiagnostics) EntriesSeen() int {
	return diagnostics.entriesSeen
}

func (diagnostics PersonalDiscoveryDiagnostics) EntriesSkipped() int {
	return diagnostics.entriesSkipped
}

func (diagnostics PersonalDiscoveryDiagnostics) FailureReason() PersonalDiscoveryFailureReason {
	return diagnostics.failureReason
}

func (diagnostics PersonalDiscoveryDiagnostics) EntryNotObjectCount() int {
	return diagnostics.entryNotObjectCount
}

func (diagnostics PersonalDiscoveryDiagnostics) InvalidFactsCount() int {
	return diagnostics.invalidFactsCount
}

func (diagnostics PersonalDiscoveryDiagnostics) InvalidIdentityCount() int {
	return diagnostics.invalidIdentityCount
}

func (diagnostics PersonalDiscoveryDiagnostics) DisabledCount() int { return diagnostics.disabledCount }
func (diagnostics PersonalDiscoveryDiagnostics) InvalidDisabledCount() int {
	return diagnostics.invalidDisabledCount
}

func (diagnostics PersonalDiscoveryDiagnostics) SelectorIDsCount() int {
	return diagnostics.selectorIDsCount
}

func (diagnostics PersonalDiscoveryDiagnostics) SelectorExcludedCount() int {
	return diagnostics.selectorExcludedCount
}

func (diagnostics PersonalDiscoveryDiagnostics) Valid() bool {
	return diagnostics.responseBytes >= 0 &&
		diagnostics.responseBytes <= maxModelDiscoveryResponseBytes+1 &&
		diagnostics.entriesSeen >= 0 &&
		diagnostics.entriesSeen <= maxPersonalModelMembers &&
		diagnostics.entriesSkipped >= 0 &&
		diagnostics.entriesSkipped <= diagnostics.entriesSeen &&
		diagnostics.entryNotObjectCount >= 0 &&
		diagnostics.entryNotObjectCount <= diagnostics.entriesSkipped &&
		diagnostics.invalidFactsCount >= 0 &&
		diagnostics.invalidFactsCount <= diagnostics.entriesSkipped &&
		diagnostics.invalidIdentityCount >= 0 &&
		diagnostics.invalidIdentityCount <= diagnostics.entriesSkipped &&
		diagnostics.disabledCount >= 0 && diagnostics.disabledCount <= diagnostics.entriesSkipped &&
		diagnostics.invalidDisabledCount >= 0 && diagnostics.invalidDisabledCount <= diagnostics.entriesSkipped &&
		diagnostics.selectorIDsCount >= 0 &&
		diagnostics.selectorIDsCount <= maxPersonalModelMembers &&
		diagnostics.selectorExcludedCount >= 0 &&
		diagnostics.selectorExcludedCount <= diagnostics.entriesSeen-diagnostics.entriesSkipped &&
		diagnostics.entryNotObjectCount+
			diagnostics.invalidFactsCount+
			diagnostics.invalidIdentityCount+diagnostics.disabledCount+diagnostics.invalidDisabledCount == diagnostics.entriesSkipped &&
		validPersonalDiscoveryFailureReason(diagnostics.failureReason)
}

func validPersonalDiscoveryFailureReason(reason PersonalDiscoveryFailureReason) bool {
	switch reason {
	case PersonalDiscoveryFailureNone,
		PersonalDiscoveryFailureResponseEmpty,
		PersonalDiscoveryFailureResponseOversize,
		PersonalDiscoveryFailureTopLevelInvalid,
		PersonalDiscoveryFailureModelsMissing,
		PersonalDiscoveryFailureModelsDuplicate,
		PersonalDiscoveryFailureModelsNotObject,
		PersonalDiscoveryFailureModelsStructureInvalid,
		PersonalDiscoveryFailureModelsMemberLimit,
		PersonalDiscoveryFailureModelsDuplicateID,
		PersonalDiscoveryFailureAgentModelSortsMissing,
		PersonalDiscoveryFailureAgentModelSortsDuplicate,
		PersonalDiscoveryFailureAgentModelSortsStructureInvalid,
		PersonalDiscoveryFailureAgentModelSelectorInvalid:
		return true
	default:
		return false
	}
}

func newPersonalDiscoveryDiagnostics(inputLength int) PersonalDiscoveryDiagnostics {
	if inputLength > maxModelDiscoveryResponseBytes+1 {
		inputLength = maxModelDiscoveryResponseBytes + 1
	}
	return PersonalDiscoveryDiagnostics{
		responseBytes: inputLength,
		failureReason: PersonalDiscoveryFailureNone,
	}
}

func (diagnostics *PersonalDiscoveryDiagnostics) skip(reason personalDiscoverySkipReason) {
	switch reason {
	case personalDiscoverySkipEntryNotObject:
		diagnostics.entryNotObjectCount++
	case personalDiscoverySkipInvalidFacts:
		diagnostics.invalidFactsCount++
	case personalDiscoverySkipInvalidIdentity:
		diagnostics.invalidIdentityCount++
	case personalDiscoverySkipDisabled:
		diagnostics.disabledCount++
	case personalDiscoverySkipInvalidDisabled:
		diagnostics.invalidDisabledCount++
	default:
		return
	}
	diagnostics.entriesSkipped++
}

type safePersonalModelsError struct{}

func (safePersonalModelsError) Error() string { return "google_personal_models_invalid" }

func personalModelsError() error { return safePersonalModelsError{} }

// personalDiscoveryFamily is the bounded, provider-field-derived family fact of
// one Personal discovery entry. It never retains the raw upstream value.
type personalDiscoveryFamily uint8

const (
	personalDiscoveryFamilyAbsent personalDiscoveryFamily = iota
	personalDiscoveryFamilyGemini
	personalDiscoveryFamilyClaude
	personalDiscoveryFamilyInternal
	personalDiscoveryFamilyOther
)

type personalModelFacts struct {
	displayName      models.DisplayName
	contextLimit     models.TokenLimit
	outputLimit      models.TokenLimit
	apiProvider      personalDiscoveryFamily
	modelProvider    personalDiscoveryFamily
	supportsImages   bool
	supportsThinking bool
	thinkingPresent  bool
	thinkingLevel    uint8
	hasThinkingLevel bool
	modelEnum        string
	disabled         bool
	invalidDisabled  bool
}

// family resolves the discovery provider fields into the serving family value.
// apiProvider has priority; modelProvider is consulted only when apiProvider is
// absent. An internal-only apiProvider rejects the entry.
func (facts personalModelFacts) family() (string, bool) {
	switch facts.apiProvider {
	case personalDiscoveryFamilyGemini:
		return "gemini", true
	case personalDiscoveryFamilyClaude:
		return "claude", true
	case personalDiscoveryFamilyInternal:
		return "", false
	case personalDiscoveryFamilyOther:
		return "other", true
	}
	switch facts.modelProvider {
	case personalDiscoveryFamilyGemini:
		return "gemini", true
	case personalDiscoveryFamilyClaude:
		return "claude", true
	case personalDiscoveryFamilyOther:
		return "other", true
	}
	return "other", true
}

func personalAPIProviderFamily(value []byte) personalDiscoveryFamily {
	switch {
	case bytes.Equal(value, []byte("API_PROVIDER_GOOGLE_GEMINI")):
		return personalDiscoveryFamilyGemini
	case bytes.Equal(value, []byte("API_PROVIDER_ANTHROPIC_VERTEX")):
		return personalDiscoveryFamilyClaude
	case bytes.Equal(value, []byte("API_PROVIDER_INTERNAL")):
		return personalDiscoveryFamilyInternal
	default:
		return personalDiscoveryFamilyOther
	}
}

func personalModelProviderFamily(value []byte) personalDiscoveryFamily {
	switch {
	case bytes.Equal(value, []byte("MODEL_PROVIDER_GOOGLE")):
		return personalDiscoveryFamilyGemini
	case bytes.Equal(value, []byte("MODEL_PROVIDER_ANTHROPIC")):
		return personalDiscoveryFamilyClaude
	default:
		return personalDiscoveryFamilyOther
	}
}

type personalModelCandidates struct {
	allIDs             map[string]struct{}
	validByID          map[string]models.ServingVariant
	metaByID           map[string]personalModelMeta
	entitlementSkipped map[string]struct{}
}

type personalAgentModelSelector struct {
	ids        []string
	seen       map[string]struct{}
	sortCount  int
	groupCount int
	invalid    bool
}

func newPersonalDiscoveryJSONParser(input []byte) boundedJSONParser {
	return newBoundedJSONParser(input, maxPersonalDiscoveryJSONTokens, maxModelDiscoveryResponseBytes)
}

func decodePersonalProject(input []byte) ([]byte, error) {
	parser := providerJSONParser{jsonByteParser: jsonByteParser{input: input}}
	var project []byte
	err := parser.object(func(key []byte) bool {
		if bytes.Equal(key, []byte("cloudaicompanionProject")) {
			if project != nil {
				return false
			}
			project = parser.stringValue()
			return project != nil
		}
		return parser.skipValue(1)
	})
	if err != nil || !validGoogleCloudProjectID(string(project)) {
		clear(project)
		return nil, personalModelsError()
	}
	return project, nil
}

func decodePersonalModelsWithDiagnostics(
	input []byte,
) (
	result models.ServingVariants,
	diagnostics PersonalDiscoveryDiagnostics,
	err error,
) {
	result, _, diagnostics, err = decodePersonalModelsWithMetaAndDiagnostics(input)
	return result, diagnostics, err
}

func decodePersonalModelsWithMetaAndDiagnostics(
	input []byte,
) (
	result models.ServingVariants,
	metaSnapshot personalModelMetaSnapshot,
	diagnostics PersonalDiscoveryDiagnostics,
	err error,
) {
	diagnostics = newPersonalDiscoveryDiagnostics(len(input))
	defer func() {
		if err != nil {
			result = models.ServingVariants{}
			metaSnapshot = personalModelMetaSnapshot{}
			if diagnostics.failureReason == PersonalDiscoveryFailureNone {
				diagnostics.failureReason = PersonalDiscoveryFailureTopLevelInvalid
			}
			err = personalModelsError()
		}
	}()
	if len(input) == 0 {
		diagnostics.failureReason = PersonalDiscoveryFailureResponseEmpty
		return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
	}
	if len(input) > maxModelDiscoveryResponseBytes {
		diagnostics.failureReason = PersonalDiscoveryFailureResponseOversize
		return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
	}
	parser := newPersonalDiscoveryJSONParser(input)
	parser.skipWhitespace()
	if !parser.countToken() || !parser.take('{') {
		diagnostics.failureReason = PersonalDiscoveryFailureTopLevelInvalid
		return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
	}
	parser.skipWhitespace()
	if parser.take('}') {
		diagnostics.failureReason = PersonalDiscoveryFailureModelsMissing
		return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
	}
	var candidates personalModelCandidates
	var selector personalAgentModelSelector
	modelsSeen := false
	agentModelSortsSeen := false
	topLevelFields := 0
	for {
		topLevelFields++
		if topLevelFields > maxPersonalDiscoveryTopLevelFields {
			diagnostics.failureReason = PersonalDiscoveryFailureTopLevelInvalid
			return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
		}
		key, ok := parser.string()
		if !ok {
			clear(key)
			diagnostics.failureReason = PersonalDiscoveryFailureTopLevelInvalid
			return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
		}
		isModels := bytes.Equal(key, []byte("models"))
		isAgentModelSorts := bytes.Equal(key, []byte("agentModelSorts"))
		clear(key)
		parser.skipWhitespace()
		if !parser.take(':') {
			diagnostics.failureReason = PersonalDiscoveryFailureTopLevelInvalid
			return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
		}
		parser.skipWhitespace()
		if isModels {
			if modelsSeen {
				diagnostics.failureReason = PersonalDiscoveryFailureModelsDuplicate
				return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
			}
			modelsSeen = true
			var failure PersonalDiscoveryFailureReason
			candidates, failure = parsePersonalModelsObject(&parser, &diagnostics)
			if failure != PersonalDiscoveryFailureNone {
				diagnostics.failureReason = failure
				return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
			}
		} else if isAgentModelSorts {
			if agentModelSortsSeen {
				diagnostics.failureReason = PersonalDiscoveryFailureAgentModelSortsDuplicate
				return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
			}
			agentModelSortsSeen = true
			var failure PersonalDiscoveryFailureReason
			selector, failure = parsePersonalAgentModelSorts(&parser)
			diagnostics.selectorIDsCount = len(selector.ids)
			if failure != PersonalDiscoveryFailureNone {
				diagnostics.failureReason = failure
				return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
			}
		} else if !parser.skipPersonalDiscoveryValue(1) {
			diagnostics.failureReason = PersonalDiscoveryFailureTopLevelInvalid
			return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
		}
		parser.skipWhitespace()
		if parser.take('}') {
			break
		}
		if !parser.take(',') {
			diagnostics.failureReason = PersonalDiscoveryFailureTopLevelInvalid
			return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
		}
		parser.skipWhitespace()
		if parser.peek('}') {
			diagnostics.failureReason = PersonalDiscoveryFailureTopLevelInvalid
			return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
		}
	}
	if !parser.complete() {
		diagnostics.failureReason = PersonalDiscoveryFailureTopLevelInvalid
		return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
	}
	if !modelsSeen {
		diagnostics.failureReason = PersonalDiscoveryFailureModelsMissing
		return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
	}
	if !agentModelSortsSeen {
		diagnostics.failureReason = PersonalDiscoveryFailureAgentModelSortsMissing
		return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
	}
	variants := make([]models.ServingVariant, 0, len(selector.ids))
	for _, modelID := range selector.ids {
		if _, exists := candidates.allIDs[modelID]; !exists {
			diagnostics.failureReason = PersonalDiscoveryFailureAgentModelSelectorInvalid
			return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
		}
		variant, valid := candidates.validByID[modelID]
		if !valid {
			if _, omitted := candidates.entitlementSkipped[modelID]; omitted {
				continue
			}
			diagnostics.failureReason = PersonalDiscoveryFailureAgentModelSelectorInvalid
			return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
		}
		variants = append(variants, variant)
	}
	diagnostics.selectorExcludedCount = len(candidates.validByID) - len(variants)
	result, err = models.NewServingVariants(variants)
	if err != nil {
		diagnostics.failureReason = PersonalDiscoveryFailureModelsStructureInvalid
		return models.ServingVariants{}, personalModelMetaSnapshot{}, diagnostics, personalModelsError()
	}
	metaSnapshot = buildPersonalModelMetaSnapshot(selector.ids, candidates.validByID, candidates.metaByID)
	return result, metaSnapshot, diagnostics, nil
}

func parsePersonalModelsObject(
	parser *boundedJSONParser,
	diagnostics *PersonalDiscoveryDiagnostics,
) (personalModelCandidates, PersonalDiscoveryFailureReason) {
	if !parser.countToken() || !parser.take('{') {
		if parser.skipPersonalDiscoveryValue(1) {
			return personalModelCandidates{}, PersonalDiscoveryFailureModelsNotObject
		}
		return personalModelCandidates{}, PersonalDiscoveryFailureModelsStructureInvalid
	}
	candidates := personalModelCandidates{
		allIDs:             make(map[string]struct{}),
		validByID:          make(map[string]models.ServingVariant),
		metaByID:           make(map[string]personalModelMeta),
		entitlementSkipped: make(map[string]struct{}),
	}
	parser.skipWhitespace()
	if parser.take('}') {
		return candidates, PersonalDiscoveryFailureNone
	}
	for {
		modelIDBytes, ok := parser.string()
		if !ok {
			clear(modelIDBytes)
			return personalModelCandidates{}, PersonalDiscoveryFailureModelsStructureInvalid
		}
		if len(candidates.allIDs) >= maxPersonalModelMembers {
			clear(modelIDBytes)
			return personalModelCandidates{}, PersonalDiscoveryFailureModelsMemberLimit
		}
		modelID := string(modelIDBytes)
		clear(modelIDBytes)
		if _, duplicate := candidates.allIDs[modelID]; duplicate {
			return personalModelCandidates{}, PersonalDiscoveryFailureModelsDuplicateID
		}
		candidates.allIDs[modelID] = struct{}{}
		diagnostics.entriesSeen++
		parser.skipWhitespace()
		if !parser.take(':') {
			return personalModelCandidates{}, PersonalDiscoveryFailureModelsStructureInvalid
		}
		parser.skipWhitespace()
		valueStart := parser.offset
		if !parser.skipPersonalDiscoveryValue(1) {
			return personalModelCandidates{}, PersonalDiscoveryFailureModelsStructureInvalid
		}
		value := parser.input[valueStart:parser.offset]
		if len(value) == 0 || value[0] != '{' {
			diagnostics.skip(personalDiscoverySkipEntryNotObject)
		} else {
			entryParser := newPersonalDiscoveryJSONParser(value)
			facts, err := parsePersonalModelEntry(&entryParser)
			if err != nil || !entryParser.complete() {
				diagnostics.skip(personalDiscoverySkipInvalidFacts)
			} else {
				variant, err := mapPersonalModelVariant(modelID, facts)
				if err != nil {
					diagnostics.skip(personalDiscoverySkipInvalidIdentity)
				} else if facts.invalidDisabled {
					diagnostics.skip(personalDiscoverySkipInvalidDisabled)
					candidates.entitlementSkipped[modelID] = struct{}{}
				} else if facts.disabled {
					diagnostics.skip(personalDiscoverySkipDisabled)
					candidates.entitlementSkipped[modelID] = struct{}{}
				} else {
					candidates.validByID[modelID] = variant
					candidates.metaByID[modelID] = personalModelMeta{
						family:           variant.FamilyID().String(),
						supportsThinking: facts.supportsThinking,
						thinkingLevel:    facts.thinkingLevel,
						hasThinkingLevel: facts.hasThinkingLevel,
						modelEnum:        facts.modelEnum,
					}
				}
			}
		}
		parser.skipWhitespace()
		if parser.take('}') {
			return candidates, PersonalDiscoveryFailureNone
		}
		if !parser.take(',') {
			return personalModelCandidates{}, PersonalDiscoveryFailureModelsStructureInvalid
		}
		parser.skipWhitespace()
		if parser.peek('}') {
			return personalModelCandidates{}, PersonalDiscoveryFailureModelsStructureInvalid
		}
	}
}

func parsePersonalAgentModelSorts(
	parser *boundedJSONParser,
) (personalAgentModelSelector, PersonalDiscoveryFailureReason) {
	selector := personalAgentModelSelector{
		ids:  make([]string, 0),
		seen: make(map[string]struct{}),
	}
	if !parser.countToken() || !parser.take('[') {
		return selector, PersonalDiscoveryFailureAgentModelSortsStructureInvalid
	}
	parser.skipWhitespace()
	if parser.take(']') {
		return selector, PersonalDiscoveryFailureNone
	}
	for {
		selector.sortCount++
		if selector.sortCount > maxPersonalModelMembers ||
			!parsePersonalAgentModelSort(parser, &selector) {
			if selector.invalid {
				return selector, PersonalDiscoveryFailureAgentModelSelectorInvalid
			}
			return selector, PersonalDiscoveryFailureAgentModelSortsStructureInvalid
		}
		parser.skipWhitespace()
		if parser.take(']') {
			return selector, PersonalDiscoveryFailureNone
		}
		if !parser.take(',') {
			return selector, PersonalDiscoveryFailureAgentModelSortsStructureInvalid
		}
		parser.skipWhitespace()
		if parser.peek(']') {
			return selector, PersonalDiscoveryFailureAgentModelSortsStructureInvalid
		}
	}
}

func parsePersonalAgentModelSort(
	parser *boundedJSONParser,
	selector *personalAgentModelSelector,
) bool {
	return parsePersonalAgentSelectorObject(parser, selector, "groups", parsePersonalAgentModelGroups)
}

func parsePersonalAgentModelGroups(
	parser *boundedJSONParser,
	selector *personalAgentModelSelector,
) bool {
	if selector == nil || !parser.countToken() || !parser.take('[') {
		return false
	}
	parser.skipWhitespace()
	if parser.take(']') {
		return true
	}
	for {
		selector.groupCount++
		if selector.groupCount > maxPersonalModelMembers ||
			!parsePersonalAgentModelGroup(parser, selector) {
			return false
		}
		parser.skipWhitespace()
		if parser.take(']') {
			return true
		}
		if !parser.take(',') {
			return false
		}
		parser.skipWhitespace()
		if parser.peek(']') {
			return false
		}
	}
}

func parsePersonalAgentModelGroup(
	parser *boundedJSONParser,
	selector *personalAgentModelSelector,
) bool {
	return parsePersonalAgentSelectorObject(parser, selector, "modelIds", parsePersonalAgentModelIDs)
}

func parsePersonalAgentSelectorObject(
	parser *boundedJSONParser,
	selector *personalAgentModelSelector,
	childKey string,
	parseChild func(*boundedJSONParser, *personalAgentModelSelector) bool,
) bool {
	if selector == nil || !parser.countToken() || !parser.take('{') {
		return false
	}
	seen := make(map[string]struct{}, maxPersonalModelFields)
	childSeen := false
	parser.skipWhitespace()
	if parser.take('}') {
		return false
	}
	for {
		keyBytes, ok := parser.string()
		if !ok || len(seen) >= maxPersonalModelFields {
			clear(keyBytes)
			return false
		}
		key := string(keyBytes)
		clear(keyBytes)
		if _, duplicate := seen[key]; duplicate {
			return false
		}
		seen[key] = struct{}{}
		parser.skipWhitespace()
		if !parser.take(':') {
			return false
		}
		parser.skipWhitespace()
		switch key {
		case "displayName":
			value, valid := parser.string()
			clear(value)
			if !valid {
				return false
			}
		case childKey:
			childSeen = true
			if !parseChild(parser, selector) {
				return false
			}
		default:
			if !parser.skipPersonalDiscoveryValue(1) {
				return false
			}
		}
		parser.skipWhitespace()
		if parser.take('}') {
			return childSeen
		}
		if !parser.take(',') {
			return false
		}
		parser.skipWhitespace()
		if parser.peek('}') {
			return false
		}
	}
}

func parsePersonalAgentModelIDs(
	parser *boundedJSONParser,
	selector *personalAgentModelSelector,
) bool {
	if selector == nil || !parser.countToken() || !parser.take('[') {
		return false
	}
	parser.skipWhitespace()
	if parser.take(']') {
		return true
	}
	for {
		if len(selector.ids) >= maxPersonalModelMembers {
			return false
		}
		modelIDBytes, ok := parser.string()
		if !ok {
			clear(modelIDBytes)
			return false
		}
		modelID := string(modelIDBytes)
		clear(modelIDBytes)
		if _, err := models.ParseProviderModelID(modelID); err != nil {
			selector.invalid = true
			return false
		}
		if _, duplicate := selector.seen[modelID]; duplicate {
			selector.invalid = true
			return false
		}
		selector.seen[modelID] = struct{}{}
		selector.ids = append(selector.ids, modelID)
		parser.skipWhitespace()
		if parser.take(']') {
			return true
		}
		if !parser.take(',') {
			return false
		}
		parser.skipWhitespace()
		if parser.peek(']') {
			return false
		}
	}
}

func (parser *boundedJSONParser) skipPersonalDiscoveryValue(depth int) bool {
	if depth > maxPersonalDiscoveryJSONDepth || parser.offset >= len(parser.input) ||
		!parser.countToken() {
		return false
	}
	switch parser.input[parser.offset] {
	case '"':
		return parser.skipRawJSONString()
	case '{':
		parser.offset++
		parser.skipWhitespace()
		if parser.take('}') {
			return true
		}
		fields := 0
		for {
			fields++
			if fields > maxPersonalDiscoveryTopLevelFields || !parser.skipRawJSONString() {
				return false
			}
			parser.skipWhitespace()
			if !parser.take(':') {
				return false
			}
			parser.skipWhitespace()
			if !parser.skipPersonalDiscoveryValue(depth + 1) {
				return false
			}
			parser.skipWhitespace()
			if parser.take('}') {
				return true
			}
			if !parser.take(',') {
				return false
			}
			parser.skipWhitespace()
			if parser.peek('}') {
				return false
			}
		}
	case '[':
		parser.offset++
		parser.skipWhitespace()
		if parser.take(']') {
			return true
		}
		members := 0
		for {
			members++
			if members > maxPersonalDiscoveryJSONTokens ||
				!parser.skipPersonalDiscoveryValue(depth+1) {
				return false
			}
			parser.skipWhitespace()
			if parser.take(']') {
				return true
			}
			if !parser.take(',') {
				return false
			}
			parser.skipWhitespace()
			if parser.peek(']') {
				return false
			}
		}
	case 't':
		return parser.skipPersonalLiteral("true")
	case 'f':
		return parser.skipPersonalLiteral("false")
	case 'n':
		return parser.skipPersonalLiteral("null")
	default:
		proxy := providerJSONParser{jsonByteParser: parser.jsonByteParser}
		ok := proxy.number()
		parser.offset = proxy.offset
		return ok
	}
}

func (parser *boundedJSONParser) skipRawJSONString() bool {
	start := parser.offset
	if !parser.take('"') {
		return false
	}
	escaped := false
	for parser.offset < len(parser.input) {
		value := parser.input[parser.offset]
		parser.offset++
		if escaped {
			escaped = false
			continue
		}
		if value == '\\' {
			escaped = true
			continue
		}
		if value != '"' {
			continue
		}
		return json.Valid(parser.input[start:parser.offset])
	}
	return false
}

func (parser *boundedJSONParser) skipPersonalLiteral(value string) bool {
	if parser.offset+len(value) > len(parser.input) ||
		!bytes.Equal(parser.input[parser.offset:parser.offset+len(value)], []byte(value)) {
		return false
	}
	parser.offset += len(value)
	return true
}

func parsePersonalModelEntry(parser *boundedJSONParser) (personalModelFacts, error) {
	facts := personalModelFacts{
		displayName:  models.AbsentDisplayName(),
		contextLimit: models.AbsentTokenLimit(),
		outputLimit:  models.AbsentTokenLimit(),
	}
	if !parser.countToken() || !parser.take('{') {
		return personalModelFacts{}, personalModelsError()
	}
	seen := make(map[string]struct{}, maxPersonalModelFields)
	parser.skipWhitespace()
	if parser.take('}') {
		return facts, nil
	}
	for {
		keyBytes, ok := parser.string()
		if !ok || len(seen) >= maxPersonalModelFields {
			clear(keyBytes)
			return personalModelFacts{}, personalModelsError()
		}
		key := string(keyBytes)
		clear(keyBytes)
		if _, duplicate := seen[key]; duplicate {
			return personalModelFacts{}, personalModelsError()
		}
		seen[key] = struct{}{}
		parser.skipWhitespace()
		if !parser.take(':') {
			return personalModelFacts{}, personalModelsError()
		}
		parser.skipWhitespace()
		if err := parsePersonalModelFact(parser, key, &facts); err != nil {
			return personalModelFacts{}, err
		}
		parser.skipWhitespace()
		if parser.take('}') {
			return facts, nil
		}
		if !parser.take(',') {
			return personalModelFacts{}, personalModelsError()
		}
		parser.skipWhitespace()
		if parser.peek('}') {
			return personalModelFacts{}, personalModelsError()
		}
	}
}

func parsePersonalModelFact(parser *boundedJSONParser, key string, facts *personalModelFacts) error {
	switch key {
	case "disabled":
		if parser.peek('t') || parser.peek('f') {
			value, ok := parser.boolean()
			if !ok {
				return personalModelsError()
			}
			facts.disabled = value
		} else {
			if !parser.skipPersonalDiscoveryValue(1) {
				return personalModelsError()
			}
			facts.invalidDisabled = true
		}
	case "displayName":
		value, ok := parser.string()
		if !ok {
			return personalModelsError()
		}
		parsed, err := models.ParseDisplayName(string(value))
		clear(value)
		if err != nil {
			return personalModelsError()
		}
		facts.displayName = parsed
	case "apiProvider":
		value, ok := parser.string()
		if !ok || len(value) == 0 {
			clear(value)
			return personalModelsError()
		}
		facts.apiProvider = personalAPIProviderFamily(value)
		clear(value)
	case "modelProvider":
		value, ok := parser.string()
		if !ok || len(value) == 0 {
			clear(value)
			return personalModelsError()
		}
		facts.modelProvider = personalModelProviderFamily(value)
		clear(value)
	case "maxTokens", "maxOutputTokens":
		value, ok := parser.uint64(false)
		if !ok {
			return personalModelsError()
		}
		limit, err := models.NewTokenLimit(value)
		if err != nil {
			return personalModelsError()
		}
		if key == "maxTokens" {
			facts.contextLimit = limit
		} else {
			facts.outputLimit = limit
		}
	case "thinkingBudget":
		if !parsePersonalThinkingBudget(parser) {
			return personalModelsError()
		}
		facts.thinkingPresent = true
	case "supportsImages":
		value, ok := parser.boolean()
		if !ok {
			return personalModelsError()
		}
		facts.supportsImages = value
	case "supportsThinking":
		value, ok := parser.boolean()
		if !ok {
			return personalModelsError()
		}
		facts.supportsThinking = value
	case "recommended":
		if _, ok := parser.boolean(); !ok {
			return personalModelsError()
		}
	case "thinkingLevel":
		valueStart := parser.offset
		if !parser.skipPersonalDiscoveryValue(1) {
			return personalModelsError()
		}
		if level, ok := parseSoftPersonalThinkingLevel(parser.input[valueStart:parser.offset]); ok {
			facts.thinkingLevel = level
			facts.hasThinkingLevel = true
		}
	case "model":
		valueStart := parser.offset
		if !parser.skipPersonalDiscoveryValue(1) {
			return personalModelsError()
		}
		if enum, ok := parseSoftPersonalModelEnum(parser.input[valueStart:parser.offset]); ok {
			facts.modelEnum = enum
		}
	default:
		if !parser.skipPersonalDiscoveryValue(1) {
			return personalModelsError()
		}
	}
	return nil
}

func parseSoftPersonalThinkingLevel(raw []byte) (uint8, bool) {
	switch {
	case bytes.Equal(raw, []byte("1")):
		return 1, true
	case bytes.Equal(raw, []byte("2")):
		return 2, true
	case bytes.Equal(raw, []byte("3")):
		return 3, true
	case bytes.Equal(raw, []byte("100")):
		return 100, true
	default:
		return 0, false
	}
}

func parseSoftPersonalModelEnum(raw []byte) (string, bool) {
	if len(raw) < 3 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	sub := newPersonalDiscoveryJSONParser(raw)
	value, ok := sub.string()
	if !ok || !sub.complete() {
		clear(value)
		return "", false
	}
	if !validPersonalModelEnum(value) {
		clear(value)
		return "", false
	}
	result := string(value)
	clear(value)
	return result, true
}

func validPersonalModelEnum(value []byte) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	if value[0] < 'A' || value[0] > 'Z' {
		return false
	}
	for index := 1; index < len(value); index++ {
		b := value[index]
		if (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' {
			continue
		}
		return false
	}
	return true
}

func parsePersonalThinkingBudget(parser *boundedJSONParser) bool {
	if parser.peek('-') {
		if !parser.countToken() {
			return false
		}
		if parser.offset+1 >= len(parser.input) || parser.input[parser.offset+1] != '1' {
			return false
		}
		if parser.offset+2 < len(parser.input) {
			next := parser.input[parser.offset+2]
			switch next {
			case ',', '}', ' ', '\t', '\n', '\r':
			default:
				return false
			}
		}
		parser.offset += 2
		return true
	}
	_, ok := parser.uint64(true)
	return ok
}

func mapPersonalModelVariant(modelID string, facts personalModelFacts) (models.ServingVariant, error) {
	providerModelID, err := models.ParseProviderModelID(modelID)
	if err != nil {
		return models.ServingVariant{}, personalModelsError()
	}
	lower := asciiLower(modelID)
	if strings.HasPrefix(lower, "chat_") || strings.HasPrefix(lower, "tab_") ||
		strings.HasSuffix(lower, "-tiered") {
		return models.ServingVariant{}, personalModelsError()
	}
	familyValue, familyOK := facts.family()
	if !familyOK {
		return models.ServingVariant{}, personalModelsError()
	}
	hostModelValue := modelID
	if familyValue == "gemini" {
		if displayName, present := facts.displayName.Value(); present {
			if projected, recognized := projectPersonalGeminiHostModelID(displayName); recognized {
				hostModelValue = projected
			}
		}
	}
	hostModelID, err := models.ParseHostModelID(hostModelValue)
	if err != nil {
		return models.ServingVariant{}, personalModelsError()
	}
	executionModelID, err := models.ParseUpstreamExecutionModelID(modelID)
	if err != nil {
		return models.ServingVariant{}, personalModelsError()
	}
	familyID, err := models.ParseFamilyID(familyValue)
	if err != nil {
		return models.ServingVariant{}, personalModelsError()
	}
	capabilities := []models.Capability{models.CapabilityText}
	if facts.supportsImages {
		capabilities = append(capabilities, models.CapabilityImageInput)
	}
	if facts.supportsThinking || facts.thinkingPresent {
		capabilities = append(capabilities, models.CapabilityThinking)
	}
	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID: hostModelID, ProviderModelID: providerModelID,
		UpstreamExecutionModelID: executionModelID, FamilyID: familyID,
		DisplayName: facts.displayName, Capabilities: capabilities,
		ContextTokenLimit: facts.contextLimit, OutputTokenLimit: facts.outputLimit,
		Freshness: models.FreshnessFresh,
	})
	if err != nil {
		return models.ServingVariant{}, personalModelsError()
	}
	return variant, nil
}

func projectPersonalGeminiHostModelID(displayName string) (string, bool) {
	const prefix = "Gemini "
	if len(displayName) <= len(prefix) || len(displayName) > maxPersonalGeminiDisplayNameBytes ||
		!strings.HasPrefix(displayName, prefix) {
		return "", false
	}
	body := displayName[len(prefix):]
	segments := make([]string, 0, 8)
	index := 0
	versionStart := index
	for {
		componentStart := index
		for index < len(body) && asciiDigit(body[index]) {
			index++
		}
		if componentStart == index {
			return "", false
		}
		if index >= len(body) || body[index] != '.' {
			break
		}
		index++
	}
	segments = append(segments, body[versionStart:index])
	if index >= len(body) || body[index] != ' ' {
		return "", false
	}
	index++
	productTokens := 0
	for {
		if index >= len(body) {
			return "", false
		}
		if body[index] == '(' {
			if productTokens == 0 {
				return "", false
			}
			index++
			qualifierTokens := 0
			for {
				start := index
				for index < len(body) && asciiAlphaNumeric(body[index]) {
					index++
				}
				if start == index {
					return "", false
				}
				segments = append(segments, body[start:index])
				qualifierTokens++
				if index < len(body) && body[index] == ')' {
					index++
					if qualifierTokens == 0 || index != len(body) {
						return "", false
					}
					return projectedPersonalGeminiHostModelID(segments), true
				}
				if index >= len(body) || body[index] != ' ' {
					return "", false
				}
				index++
			}
		}
		start := index
		for index < len(body) && asciiAlphaNumeric(body[index]) {
			index++
		}
		if start == index {
			return "", false
		}
		segments = append(segments, body[start:index])
		productTokens++
		if index == len(body) {
			return projectedPersonalGeminiHostModelID(segments), true
		}
		if body[index] != ' ' {
			return "", false
		}
		index++
	}
}

func projectedPersonalGeminiHostModelID(segments []string) string {
	var builder strings.Builder
	builder.Grow(len("gemini-") + maxPersonalGeminiDisplayNameBytes)
	builder.WriteString("gemini-")
	for index, segment := range segments {
		if index > 0 {
			builder.WriteByte('-')
		}
		for offset := range len(segment) {
			character := segment[offset]
			if character >= 'A' && character <= 'Z' {
				character += 'a' - 'A'
			}
			builder.WriteByte(character)
		}
	}
	return builder.String()
}

func asciiDigit(value byte) bool {
	return value >= '0' && value <= '9'
}

func asciiAlphaNumeric(value byte) bool {
	return asciiDigit(value) || value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z'
}
