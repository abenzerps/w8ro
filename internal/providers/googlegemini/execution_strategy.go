package googlegemini

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	personalExecutionRequestIDPrefix      = "agent/"
	personalExecutionRequestIDRandomBytes = 16
	personalExecutionRequestIDUUIDLength  = 36
	personalExecutionSessionIDRandomBytes = 8
	maxPersonalContinuationTurn           = (math.MaxInt - 1) / 2

	carriedSystemFrameOpen  = "<instructions>\n"
	carriedSystemFrameClose = "\n</instructions>"

	personalExecutionBodyUserAgent        = "antigravity"
	personalExecutionBodyRequestTypeAgent = "agent"
	personalTrajectorySourceCLI           = "CORTEX_TRAJECTORY_SOURCE_CLI"
)

type googleExecutionRequest struct {
	Contents         []googleExecutionContent `json:"contents"`
	Tools            []googleExecutionTool    `json:"tools,omitempty"`
	GenerationConfig *googleGenerationConfig  `json:"generationConfig,omitempty"`
}

type googleExecutionContent struct {
	Role  string                `json:"role,omitempty"`
	Parts []googleExecutionPart `json:"parts"`
}

type googleExecutionPart struct {
	Text             *string                 `json:"text,omitempty"`
	InlineData       *googleInlineData       `json:"inlineData,omitempty"`
	FileData         *googleFileData         `json:"fileData,omitempty"`
	FunctionCall     *googleFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *googleFunctionResponse `json:"functionResponse,omitempty"`
	ThoughtSignature json.RawMessage         `json:"thoughtSignature,omitempty"`
}

type googleImagePart struct {
	InlineData *googleInlineData `json:"inlineData,omitempty"`
	FileData   *googleFileData   `json:"fileData,omitempty"`
}

type googleInlineData struct {
	MIMEType *googleImageString `json:"mimeType"`
	Data     *googleImageString `json:"data"`
}

type googleFileData struct {
	MIMEType string             `json:"mimeType,omitempty"`
	FileURI  *googleImageString `json:"fileUri"`
}

// Pointers retain the original strings for JSON and keep even diagnostic
// formatting fallbacks from traversing the payload.
type googleImageString string

func (googleImageString) String() string         { return "[redacted image]" }
func (value googleImageString) GoString() string { return value.String() }

type googleFunctionCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
	// ID is the provider-private Google Personal upstream functionCall.id
	// replayed byte-exact from continuation storage. Absent unless
	// the originating record captured one; omitted entirely when absent.
	ID json.RawMessage `json:"id,omitempty"`
}

type googleFunctionResponse struct {
	Name     string                     `json:"name"`
	Response googleFunctionResponseBody `json:"response"`
	Parts    []googleImagePart          `json:"parts,omitempty"`
	// ID mirrors the matching functionCall.id byte-exact.
	ID json.RawMessage `json:"id,omitempty"`
}

type googleFunctionResponseBody struct {
	Output string `json:"output"`
}

type googleExecutionTool struct {
	FunctionDeclarations []googleFunctionDeclaration `json:"functionDeclarations"`
}

type googleFunctionDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parametersJsonSchema"`
}

type googleThinkingLevel uint8

func (level googleThinkingLevel) valid() bool {
	switch level {
	case 1, 2, 3, 100:
		return true
	default:
		return false
	}
}

func (level googleThinkingLevel) MarshalJSON() ([]byte, error) {
	switch level {
	case 1:
		return []byte(`"LOW"`), nil
	case 2:
		return []byte(`"MEDIUM"`), nil
	case 3:
		return []byte(`"HIGH"`), nil
	case 100:
		return []byte(`100`), nil
	default:
		return nil, errExecutionTranslation
	}
}

type googleThinkingConfig struct {
	IncludeThoughts bool                `json:"includeThoughts"`
	ThinkingLevel   googleThinkingLevel `json:"thinkingLevel"`
}

type googleGenerationConfig struct {
	Temperature     *float64              `json:"temperature,omitempty"`
	TopP            *float64              `json:"topP,omitempty"`
	MaxOutputTokens *uint64               `json:"maxOutputTokens,omitempty"`
	ThinkingConfig  *googleThinkingConfig `json:"thinkingConfig,omitempty"`
}

type personalExecutionLabels struct {
	CascadeID              string `json:"cascade_id"`
	LastStepIndex          string `json:"last_step_index"`
	ModelEnum              string `json:"model_enum"`
	RequestID              string `json:"request_id"`
	RootCascadeID          string `json:"root_cascade_id"`
	TrajectoryID           string `json:"trajectory_id"`
	TrajectorySource       string `json:"trajectory_source"`
	UsedClaude             string `json:"used_claude"`
	UsedClaudeConservative string `json:"used_claude_conservative"`
	UsedNonGeminiModel     string `json:"used_non_gemini_model"`
}

type continuationRequestState struct {
	identity    personalContinuationIdentity
	hasIdentity bool
	batches     []*continuationBatchState
}

type resolvedContinuationCall struct {
	binding continuationBinding
	name    string
	// upstreamCallID aliases the same backing array as the historical
	// googleExecutionPart.FunctionCall.ID clone resolveToolCallPart produced
	// for this call. It is deliberately not an independent clone:
	// it has no owner of its own, so it is cleaned wherever that clone is
	// cleaned (translated request cleanup, or the duplicate-publicID discard
	// path in translateExecutionRequest) rather than needing a second,
	// separately-tracked cleanup path.
	upstreamCallID []byte
	batch          *continuationBatchState
}

type toolSchemaRejectionError struct{ failure app.ExecutionFailure }

func (toolSchemaRejectionError) Error() string { return "unsupported_tool_schema" }

type continuationRejectionError struct {
	err   error
	stage executionInternalFailureStage
}

func (e continuationRejectionError) Error() string {
	return e.err.Error()
}

func (e continuationRejectionError) Unwrap() error {
	return e.err
}

func wrapContinuationRejection(err error, stage executionInternalFailureStage) error {
	if err == nil {
		return nil
	}
	return continuationRejectionError{err: err, stage: stage}
}

// executionToolCorrelation is shared by assistant-call and tool-result
// translation. It owns only request-local correlation and session selection.
type executionToolCorrelation struct {
	resolved         map[string]resolvedContinuationCall
	used             map[string]bool
	order            map[string]int
	nextOrder        int
	outstandingCalls int
	state            continuationRequestState
}

// prepareExecutionRequest transfers its private continuation bytes to the caller on success.
func prepareExecutionRequest(
	request app.ExecutionRequest,
	account accounts.Account,
	store *signatureStore,
	observations *executionObservationStore,
) (*googleExecutionRequest, continuationRequestState, error) {
	if request.Validate() != nil || account.Validate() != nil || store == nil {
		return nil, continuationRequestState{}, wrapContinuationRejection(errExecutionTranslation, executionInternalFailureTranslationInputInvalid)
	}
	translated := googleExecutionRequest{}
	prepared := false
	defer func() {
		if !prepared {
			clearGoogleRequestSignatures(&translated)
		}
	}()
	messages := request.Messages()
	turnStart := 0
	for index, message := range messages {
		if message.Role() == app.ExecutionRoleUser {
			turnStart = index
		}
	}
	correlation := executionToolCorrelation{
		resolved: make(map[string]resolvedContinuationCall),
		used:     make(map[string]bool),
		order:    make(map[string]int),
	}
	seenConversation := false
	var systemMessages []string
	for messageIndex := 0; messageIndex < len(messages); messageIndex++ {
		message := messages[messageIndex]
		if correlation.outstandingCalls != 0 && message.Role() != app.ExecutionRoleTool {
			return nil, correlation.state, wrapContinuationRejection(errContinuationUnavailable, executionInternalFailureContinuationUnconsumedResolved)
		}
		translated.Contents = append(translated.Contents, googleExecutionContent{})
		content := &translated.Contents[len(translated.Contents)-1]
		var err error
		switch message.Role() {
		case app.ExecutionRoleSystem:
			var text string
			text, err = collectSystemExecutionMessageText(message, seenConversation)
			if err != nil {
				return nil, correlation.state, err
			}
			if text != "" {
				systemMessages = append(systemMessages, text)
			}
			translated.Contents = translated.Contents[:len(translated.Contents)-1]
			continue
		case app.ExecutionRoleUser:
			content.Role = "user"
			err = appendUserExecutionParts(content, message)
		case app.ExecutionRoleAssistant:
			err = appendAssistantExecutionParts(content, message, request, account, store, observations, &correlation, messageIndex >= turnStart)
		case app.ExecutionRoleTool:
			messageIndex, err = appendToolResultExecutionContents(content, messages, messageIndex, &correlation)
		default:
			err = wrapContinuationRejection(errExecutionTranslation, executionInternalFailureTranslationRole)
		}
		if err != nil {
			return nil, correlation.state, err
		}
		seenConversation = true
	}
	for publicID := range correlation.resolved {
		if !correlation.used[publicID] {
			return nil, correlation.state, wrapContinuationRejection(errContinuationUnavailable, executionInternalFailureContinuationUnconsumedResolved)
		}
	}
	translated.Contents = mergeAdjacentTextContents(translated.Contents)
	if len(translated.Contents) == 0 {
		return nil, correlation.state, wrapContinuationRejection(errExecutionTranslation, executionInternalFailureTranslationEmptyContents)
	}
	translated.Contents = applyCarriedSystemTransport(translated.Contents, strings.Join(systemMessages, "\n\n"))
	if err := applyExecutionToolsAndGeneration(&translated, request, account); err != nil {
		return nil, correlation.state, wrapContinuationRejection(err, executionInternalFailureTranslationToolSchema)
	}
	prepared = true
	return &translated, correlation.state, nil
}

func collectSystemExecutionMessageText(message app.ExecutionMessage, seenConversation bool) (string, error) {
	if seenConversation {
		return "", wrapContinuationRejection(errExecutionTranslation, executionInternalFailureTranslationRole)
	}
	parts := make([]string, 0, len(message.Content()))
	for _, item := range message.Content() {
		text, ok := item.Text()
		if !ok {
			return "", wrapContinuationRejection(errExecutionTranslation, executionInternalFailureTranslationRole)
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n"), nil
}

func appendUserExecutionParts(content *googleExecutionContent, message app.ExecutionMessage) error {
	for _, item := range message.Content() {
		if text, ok := item.Text(); ok {
			content.Parts = append(content.Parts, textGoogleExecutionPart(text))
			continue
		}
		image, ok := item.Image()
		if !ok {
			return wrapContinuationRejection(errExecutionTranslation, executionInternalFailureTranslationRole)
		}
		part := translateExecutionImage(image)
		content.Parts = append(content.Parts, googleExecutionPart{InlineData: part.InlineData, FileData: part.FileData})
	}
	return nil
}

func translateExecutionImage(image app.ExecutionImage) googleImagePart {
	if mimeType, data, ok := image.Inline(); ok {
		mime, encoded := googleImageString(mimeType), googleImageString(data)
		return googleImagePart{InlineData: &googleInlineData{MIMEType: &mime, Data: &encoded}}
	}
	address, _ := image.URL()
	uri := googleImageString(address)
	return googleImagePart{FileData: &googleFileData{MIMEType: remoteImageMIMEType(address), FileURI: &uri}}
}

func remoteImageMIMEType(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}
	switch strings.ToLower(path.Ext(parsed.Path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".heic":
		return "image/heic"
	default:
		return ""
	}
}

func appendAssistantExecutionParts(
	content *googleExecutionContent,
	message app.ExecutionMessage,
	request app.ExecutionRequest,
	account accounts.Account,
	store *signatureStore,
	observations *executionObservationStore,
	correlation *executionToolCorrelation,
	currentTurn bool,
) error {
	content.Role = "model"
	firstCall := true
	upstream := request.Model().Variant().UpstreamExecutionModelID()
	var (
		msgIdentity    personalContinuationIdentity
		hasMsgIdentity bool
		msgBatches     []*continuationBatchState
	)
	for _, item := range message.Content() {
		if text, ok := item.Text(); ok {
			content.Parts = append(content.Parts, textGoogleExecutionPart(text))
			continue
		}
		call, ok := item.ToolCall()
		if !ok {
			return wrapContinuationRejection(errExecutionTranslation, executionInternalFailureTranslationRole)
		}
		if _, duplicate := correlation.resolved[call.ID()]; duplicate {
			return wrapContinuationRejection(errContinuationUnavailable, executionInternalFailureContinuationDuplicatePublicID)
		}
		part, resolution, err := resolveToolCallPart(request, account, store, observations, call)
		if err != nil {
			return err
		}
		// Only the first functionCall in each model content may carry a signature.
		if !firstCall || !currentTurn {
			if !firstCall || bytes.Equal(part.ThoughtSignature, []byte(`"skip_thought_signature_validator"`)) {
				clear(part.ThoughtSignature)
				part.ThoughtSignature = nil
			}
		}
		firstCall = false
		content.Parts = append(content.Parts, part)
		correlation.resolved[call.ID()] = resolution
		correlation.outstandingCalls++
		correlation.order[call.ID()] = correlation.nextOrder
		correlation.nextOrder++
		if currentTurn &&
			resolution.binding.accountID == account.ID &&
			resolution.binding.upstream == upstream &&
			validPersonalContinuationIdentity(resolution.binding.identity) {
			if !hasMsgIdentity {
				msgIdentity = resolution.binding.identity
				hasMsgIdentity = true
			}
			if resolution.batch != nil {
				msgBatches = append(msgBatches, resolution.batch)
			}
		}
	}
	if currentTurn && hasMsgIdentity {
		correlation.state.identity = msgIdentity
		correlation.state.hasIdentity = true
		correlation.state.batches = msgBatches
	}
	return nil
}

func appendToolResultExecutionContents(
	content *googleExecutionContent,
	messages []app.ExecutionMessage,
	messageIndex int,
	correlation *executionToolCorrelation,
) (int, error) {
	content.Role = "user"
	// Consecutive results become one user content, ordered by their calls.
	type orderedPart struct {
		order int
		part  googleExecutionPart
	}
	var results []orderedPart
	for {
		for _, item := range messages[messageIndex].Content() {
			result, ok := item.ToolResult()
			if !ok {
				return messageIndex, wrapContinuationRejection(errExecutionTranslation, executionInternalFailureTranslationToolContent)
			}
			resolution, exists := correlation.resolved[result.CallID()]
			if !exists {
				return messageIndex, wrapContinuationRejection(errContinuationUnavailable, executionInternalFailureContinuationResultUnresolved)
			}
			if resolution.name != result.Name().String() {
				return messageIndex, wrapContinuationRejection(errContinuationUnavailable, executionInternalFailureContinuationNameMismatch)
			}
			if correlation.used[result.CallID()] {
				return messageIndex, wrapContinuationRejection(errContinuationUnavailable, executionInternalFailureContinuationResultDuplicate)
			}
			correlation.used[result.CallID()] = true
			correlation.outstandingCalls--
			response := &googleFunctionResponse{
				Name:     result.Name().String(),
				Response: googleFunctionResponseBody{Output: result.Content()},
				ID:       json.RawMessage(bytes.Clone(resolution.upstreamCallID)),
			}
			if parts := result.Parts(); len(parts) > 0 {
				response.Response.Output = app.JoinToolResultText(parts)
				for _, part := range parts {
					if image, ok := part.Image(); ok {
						response.Parts = append(response.Parts, translateExecutionImage(image))
					}
				}
			}
			part := googleExecutionPart{FunctionResponse: response}
			results = append(results, orderedPart{order: correlation.order[result.CallID()], part: part})
			// Register ownership before any subsequent validation can return.
			content.Parts = append(content.Parts, part)
		}
		if messageIndex+1 >= len(messages) || messages[messageIndex+1].Role() != app.ExecutionRoleTool {
			break
		}
		messageIndex++
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].order < results[j].order })
	for index := range results {
		content.Parts[index] = results[index].part
	}
	return messageIndex, nil
}

func applyCarriedSystemTransport(contents []googleExecutionContent, carriedSystem string) []googleExecutionContent {
	if carriedSystem == "" {
		return contents
	}
	text := carriedSystemFrameOpen + carriedSystem + carriedSystemFrameClose
	if len(contents) > 0 && contents[0].Role == "user" && textOnlyGoogleParts(contents[0].Parts) {
		parts := make([]googleExecutionPart, 0, 1+len(contents[0].Parts))
		parts = append(parts, textGoogleExecutionPart(text+"\n\n"))
		parts = append(parts, contents[0].Parts...)
		out := append([]googleExecutionContent(nil), contents...)
		out[0].Parts = parts
		return out
	}
	out := make([]googleExecutionContent, 0, 1+len(contents))
	out = append(out, googleExecutionContent{Role: "user", Parts: []googleExecutionPart{textGoogleExecutionPart(text)}})
	return append(out, contents...)
}

func resolveToolCallPart(
	request app.ExecutionRequest,
	account accounts.Account,
	store *signatureStore,
	observations *executionObservationStore,
	call app.ToolCall,
) (googleExecutionPart, resolvedContinuationCall, error) {
	snapshot, found := store.lookup(call.ID())
	defer snapshot.dispose()
	arguments := call.Arguments().JSON()
	defer clear(arguments)
	digest, digestOK := call.Arguments().CanonicalDigest()
	defer clear(digest[:])
	sourceMatches := found && snapshot.binding.accountID == account.ID && snapshot.binding.upstream == request.Model().Variant().UpstreamExecutionModelID()
	part := googleExecutionPart{FunctionCall: &googleFunctionCall{Name: call.Name().String(), Args: json.RawMessage(bytes.Clone(arguments))}}
	family := request.Model().Variant().FamilyID().String()
	if sourceMatches && digestOK && snapshot.arguments == digest && len(snapshot.signature) > 0 {
		part.ThoughtSignature = bytes.Clone(snapshot.signature)
	} else if family == "gemini" {
		part.ThoughtSignature = json.RawMessage(`"skip_thought_signature_validator"`)
		observations.recordContinuation(executionContinuationFallbackSignature)
	} else if family == "claude" {
		observations.recordContinuation(executionContinuationUnsigned)
	}
	if sourceMatches && len(snapshot.upstreamCallID) > 0 {
		part.FunctionCall.ID = bytes.Clone(snapshot.upstreamCallID)
	} else {
		sum := sha256.Sum256([]byte(call.ID()))
		part.FunctionCall.ID = json.RawMessage(`"` + hex.EncodeToString(sum[:]) + `"`)
		observations.recordContinuation(executionContinuationSyntheticUpstreamID)
	}
	return part, resolvedContinuationCall{
		binding:        snapshot.binding,
		name:           call.Name().String(),
		upstreamCallID: part.FunctionCall.ID,
		batch:          snapshot.batch,
	}, nil
}

func textGoogleExecutionPart(value string) googleExecutionPart {
	return googleExecutionPart{Text: &value}
}

// mergeAdjacentTextContents keeps a normalized request with dropped empty
// messages on a wire shape that does not repeat the same text-only role.
// Tool-call, tool-result and signed parts are never merged.
func mergeAdjacentTextContents(contents []googleExecutionContent) []googleExecutionContent {
	if len(contents) < 2 {
		return contents
	}
	merged := make([]googleExecutionContent, 0, len(contents))
	for _, content := range contents {
		if len(merged) > 0 {
			last := &merged[len(merged)-1]
			if last.Role == content.Role &&
				textOnlyGoogleParts(last.Parts) &&
				textOnlyGoogleParts(content.Parts) {
				last.Parts = append(last.Parts, content.Parts...)
				continue
			}
		}
		merged = append(merged, content)
	}
	return merged
}

func textOnlyGoogleParts(parts []googleExecutionPart) bool {
	for _, part := range parts {
		if part.Text == nil || part.InlineData != nil || part.FileData != nil || part.FunctionCall != nil ||
			part.FunctionResponse != nil || part.ThoughtSignature != nil {
			return false
		}
	}
	return true
}

// applyExecutionToolsAndGeneration is Personal-only: the provider has a single
// account kind, so a non-Personal account is refused before any projection.
func applyExecutionToolsAndGeneration(
	translated *googleExecutionRequest,
	request app.ExecutionRequest,
	account accounts.Account,
) error {
	if account.Kind.String() != personalKind {
		return errExecutionTranslation
	}
	tools, err := projectGoogleExecutionTools(request.Tools())
	if err != nil {
		return err
	}
	translated.Tools = tools

	parameters := request.Generation()
	translated.GenerationConfig = &googleGenerationConfig{}
	if value, present := parameters.Temperature(); present {
		translated.GenerationConfig.Temperature = &value
	}
	if value, present := parameters.TopP(); present {
		translated.GenerationConfig.TopP = &value
	}
	if value, present := parameters.MaxOutputTokens(); present {
		bounded := boundGoogleOutputTokenLimit(value, request.Model().Variant())
		translated.GenerationConfig.MaxOutputTokens = &bounded
	}
	return nil
}

// Prepare every declaration before execution can issue any upstream request.
func projectGoogleExecutionTools(tools []app.ToolDeclaration) ([]googleExecutionTool, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	if len(tools) > app.MaxRequestTools {
		return nil, toolSchemaRejectionError{app.NewToolSchemaExecutionFailure(app.MaxRequestTools, app.ToolName{}, app.ToolSchemaProjectionError())}
	}
	declarations := make([]googleFunctionDeclaration, 0, len(tools))
	totalSchemaBytes := 0
	for index, tool := range tools {
		projected, err := projectGoogleToolSchema(tool.Schema().JSON())
		if err != nil {
			return nil, toolSchemaRejectionError{app.NewToolSchemaExecutionFailure(index, tool.Name(), err)}
		}
		totalSchemaBytes += len(projected)
		if totalSchemaBytes > app.MaxRequestToolSchemaOutputBytes {
			return nil, toolSchemaRejectionError{app.NewToolSchemaExecutionFailure(index, tool.Name(), app.ToolSchemaProjectionError())}
		}
		declarations = append(declarations, googleFunctionDeclaration{
			Name:        tool.Name().String(),
			Description: tool.Description(),
			Parameters:  projected,
		})
	}
	return []googleExecutionTool{{FunctionDeclarations: declarations}}, nil
}

func applyPersonalThinkingConfig(
	translated *googleExecutionRequest,
	meta personalModelMeta,
	metaFound bool,
) {
	if translated == nil || !metaFound || !meta.supportsThinking || !meta.hasThinkingLevel {
		return
	}
	level := googleThinkingLevel(meta.thinkingLevel)
	if !level.valid() {
		return
	}
	if translated.GenerationConfig == nil {
		translated.GenerationConfig = &googleGenerationConfig{}
	}
	translated.GenerationConfig.ThinkingConfig = &googleThinkingConfig{
		IncludeThoughts: true,
		ThinkingLevel:   level,
	}
}

func buildPersonalExecutionLabels(
	identity personalContinuationIdentity,
	meta personalModelMeta,
) *personalExecutionLabels {
	if meta.modelEnum == "" {
		return nil
	}
	usedClaude := strconv.FormatBool(meta.family == "claude")
	usedNonGemini := strconv.FormatBool(meta.family != "gemini")
	return &personalExecutionLabels{
		CascadeID:              identity.cascadeID,
		LastStepIndex:          strconv.Itoa(2 * identity.turn),
		ModelEnum:              meta.modelEnum,
		RequestID:              identity.trajectoryID + "-" + strconv.Itoa(identity.turn),
		RootCascadeID:          identity.cascadeID,
		TrajectoryID:           identity.trajectoryID,
		TrajectorySource:       personalTrajectorySourceCLI,
		UsedClaude:             usedClaude,
		UsedClaudeConservative: usedClaude,
		UsedNonGeminiModel:     usedNonGemini,
	}
}

func boundGoogleOutputTokenLimit(requested uint64, variant models.ServingVariant) uint64 {
	if limit, present := variant.OutputTokenLimit().Value(); present {
		return min(requested, limit)
	}
	return requested
}

// clearGoogleRequestSignatures wipes continuation bytes owned by the projection.
func clearGoogleRequestSignatures(request *googleExecutionRequest) {
	if request == nil {
		return
	}
	for contentIndex := range request.Contents {
		for partIndex := range request.Contents[contentIndex].Parts {
			clearGoogleRequestPart(&request.Contents[contentIndex].Parts[partIndex])
		}
	}
}

// clearGoogleRequestPart wipes the provider-private wire bytes a single part
// may own: thought signature, functionCall.id, and
// functionResponse.id. It is the one cleanup path shared by
// clearGoogleRequestSignatures' per-part loop (every part actually attached
// to a translated request) and translateExecutionRequest's duplicate-
// publicID discard branch (the one part built but never attached), so both
// call sites wipe exactly the same fields the same way.
func clearGoogleRequestPart(part *googleExecutionPart) {
	if part == nil {
		return
	}
	clear(part.ThoughtSignature)
	if part.FunctionCall != nil {
		clear(part.FunctionCall.Args)
		clear(part.FunctionCall.ID)
	}
	if part.FunctionResponse != nil {
		clear(part.FunctionResponse.ID)
	}
}

type personalExecutionIdentity struct {
	requestID string
	sessionID string
	labels    *personalExecutionLabels
}

func (identity personalExecutionIdentity) valid() bool {
	return validPersonalExecutionRequestID(identity.requestID) &&
		validPersonalExecutionSessionID(identity.sessionID)
}

type personalExecutionRequest struct {
	*googleExecutionRequest
	SessionID string                   `json:"sessionId"`
	Labels    *personalExecutionLabels `json:"labels,omitempty"`
}

func personalExecutionEnvelope(
	request app.ExecutionRequest,
	project []byte,
	accountProject string,
	identity personalExecutionIdentity,
	translated *googleExecutionRequest,
) ([]byte, error) {
	projectValue := string(bytes.Clone(project))
	if !validGoogleCloudProjectID(projectValue) ||
		accountProject != "" && !validGoogleCloudProjectID(accountProject) ||
		!identity.valid() || translated == nil {
		return nil, errExecutionTranslation
	}
	envelope := struct {
		RequestID      string                   `json:"requestId"`
		UserAgent      string                   `json:"userAgent"`
		RequestType    string                   `json:"requestType"`
		Model          string                   `json:"model"`
		Project        string                   `json:"project"`
		AccountProject *string                  `json:"accountProject,omitempty"`
		Request        personalExecutionRequest `json:"request"`
	}{
		RequestID:   identity.requestID,
		UserAgent:   personalExecutionBodyUserAgent,
		RequestType: personalExecutionBodyRequestTypeAgent,
		Model:       request.Model().Variant().UpstreamExecutionModelID().String(),
		Project:     projectValue,
		Request: personalExecutionRequest{
			googleExecutionRequest: translated,
			SessionID:              identity.sessionID,
			Labels:                 identity.labels,
		},
	}
	accountProjectForEstimate := ""
	if accountProject != "" && accountProject != projectValue {
		envelope.AccountProject = &accountProject
		accountProjectForEstimate = accountProject
	}
	var buf bytes.Buffer
	buf.Grow(estimateEnvelopeJSONSize(
		identity.requestID,
		envelope.Model,
		projectValue,
		accountProjectForEstimate,
		identity.sessionID,
		identity.labels,
		translated,
	))
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(true)
	if err := encoder.Encode(envelope); err != nil {
		clear(buf.Bytes())
		return nil, wrapContinuationRejection(errExecutionTranslation, executionInternalFailureTranslationMarshal)
	}
	value := buf.Bytes()
	if len(value) > 0 && value[len(value)-1] == '\n' {
		value[len(value)-1] = 0
		value = value[:len(value)-1]
	}
	return value, nil
}

func estimateEnvelopeJSONSize(
	requestID, model, project, accountProject, sessionID string,
	labels *personalExecutionLabels,
	translated *googleExecutionRequest,
) int {
	size := 256 + len(requestID) + len(model) + len(project) + len(accountProject) + len(sessionID)
	size += estimateLabelsJSONSize(labels)
	if translated == nil {
		return size
	}
	for _, content := range translated.Contents {
		size += 28 + len(content.Role)
		for _, part := range content.Parts {
			size += 8
			if len(part.ThoughtSignature) > 0 {
				size += 20 + estimateJSONRawBytes(part.ThoughtSignature)
			}
			if part.Text != nil {
				size += 12 + estimateJSONStringBytes(*part.Text)
			}
			if part.InlineData != nil {
				size += estimateInlineDataSize(part.InlineData)
			}
			if part.FileData != nil {
				size += estimateFileDataSize(part.FileData)
			}
			if part.FunctionCall != nil {
				size += 48 + estimateJSONStringBytes(part.FunctionCall.Name) +
					estimateJSONRawBytes(part.FunctionCall.Args) +
					estimateJSONRawBytes(part.FunctionCall.ID)
			}
			if part.FunctionResponse != nil {
				size += 80 + estimateJSONStringBytes(part.FunctionResponse.Name) +
					estimateJSONStringBytes(part.FunctionResponse.Response.Output) +
					estimateJSONRawBytes(part.FunctionResponse.ID)
				for _, imagePart := range part.FunctionResponse.Parts {
					if imagePart.InlineData != nil {
						size += estimateInlineDataSize(imagePart.InlineData)
					}
					if imagePart.FileData != nil {
						size += estimateFileDataSize(imagePart.FileData)
					}
				}
			}
		}
	}
	for _, tool := range translated.Tools {
		size += 32
		for _, decl := range tool.FunctionDeclarations {
			size += 60 + estimateJSONStringBytes(decl.Name) +
				estimateJSONStringBytes(decl.Description) +
				estimateJSONRawBytes(decl.Parameters)
		}
	}
	if translated.GenerationConfig != nil {
		size += 96 + estimateThinkingConfigSize(translated.GenerationConfig.ThinkingConfig)
	}
	return size
}

func estimateLabelsJSONSize(labels *personalExecutionLabels) int {
	if labels == nil {
		return 0
	}
	return 240 +
		estimateJSONStringBytes(labels.CascadeID) +
		estimateJSONStringBytes(labels.LastStepIndex) +
		estimateJSONStringBytes(labels.ModelEnum) +
		estimateJSONStringBytes(labels.RequestID) +
		estimateJSONStringBytes(labels.RootCascadeID) +
		estimateJSONStringBytes(labels.TrajectoryID) +
		estimateJSONStringBytes(labels.TrajectorySource) +
		estimateJSONStringBytes(labels.UsedClaude) +
		estimateJSONStringBytes(labels.UsedClaudeConservative) +
		estimateJSONStringBytes(labels.UsedNonGeminiModel)
}

func estimateThinkingConfigSize(cfg *googleThinkingConfig) int {
	if cfg == nil {
		return 0
	}
	return 72
}

func estimateJSONRawBytes(raw []byte) int {
	extra := 0
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '<', '>', '&':
			extra += 5
		case 0xe2:
			if i+2 < len(raw) && raw[i+1] == 0x80 && (raw[i+2] == 0xa8 || raw[i+2] == 0xa9) {
				extra += 3
				i += 2
			}
		}
	}
	return len(raw) + extra
}

func estimateJSONStringBytes(s string) int {
	extra := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c < 0x80 {
			switch c {
			case '"', '\\':
				extra++
			case '<', '>', '&':
				extra += 5
			}
			continue
		}
		if c < 0x20 {
			switch c {
			case '\b', '\f', '\n', '\r', '\t':
				extra++
			default:
				extra += 5
			}
			continue
		}
		if c == 0xe2 && i+2 < len(s) && s[i+1] == 0x80 && (s[i+2] == 0xa8 || s[i+2] == 0xa9) {
			extra += 3
			i += 2
		}
	}
	return len(s) + extra
}

func estimateInlineDataSize(inline *googleInlineData) int {
	size := 48
	if inline.MIMEType != nil {
		size += estimateJSONStringBytes(string(*inline.MIMEType))
	}
	if inline.Data != nil {
		size += len(*inline.Data)
	}
	return size
}

func estimateFileDataSize(file *googleFileData) int {
	size := 48 + estimateJSONStringBytes(file.MIMEType)
	if file.FileURI != nil {
		size += estimateJSONStringBytes(string(*file.FileURI))
	}
	return size
}

func validPersonalExecutionRequestID(value string) bool {
	if !strings.HasPrefix(value, personalExecutionRequestIDPrefix) {
		return false
	}
	rest := value[len(personalExecutionRequestIDPrefix):]
	if !strings.ContainsRune(rest, '/') {
		return validPersonalExecutionUUID(rest)
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 4 {
		return false
	}
	if !validPersonalExecutionUUID(parts[0]) || !validPersonalExecutionUUID(parts[2]) {
		return false
	}
	unixMS, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || unixMS <= 0 || strconv.FormatInt(unixMS, 10) != parts[1] {
		return false
	}
	step, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || step <= 0 || step%2 != 1 || strconv.FormatInt(step, 10) != parts[3] {
		return false
	}
	return true
}

func validPersonalExecutionUUID(uuid string) bool {
	if len(uuid) != personalExecutionRequestIDUUIDLength ||
		uuid[8] != '-' ||
		uuid[13] != '-' ||
		uuid[18] != '-' ||
		uuid[23] != '-' ||
		uuid[14] != '4' {
		return false
	}
	switch uuid[19] {
	case '8', '9', 'a', 'b':
	default:
		return false
	}
	for index, character := range []byte(uuid) {
		switch index {
		case 8, 13, 18, 23:
			continue
		}
		if character < '0' || character > '9' {
			if character < 'a' || character > 'f' {
				return false
			}
		}
	}
	return true
}

func validPersonalExecutionSessionID(value string) bool {
	if value == "" {
		return false
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return false
	}
	return strconv.FormatInt(parsed, 10) == value
}

func validPersonalContinuationIdentity(identity personalContinuationIdentity) bool {
	return validPersonalExecutionSessionID(identity.sessionID) &&
		validPersonalExecutionUUID(identity.cascadeID) &&
		validPersonalExecutionUUID(identity.trajectoryID) &&
		identity.turn >= 0 && identity.turn <= maxPersonalContinuationTurn
}
