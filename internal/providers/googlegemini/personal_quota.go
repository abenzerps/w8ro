package googlegemini

import (
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	maxPersonalQuotaJSONTokens = 32_768

	maxPersonalQuotaGroups  = 64
	maxPersonalQuotaBuckets = 16_384
	maxPersonalQuotaFields  = 64
	maxPersonalQuotaRows    = 64
)

// PersonalQuotaDiagnostics contains bounded structural counters only. It never
// carries provider body values, account identity, or quota values.
type PersonalQuotaDiagnostics struct {
	responseBytes       int
	groupsSeen          int
	invalidGroupCount   int
	bucketsSeen         int
	invalidBucketCount  int
	disabledBucketCount int
	authoritativeEmpty  bool
}

func (diagnostics PersonalQuotaDiagnostics) ResponseBytes() int {
	return diagnostics.responseBytes
}

func (diagnostics PersonalQuotaDiagnostics) GroupsSeen() int {
	return diagnostics.groupsSeen
}

func (diagnostics PersonalQuotaDiagnostics) InvalidGroupCount() int {
	return diagnostics.invalidGroupCount
}

func (diagnostics PersonalQuotaDiagnostics) BucketsSeen() int {
	return diagnostics.bucketsSeen
}

func (diagnostics PersonalQuotaDiagnostics) InvalidBucketCount() int {
	return diagnostics.invalidBucketCount
}

func (diagnostics PersonalQuotaDiagnostics) DisabledBucketCount() int {
	return diagnostics.disabledBucketCount
}

func (diagnostics PersonalQuotaDiagnostics) AuthoritativeEmpty() bool {
	return diagnostics.authoritativeEmpty
}

func (diagnostics PersonalQuotaDiagnostics) Valid() bool {
	return diagnostics.responseBytes >= 0 &&
		diagnostics.responseBytes <= maxModelDiscoveryResponseBytes+1 &&
		diagnostics.groupsSeen >= 0 &&
		diagnostics.groupsSeen <= maxPersonalQuotaGroups &&
		diagnostics.invalidGroupCount >= 0 &&
		diagnostics.invalidGroupCount <= diagnostics.groupsSeen &&
		diagnostics.bucketsSeen >= 0 &&
		diagnostics.bucketsSeen <= maxPersonalQuotaBuckets &&
		diagnostics.invalidBucketCount >= 0 &&
		diagnostics.invalidBucketCount <= diagnostics.bucketsSeen &&
		diagnostics.disabledBucketCount >= 0 &&
		diagnostics.disabledBucketCount <= diagnostics.bucketsSeen
}

func newPersonalQuotaDiagnostics(responseBytes int) PersonalQuotaDiagnostics {
	if responseBytes > maxModelDiscoveryResponseBytes+1 {
		responseBytes = maxModelDiscoveryResponseBytes + 1
	}
	return PersonalQuotaDiagnostics{responseBytes: responseBytes}
}

type rawQuotaBucketFacts struct {
	bucketID        models.QuotaBucketID
	window          *models.QuotaWindow
	groupLabel      *models.QuotaLabel
	groupOrdinal    *uint16
	bucketLabel     *models.QuotaLabel
	remainingMicros *int64
	resetAt         *accounts.Timestamp
}

type personalQuotaDecodeState struct {
	buckets             map[string]rawQuotaBucketFacts
	groupOrdinals       map[string]uint16
	validBucketArrays   int
	explicitEmptyArrays int
	validBuckets        int
	diagnostics         *PersonalQuotaDiagnostics
}

type quotaJSONParser struct {
	providerJSONParser
	tokens      int
	stringBytes int
}

func newQuotaJSONParser(input []byte) quotaJSONParser {
	return quotaJSONParser{providerJSONParser: providerJSONParser{jsonByteParser: jsonByteParser{input: input}}}
}

func (parser *quotaJSONParser) countToken() bool {
	parser.tokens++
	return parser.tokens <= maxPersonalQuotaJSONTokens
}

func (parser *quotaJSONParser) string() ([]byte, bool) {
	if !parser.countToken() {
		return nil, false
	}
	value, ok := parser.parseString()
	if !ok || len(value) > maxModelDiscoveryResponseBytes-parser.stringBytes {
		clear(value)
		return nil, false
	}
	parser.stringBytes += len(value)
	return value, true
}

func (parser *quotaJSONParser) complete() bool {
	parser.skipWhitespace()
	return parser.offset == len(parser.input)
}

func decodePersonalQuotaWithDiagnostics(
	input []byte,
) (result []app.QuotaBucketRow, diagnostics PersonalQuotaDiagnostics, err error) {
	diagnostics = newPersonalQuotaDiagnostics(len(input))
	defer func() {
		if err != nil {
			result = nil
			diagnostics.authoritativeEmpty = false
			err = app.ErrQuotaUnavailable
		}
	}()
	if len(input) == 0 || len(input) > maxModelDiscoveryResponseBytes {
		return nil, diagnostics, app.ErrQuotaUnavailable
	}
	parser := newQuotaJSONParser(input)
	state := personalQuotaDecodeState{
		buckets:       make(map[string]rawQuotaBucketFacts),
		groupOrdinals: make(map[string]uint16),
		diagnostics:   &diagnostics,
	}
	parser.skipWhitespace()
	if !parser.countToken() || !parser.take('{') {
		return nil, diagnostics, app.ErrQuotaUnavailable
	}
	groupsPresent := false
	seenKeys := make(map[string]struct{}, maxPersonalQuotaFields)
	parser.skipWhitespace()
	if parser.take('}') {
		return nil, diagnostics, app.ErrQuotaUnavailable
	}
	for {
		keyBytes, ok := parser.string()
		if !ok || len(seenKeys) >= maxPersonalQuotaFields {
			clear(keyBytes)
			return nil, diagnostics, app.ErrQuotaUnavailable
		}
		key := string(keyBytes)
		clear(keyBytes)
		if _, duplicate := seenKeys[key]; duplicate {
			return nil, diagnostics, app.ErrQuotaUnavailable
		}
		seenKeys[key] = struct{}{}
		parser.skipWhitespace()
		if !parser.take(':') {
			return nil, diagnostics, app.ErrQuotaUnavailable
		}
		parser.skipWhitespace()
		if key == "groups" {
			groupsPresent = true
			if err := parsePersonalQuotaGroups(&parser, &state); err != nil {
				return nil, diagnostics, err
			}
		} else if !parser.skipValue(1) {
			return nil, diagnostics, app.ErrQuotaUnavailable
		}
		parser.skipWhitespace()
		if parser.take('}') {
			break
		}
		if !parser.take(',') {
			return nil, diagnostics, app.ErrQuotaUnavailable
		}
		parser.skipWhitespace()
		if parser.peek('}') {
			return nil, diagnostics, app.ErrQuotaUnavailable
		}
	}
	if !groupsPresent || !parser.complete() {
		return nil, diagnostics, app.ErrQuotaUnavailable
	}
	rows, err := state.rows()
	if err != nil {
		return nil, diagnostics, err
	}
	if len(rows) == 0 {
		switch {
		case diagnostics.groupsSeen == 0:
			diagnostics.authoritativeEmpty = true
		case state.validBucketArrays == 0:
			return nil, diagnostics, app.ErrQuotaUnavailable
		case state.validBuckets > 0 || state.explicitEmptyArrays > 0:
			diagnostics.authoritativeEmpty = true
		default:
			return nil, diagnostics, app.ErrQuotaUnavailable
		}
	}
	return rows, diagnostics, nil
}

func parsePersonalQuotaGroups(
	parser *quotaJSONParser,
	state *personalQuotaDecodeState,
) error {
	if !parser.countToken() || !parser.take('[') {
		if !parser.skipValue(1) {
			return app.ErrQuotaUnavailable
		}
		return app.ErrQuotaUnavailable
	}
	parser.skipWhitespace()
	if parser.take(']') {
		return nil
	}
	for {
		if state.diagnostics.groupsSeen >= maxPersonalQuotaGroups || !parser.countToken() {
			return app.ErrQuotaUnavailable
		}
		groupOrdinal := uint16(state.diagnostics.groupsSeen) //nolint:gosec // groupsSeen starts at zero and is capped at maxPersonalQuotaGroups (64).
		state.diagnostics.groupsSeen++
		if parser.peek('{') {
			valid, err := parsePersonalQuotaGroup(parser, state, groupOrdinal)
			if err != nil {
				return err
			}
			if !valid {
				state.diagnostics.invalidGroupCount++
			}
		} else {
			if !parser.skipValue(1) {
				return app.ErrQuotaUnavailable
			}
			state.diagnostics.invalidGroupCount++
		}
		parser.skipWhitespace()
		if parser.take(']') {
			return nil
		}
		if !parser.take(',') {
			return app.ErrQuotaUnavailable
		}
		parser.skipWhitespace()
		if parser.peek(']') {
			return app.ErrQuotaUnavailable
		}
	}
}

func parsePersonalQuotaGroup(
	parser *quotaJSONParser,
	state *personalQuotaDecodeState,
	groupOrdinal uint16,
) (bool, error) {
	if !parser.countToken() || !parser.take('{') {
		return false, app.ErrQuotaUnavailable
	}
	bucketsPresent := false
	bucketsValid := false
	metadataValid := true
	var groupLabel *models.QuotaLabel
	groupBuckets := make([]rawQuotaBucketFacts, 0)
	seenKeys := make(map[string]struct{}, maxPersonalQuotaFields)
	parser.skipWhitespace()
	if parser.take('}') {
		return false, nil
	}
	for {
		keyBytes, ok := parser.string()
		if !ok || len(seenKeys) >= maxPersonalQuotaFields {
			clear(keyBytes)
			return false, app.ErrQuotaUnavailable
		}
		key := string(keyBytes)
		clear(keyBytes)
		if _, duplicate := seenKeys[key]; duplicate {
			return false, app.ErrQuotaUnavailable
		}
		seenKeys[key] = struct{}{}
		parser.skipWhitespace()
		if !parser.take(':') {
			return false, app.ErrQuotaUnavailable
		}
		parser.skipWhitespace()
		switch key {
		case "displayName":
			label, semanticValid, parseErr := parseQuotaLabel(parser)
			if parseErr != nil {
				return false, parseErr
			}
			if semanticValid {
				groupLabel = &label
			} else {
				metadataValid = false
			}
		case "buckets":
			bucketsPresent = true
			if parser.peek('[') {
				if err := parsePersonalQuotaBuckets(parser, state, &groupBuckets); err != nil {
					return false, err
				}
				bucketsValid = true
			} else if !parser.skipValue(1) {
				return false, app.ErrQuotaUnavailable
			}
		default:
			if !parser.skipValue(1) {
				return false, app.ErrQuotaUnavailable
			}
		}
		parser.skipWhitespace()
		if parser.take('}') {
			if bucketsPresent && bucketsValid {
				for _, facts := range groupBuckets {
					ordinal := groupOrdinal
					facts.groupOrdinal = &ordinal
					if groupLabel != nil {
						label := *groupLabel
						facts.groupLabel = &label
					}
					if err := state.add(facts); err != nil {
						return false, err
					}
				}
				state.validBucketArrays++
				return metadataValid, nil
			}
			return false, nil
		}
		if !parser.take(',') {
			return false, app.ErrQuotaUnavailable
		}
		parser.skipWhitespace()
		if parser.peek('}') {
			return false, app.ErrQuotaUnavailable
		}
	}
}

func parsePersonalQuotaBuckets(
	parser *quotaJSONParser,
	state *personalQuotaDecodeState,
	groupBuckets *[]rawQuotaBucketFacts,
) error {
	if !parser.countToken() || !parser.take('[') {
		return app.ErrQuotaUnavailable
	}
	parser.skipWhitespace()
	if parser.take(']') {
		state.explicitEmptyArrays++
		return nil
	}
	for {
		if state.diagnostics.bucketsSeen >= maxPersonalQuotaBuckets || !parser.countToken() {
			return app.ErrQuotaUnavailable
		}
		state.diagnostics.bucketsSeen++
		if parser.peek('{') {
			facts, emit, valid, err := parsePersonalQuotaBucket(parser, state)
			if err != nil {
				return err
			}
			if !valid {
				state.diagnostics.invalidBucketCount++
			} else if emit {
				*groupBuckets = append(*groupBuckets, facts)
			}
		} else {
			if !parser.skipValue(1) {
				return app.ErrQuotaUnavailable
			}
			state.diagnostics.invalidBucketCount++
		}
		parser.skipWhitespace()
		if parser.take(']') {
			return nil
		}
		if !parser.take(',') {
			return app.ErrQuotaUnavailable
		}
		parser.skipWhitespace()
		if parser.peek(']') {
			return app.ErrQuotaUnavailable
		}
	}
}

func parsePersonalQuotaBucket(
	parser *quotaJSONParser,
	state *personalQuotaDecodeState,
) (rawQuotaBucketFacts, bool, bool, error) {
	if !parser.countToken() || !parser.take('{') {
		return rawQuotaBucketFacts{}, false, false, app.ErrQuotaUnavailable
	}
	var bucketID models.QuotaBucketID
	var bucketIDPresent bool
	var window *models.QuotaWindow
	var bucketLabel *models.QuotaLabel
	var remainingMicros int64
	var remainingPresent bool
	var resetAt accounts.Timestamp
	var resetPresent bool
	var disabled bool
	var disabledPresent bool
	valid := true
	seenKeys := make(map[string]struct{}, maxPersonalQuotaFields)
	parser.skipWhitespace()
	if parser.take('}') {
		return rawQuotaBucketFacts{}, false, false, nil
	}
	for {
		keyBytes, ok := parser.string()
		if !ok || len(seenKeys) >= maxPersonalQuotaFields {
			clear(keyBytes)
			return rawQuotaBucketFacts{}, false, false, app.ErrQuotaUnavailable
		}
		key := string(keyBytes)
		clear(keyBytes)
		if _, duplicate := seenKeys[key]; duplicate {
			return rawQuotaBucketFacts{}, false, false, app.ErrQuotaUnavailable
		}
		seenKeys[key] = struct{}{}
		parser.skipWhitespace()
		if !parser.take(':') {
			return rawQuotaBucketFacts{}, false, false, app.ErrQuotaUnavailable
		}
		parser.skipWhitespace()
		switch key {
		case "bucketId":
			value, semanticValid, parseErr := parseQuotaBucketID(parser)
			if parseErr != nil {
				return rawQuotaBucketFacts{}, false, false, parseErr
			}
			if semanticValid {
				bucketID = value
				bucketIDPresent = true
			} else {
				valid = false
			}
		case "window":
			value, semanticValid, parseErr := parseQuotaWindow(parser)
			if parseErr != nil {
				return rawQuotaBucketFacts{}, false, false, parseErr
			}
			if semanticValid {
				window = &value
			} else {
				valid = false
			}
		case "displayName":
			value, semanticValid, parseErr := parseQuotaLabel(parser)
			if parseErr != nil {
				return rawQuotaBucketFacts{}, false, false, parseErr
			}
			if semanticValid {
				bucketLabel = &value
			} else {
				valid = false
			}
		case "remainingFraction":
			value, semanticValid, parseErr := parseRemainingFractionMicros(parser)
			if parseErr != nil {
				return rawQuotaBucketFacts{}, false, false, parseErr
			}
			if semanticValid {
				remainingMicros = value
				remainingPresent = true
			} else {
				valid = false
			}
		case "resetTime":
			value, semanticValid, parseErr := parseQuotaResetTime(parser)
			if parseErr != nil {
				return rawQuotaBucketFacts{}, false, false, parseErr
			}
			if semanticValid {
				resetAt = value
				resetPresent = true
			} else {
				valid = false
			}
		case "disabled":
			value, semanticValid, parseErr := parseQuotaDisabled(parser)
			if parseErr != nil {
				return rawQuotaBucketFacts{}, false, false, parseErr
			}
			if semanticValid {
				disabled = value
				disabledPresent = true
			} else {
				valid = false
			}
		default:
			if !parser.skipValue(1) {
				return rawQuotaBucketFacts{}, false, false, app.ErrQuotaUnavailable
			}
		}
		parser.skipWhitespace()
		if parser.take('}') {
			break
		}
		if !parser.take(',') {
			return rawQuotaBucketFacts{}, false, false, app.ErrQuotaUnavailable
		}
		parser.skipWhitespace()
		if parser.peek('}') {
			return rawQuotaBucketFacts{}, false, false, app.ErrQuotaUnavailable
		}
	}
	if !valid || !bucketIDPresent ||
		(!remainingPresent && !resetPresent && !(disabledPresent && disabled)) {
		return rawQuotaBucketFacts{}, false, false, nil
	}
	state.validBuckets++
	if disabledPresent && disabled {
		state.diagnostics.disabledBucketCount++
		return rawQuotaBucketFacts{}, false, true, nil
	}
	facts := rawQuotaBucketFacts{
		bucketID:    bucketID,
		window:      window,
		bucketLabel: bucketLabel,
	}
	if remainingPresent {
		value := remainingMicros
		facts.remainingMicros = &value
	}
	if resetPresent {
		value := resetAt
		facts.resetAt = &value
	}
	return facts, true, true, nil
}

func parseQuotaBucketID(
	parser *quotaJSONParser,
) (models.QuotaBucketID, bool, error) {
	return parseQuotaStringField(parser, models.ParseQuotaBucketID)
}

func parseQuotaWindow(
	parser *quotaJSONParser,
) (models.QuotaWindow, bool, error) {
	return parseQuotaStringField(parser, models.ParseQuotaWindow)
}

func parseQuotaLabel(
	parser *quotaJSONParser,
) (models.QuotaLabel, bool, error) {
	return parseQuotaStringField(parser, models.ParseQuotaLabel)
}

func parseQuotaStringField[T any](
	parser *quotaJSONParser,
	parse func(string) (T, error),
) (T, bool, error) {
	var empty T
	if !parser.peek('"') {
		if !parser.skipValue(1) {
			return empty, false, app.ErrQuotaUnavailable
		}
		return empty, false, nil
	}
	value, ok := parser.string()
	if !ok {
		return empty, false, app.ErrQuotaUnavailable
	}
	defer clear(value)
	parsed, err := parse(string(value))
	if err != nil {
		return empty, false, nil
	}
	return parsed, true, nil
}

func parseRemainingFractionMicros(
	parser *quotaJSONParser,
) (int64, bool, error) {
	if !parser.countToken() || parser.offset >= len(parser.input) {
		return 0, false, app.ErrQuotaUnavailable
	}
	start := parser.offset
	first := parser.input[start]
	if first != '-' && (first < '0' || first > '9') {
		if !parser.skipValue(1) {
			return 0, false, app.ErrQuotaUnavailable
		}
		return 0, false, nil
	}
	if !parser.number() {
		return 0, false, app.ErrQuotaUnavailable
	}
	value, err := strconv.ParseFloat(string(parser.input[start:parser.offset]), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
		return 0, false, nil //nolint:nilerr // Invalid optional quota fractions are omitted while the document remains usable.
	}
	return int64(math.Round(value * 1_000_000)), true, nil
}

func parseQuotaResetTime(
	parser *quotaJSONParser,
) (accounts.Timestamp, bool, error) {
	if !parser.peek('"') {
		if !parser.skipValue(1) {
			return accounts.Timestamp{}, false, app.ErrQuotaUnavailable
		}
		return accounts.Timestamp{}, false, nil
	}
	value, ok := parser.string()
	if !ok {
		return accounts.Timestamp{}, false, app.ErrQuotaUnavailable
	}
	defer clear(value)
	parsed, err := time.Parse(time.RFC3339Nano, string(value))
	if err != nil {
		return accounts.Timestamp{}, false, nil
	}
	normalized, err := accounts.ParseTimestamp(parsed.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return accounts.Timestamp{}, false, nil
	}
	return normalized, true, nil
}

func parseQuotaDisabled(
	parser *quotaJSONParser,
) (bool, bool, error) {
	if !parser.countToken() {
		return false, false, app.ErrQuotaUnavailable
	}
	if parser.boolean(true) {
		return true, true, nil
	}
	if parser.boolean(false) {
		return false, true, nil
	}
	if !parser.skipValue(1) {
		return false, false, app.ErrQuotaUnavailable
	}
	return false, false, nil
}

func (state *personalQuotaDecodeState) add(facts rawQuotaBucketFacts) error {
	row := app.QuotaBucketRow{
		BucketID:        facts.bucketID,
		Window:          facts.window,
		GroupLabel:      facts.groupLabel,
		GroupOrdinal:    facts.groupOrdinal,
		BucketLabel:     facts.bucketLabel,
		RemainingMicros: facts.remainingMicros,
		ResetAt:         facts.resetAt,
	}
	if row.Validate() != nil {
		return app.ErrQuotaUnavailable
	}
	if facts.groupLabel != nil {
		if facts.groupOrdinal == nil {
			return app.ErrQuotaUnavailable
		}
		label := facts.groupLabel.String()
		if ordinal, present := state.groupOrdinals[label]; present && ordinal != *facts.groupOrdinal {
			return app.ErrQuotaUnavailable
		}
		state.groupOrdinals[label] = *facts.groupOrdinal
	}
	key := facts.bucketID.String()
	if _, duplicate := state.buckets[key]; duplicate {
		return app.ErrQuotaUnavailable
	}
	if len(state.buckets) >= maxPersonalQuotaRows {
		return app.ErrQuotaUnavailable
	}
	state.buckets[key] = facts
	return nil
}

func (state *personalQuotaDecodeState) rows() ([]app.QuotaBucketRow, error) {
	keys := make([]string, 0, len(state.buckets))
	for key := range state.buckets {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	rows := make([]app.QuotaBucketRow, 0, len(keys))
	for _, key := range keys {
		facts := state.buckets[key]
		row := app.QuotaBucketRow{
			BucketID:        facts.bucketID,
			Window:          facts.window,
			GroupLabel:      facts.groupLabel,
			GroupOrdinal:    facts.groupOrdinal,
			BucketLabel:     facts.bucketLabel,
			RemainingMicros: facts.remainingMicros,
			ResetAt:         facts.resetAt,
		}
		if err := row.Validate(); err != nil {
			return nil, app.ErrQuotaUnavailable
		}
		rows = append(rows, row)
	}
	return rows, nil
}
