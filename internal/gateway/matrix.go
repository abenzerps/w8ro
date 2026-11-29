package gateway

import (
	"net/http"

	"github.com/abenzerps/w8ro/internal/app"
)

// endpointRequestMatrix documents the locked transport-level request surface.
type endpointRequestMatrix struct {
	Path       string
	Method     string
	AllowQuery bool
	AllowBody  bool
}

type fieldClass uint8

const (
	fieldMap fieldClass = iota
	fieldIgnore
	fieldReject
	fieldStructure
)

type fieldRule struct {
	class   fieldClass
	ignored app.ExecutionObservationReason
	param   string
}

var modelsRequestMatrix = endpointRequestMatrix{
	Path:   modelsPath,
	Method: http.MethodGet,
}

var chatRequestMatrix = endpointRequestMatrix{
	Path:      chatCompletionsPath,
	Method:    http.MethodPost,
	AllowBody: true,
}

var chatTopLevelRules = map[string]fieldRule{
	"model":                 {class: fieldMap},
	"messages":              {class: fieldMap},
	"stream":                {class: fieldMap},
	"stream_options":        {class: fieldMap},
	"max_tokens":            {class: fieldMap},
	"max_completion_tokens": {class: fieldMap},
	"temperature":           {class: fieldMap},
	"top_p":                 {class: fieldMap},
	"tools":                 {class: fieldMap},
	"tool_choice":           {class: fieldReject, param: "tool_choice"},
	"n":                     {class: fieldReject, param: "n"},
	"logprobs":              {class: fieldReject, param: "logprobs"},
	"top_logprobs":          {class: fieldReject, param: "top_logprobs"},
	"stop":                  {class: fieldReject, param: "stop"},
	"frequency_penalty":     {class: fieldReject, param: "frequency_penalty"},
	"presence_penalty":      {class: fieldReject, param: "presence_penalty"},
	"audio":                 {class: fieldReject, param: "audio"},
	"modalities":            {class: fieldReject, param: "modalities"},
	"functions":             {class: fieldReject, param: "functions"},
	"function_call":         {class: fieldReject, param: "function_call"},
	"response_format":       {class: fieldMap},
	"parallel_tool_calls":   {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredParallelToolCalls},
	"user":                  {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredUser},
	"store":                 {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredStore},
	"seed":                  {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredSeed},
	"metadata":              {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredMetadata},
	"prompt_cache_key":      {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredPromptCacheKey},
	"reasoning":             {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredReasoning},
	"reasoning_effort":      {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredReasoningEffort},
}

var chatRejectParamOrder = [...]string{
	"n",
	"logprobs",
	"top_logprobs",
	"stop",
	"frequency_penalty",
	"presence_penalty",
	"tool_choice",
	"audio",
	"modalities",
	"functions",
	"function_call",
}

func chatRejectParamSlot(param string) (int, bool) {
	for index, candidate := range chatRejectParamOrder {
		if candidate == param {
			return index, true
		}
	}
	return -1, false
}

func chatMessageRules(role string) map[string]fieldRule {
	switch role {
	case "system", "user", "developer":
		return chatTextMessageRules
	case "assistant":
		return chatAssistantMessageRules
	case "tool":
		return chatToolResultMessageRules
	default:
		return nil
	}
}

var chatTextMessageRules = map[string]fieldRule{
	"role":         {class: fieldMap},
	"content":      {class: fieldMap},
	"name":         {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredMessageName},
	"tool_calls":   {class: fieldStructure},
	"tool_call_id": {class: fieldStructure},
}

var chatAssistantMessageRules = map[string]fieldRule{
	"role":              {class: fieldMap},
	"content":           {class: fieldMap},
	"tool_calls":        {class: fieldMap},
	"reasoning_content": {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredReasoningContent},
	"reasoning_details": {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredReasoningDetails},
	"name":              {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredMessageName},
	"tool_call_id":      {class: fieldStructure},
}

var chatToolResultMessageRules = map[string]fieldRule{
	"role":         {class: fieldMap},
	"tool_call_id": {class: fieldMap},
	"content":      {class: fieldMap},
	"name":         {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredToolResultName},
	"tool_calls":   {class: fieldStructure},
}

var chatContentPartRules = map[string]fieldRule{
	"type":          {class: fieldMap},
	"text":          {class: fieldMap},
	"cache_control": {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredCacheControl},
}

var chatToolCallRules = map[string]fieldRule{
	"id":            {class: fieldMap},
	"type":          {class: fieldMap},
	"function":      {class: fieldMap},
	"index":         {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredToolCallIndex},
	"extra_content": {class: fieldIgnore, ignored: app.ExecutionObservationIgnoredToolCallExtra},
}

var chatToolCallFunctionRules = map[string]fieldRule{
	"name":      {class: fieldMap},
	"arguments": {class: fieldMap},
}

var chatToolDeclarationRules = map[string]fieldRule{
	"type":     {class: fieldMap},
	"function": {class: fieldMap},
}

var chatToolFunctionRules = map[string]fieldRule{
	"name":        {class: fieldMap},
	"parameters":  {class: fieldMap},
	"description": {class: fieldMap},
}
