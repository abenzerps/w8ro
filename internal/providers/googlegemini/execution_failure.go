package googlegemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/app"
)

type googleExecutionError struct {
	Code                 int
	codePresent          bool
	Status, Message      string
	reason               string
	retryDelay           time.Duration
	hasRetryDelay        bool
	resetTimestamp       string
	resetDelay           string
	detailsAbsentOrEmpty bool
}

func decodeGoogleExecutionError(value []byte) (googleExecutionError, bool) {
	if len(value) > maxExecutionErrorBytes || !utf8.Valid(value) || !uniqueExecutionJSON(value) {
		return googleExecutionError{}, false
	}
	var envelope struct {
		Error *struct {
			Code    json.RawMessage `json:"code"`
			Status  string          `json:"status"`
			Message string          `json:"message"`
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(value, &envelope) != nil || envelope.Error == nil {
		return googleExecutionError{}, false
	}
	e := envelope.Error
	code := 0
	if len(e.Code) != 0 && json.Unmarshal(e.Code, &code) != nil {
		return googleExecutionError{}, false
	}
	if !safeDecodedProviderString(e.Status) || !safeDecodedProviderString(e.Message) {
		return googleExecutionError{}, false
	}
	fields := googleExecutionError{Code: code, codePresent: len(e.Code) != 0, Status: e.Status, Message: e.Message}
	base := fields
	if len(e.Details) == 0 {
		fields.detailsAbsentOrEmpty = true
		return fields, true
	}
	var details []json.RawMessage
	if json.Unmarshal(e.Details, &details) != nil || len(details) > 16 {
		return fields, true
	}
	if len(details) == 0 {
		fields.detailsAbsentOrEmpty = details != nil
		return fields, true
	}
	var reasonSeen, delaySeen bool
	for _, raw := range details {
		var detail struct {
			Type     json.RawMessage `json:"@type"`
			Reason   string          `json:"reason"`
			Delay    json.RawMessage `json:"retryDelay"`
			Metadata json.RawMessage `json:"metadata"`
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(raw, &detail) != nil {
			return base, true
		}
		detailType := ""
		if len(detail.Type) != 0 && json.Unmarshal(detail.Type, &detailType) != nil {
			return base, true
		}
		switch detailType {
		case "type.googleapis.com/google.rpc.ErrorInfo", "":
			if detailType == "" && (len(detail.Type) != 0 || detail.Reason != "UNSUPPORTED_CLIENT") {
				continue
			}
			if reasonSeen || len(detail.Reason) == 0 || len(detail.Reason) > 128 {
				return base, true
			}
			for _, c := range detail.Reason {
				if c != '_' && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
					return base, true
				}
			}
			reasonSeen = true
			fields.reason = detail.Reason
			var metadata map[string]json.RawMessage
			if json.Unmarshal(detail.Metadata, &metadata) == nil {
				_ = json.Unmarshal(metadata["quotaResetTimeStamp"], &fields.resetTimestamp)
				_ = json.Unmarshal(metadata["quotaResetDelay"], &fields.resetDelay)
			}
		case "type.googleapis.com/google.rpc.RetryInfo":
			if delaySeen {
				return base, true
			}
			delaySeen = true
			var value string
			if json.Unmarshal(detail.Delay, &value) == nil {
				fields.retryDelay, fields.hasRetryDelay = parseGoogleRetryDelay(value)
			}
		}
	}
	return fields, true
}

func parseGoogleRetryDelay(value string) (time.Duration, bool) {
	if len(value) < 2 || len(value) > 32 || value[len(value)-1] != 's' {
		return 0, false
	}
	number := value[:len(value)-1]
	parts := strings.Split(number, ".")
	if len(parts) > 2 || len(parts[0]) == 0 || (len(parts) > 1 && (len(parts[1]) == 0 || len(parts[1]) > 9)) {
		return 0, false
	}
	for _, part := range parts {
		for _, c := range part {
			if c < '0' || c > '9' {
				return 0, false
			}
		}
	}
	delay, err := time.ParseDuration(value)
	return delay, err == nil && delay >= 0 && delay <= maxExecutionResetHorizon
}

// Quota metadata uses Go duration syntax; RetryInfo keeps its strict protobuf
// seconds grammar. Both are bounded before becoming a reset policy input.
func parseGoogleQuotaResetDelay(value string) (time.Duration, bool) {
	if len(value) == 0 || len(value) > 32 || value[0] == '-' {
		return 0, false
	}
	delay, err := time.ParseDuration(value)
	return delay, err == nil && delay >= 0 && delay <= maxExecutionResetHorizon
}

const maxExecutionResetHorizon = 32 * 24 * time.Hour

func validExecutionReset(reset, now time.Time) bool {
	return !now.IsZero() && reset.After(now) && !reset.After(now.Add(maxExecutionResetHorizon))
}

// Reset sources are independent: invalid time data never invalidates a reason.
func (fields googleExecutionError) reset(now time.Time, retryAfter string) *time.Time {
	if len(fields.resetTimestamp) <= 64 {
		if parsed, err := time.Parse(time.RFC3339Nano, fields.resetTimestamp); err == nil && validExecutionReset(parsed, now) {
			value := parsed.UTC()
			return &value
		}
	}
	if fields.hasRetryDelay {
		parsed := now.Add(fields.retryDelay)
		if validExecutionReset(parsed, now) {
			return &parsed
		}
	}
	if delay, ok := parseGoogleQuotaResetDelay(fields.resetDelay); ok {
		parsed := now.Add(delay)
		if validExecutionReset(parsed, now) {
			return &parsed
		}
	}
	if parsed, ok := parseExecutionRetryAfter(retryAfter, now); ok {
		return &parsed
	}
	return nil
}

func (executor *Executor) recoverableFailure(class app.ExecutionRecoveryClass, delay *time.Duration) app.ExecutionFailure {
	now := time.Time{}
	if delay != nil && executor.clock != nil {
		now = executor.clock().UTC()
	}
	failure, err := app.NewRecoverableExecutionFailure(class, delay, now)
	if err != nil {
		return newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	}
	return failure
}

func isExecutionUnauthorized(httpStatus int, fields googleExecutionError) bool {
	return (httpStatus == 401 || fields.Code == 401) && (fields.Status == "" || fields.Status == "UNAUTHENTICATED")
}

func (executor *Executor) classifyModelExecutionFailure(httpStatus int, header http.Header, fields googleExecutionError, started bool, request app.ExecutionRequest) app.ExecutionFailure {
	if !started && (httpStatus == http.StatusBadRequest || fields.Code == http.StatusBadRequest) &&
		fields.Status == "INVALID_ARGUMENT" && fields.reason == "INVALID_MEDIA" && request.RequiresImageInput() {
		if code := imageRejectionCode(fields.Message, request); code != "" {
			return invalidRequestPublicCodeFailure(code)
		}
	}
	refusalEligible := !started && fields.detailsAbsentOrEmpty &&
		(httpStatus == http.StatusTooManyRequests || fields.Code == http.StatusTooManyRequests || fields.Status == "RESOURCE_EXHAUSTED") &&
		!hasExecutionRetryAfter(header)
	return executor.classifyFailure(httpStatus, exactRetryAfter(header), fields, refusalEligible)
}

func imageRejectionCode(message string, request app.ExecutionRequest) string {
	lower := strings.ToLower(message)
	var image, imageType, format, unsupported, address, base64 bool
	for word := range strings.FieldsFuncSeq(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '_'
	}) {
		switch word {
		case "image", "images":
			image = true
		case "type", "types":
			imageType = true
		case "format", "formats":
			format = true
		case "unsupported":
			unsupported = true
		case "url", "urls":
			address = true
		case "base64":
			base64 = true
		}
	}
	if image && imageType && address &&
		(unsupported || strings.Contains(lower, "not support")) && request.HasImageURL() {
		return publicCodeImageURLUnsupported
	}
	if base64 && image && (imageType || format) {
		return publicCodeInvalidImage
	}
	return ""
}

func hasExecutionRetryAfter(header http.Header) bool {
	for _, value := range header.Values("Retry-After") {
		if value != "" {
			return true
		}
	}
	return false
}

func (executor *Executor) classifyProviderFailure(httpStatus int, retryAfter string, fields googleExecutionError) app.ExecutionFailure {
	return executor.classifyFailure(httpStatus, retryAfter, fields, false)
}

func (executor *Executor) classifyFailure(httpStatus int, retryAfter string, fields googleExecutionError, refusalEligible bool) app.ExecutionFailure {
	status, code, message := fields.Status, fields.Code, strings.ToLower(fields.Message)
	if fields.reason == "UNSUPPORTED_CLIENT" {
		return executor.compatibilityFailure()
	}
	if (httpStatus == 404 || httpStatus == 200 || httpStatus == 0) && status == "NOT_FOUND" &&
		(code == 404 || !fields.codePresent && code == 0) {
		return newExecutionFailure(app.ExecutionFailureModelNotEntitled)
	}
	if isExecutionUnauthorized(httpStatus, fields) {
		executor.observations.recordFailureClass("auth")
		return executor.recoverableFailure(app.ExecutionRecoveryAuthRefresh, nil)
	}
	if isExecutionCapacityFailure(httpStatus, fields) {
		executor.observations.recordFailureClass("capacity")
		var delay *time.Duration
		// Capacity recovery retains its existing 24-hour delay contract.
		if fields.hasRetryDelay && fields.retryDelay <= 24*time.Hour {
			delay = &fields.retryDelay
		}
		return executor.recoverableFailure(app.ExecutionRecoveryCapacity, delay)
	}
	if isExecutionValidationRequired(httpStatus, fields) {
		return newExecutionFailure(app.ExecutionFailureAccountRestricted)
	}
	if isExecutionQuotaFailure(httpStatus, fields, message) {
		if refusalEligible {
			return newExecutionFailure(app.ExecutionFailureUpstreamRefused)
		}
		executor.observations.recordFailureClass("quota")
		reset := fields.reset(executor.clock().Round(0).UTC(), retryAfter)
		failure, err := app.NewRateLimitedExecutionFailure(reset)
		if err == nil {
			return failure
		}
		return newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
	}
	if httpStatus == 401 || httpStatus == 403 || code == 401 || code == 403 || status == "PERMISSION_DENIED" {
		executor.observations.recordFailureClass("permission")
		return newExecutionFailure(app.ExecutionFailurePermissionDenied)
	}
	if transientHTTPStatus(httpStatus) || transientHTTPStatus(code) {
		executor.observations.recordFailureClass("transient")
		return executor.recoverableFailure(app.ExecutionRecoveryTransient, nil)
	}
	if (httpStatus == 400 || code == 400) && status == "INVALID_ARGUMENT" && containsContextLengthPhrase(message) {
		return invalidRequestPublicCodeFailure(publicCodeContextLengthExceeded)
	}
	if httpStatus >= 400 && httpStatus < 500 || code >= 400 && code < 500 {
		return newExecutionFailure(app.ExecutionFailureInvalidRequest)
	}
	return newExecutionFailure(app.ExecutionFailureAmbiguousTransport)
}

func isExecutionCapacityFailure(httpStatus int, fields googleExecutionError) bool {
	capacity := fields.reason == "MODEL_CAPACITY_EXHAUSTED" || fields.reason == "CAPACITY_EXHAUSTED" || fields.reason == "MODEL_OVERLOADED"
	return capacity && (httpStatus == 429 || httpStatus == 503 || fields.Code == 429 || fields.Code == 503) &&
		(fields.Status == "RESOURCE_EXHAUSTED" || fields.Status == "UNAVAILABLE")
}

func isExecutionValidationRequired(httpStatus int, fields googleExecutionError) bool {
	if fields.reason != "VALIDATION_REQUIRED" {
		return false
	}
	if fields.Status != "" && fields.Status != "PERMISSION_DENIED" {
		return false
	}
	if fields.codePresent && fields.Code != http.StatusForbidden {
		return false
	}
	return httpStatus == http.StatusForbidden ||
		((httpStatus == http.StatusOK || httpStatus == 0) &&
			(fields.Code == http.StatusForbidden || (!fields.codePresent && fields.Status == "PERMISSION_DENIED")))
}

func isExecutionQuotaFailure(httpStatus int, fields googleExecutionError, message string) bool {
	quota := fields.reason == "QUOTA_EXCEEDED" || fields.reason == "QUOTA_EXHAUSTED" || fields.reason == "RATE_LIMIT_EXCEEDED"
	return httpStatus == 429 || fields.Code == 429 || fields.Status == "RESOURCE_EXHAUSTED" ||
		quota && (httpStatus == 400 || httpStatus == 403 || fields.Code == 400 || fields.Code == 403) ||
		(httpStatus == 400 || httpStatus == 403) && containsRateLimitPhrase(message)
}

func (fields googleExecutionError) compatibilityUpdateRequired() bool {
	return fields.reason == "UNSUPPORTED_CLIENT" || strings.Contains(strings.ToLower(fields.Message), "no longer supported")
}

func (executor *Executor) compatibilityFailure() app.ExecutionFailure {
	if executor.transport != nil && executor.transport.compatibilityRejected != nil {
		executor.transport.compatibilityRejected()
	}
	return newExecutionFailure(app.ExecutionFailureCompatibilityUpdateRequired)
}

func transientConnectionFailure(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var op *net.OpError
	return errors.As(err, &op) && !op.Timeout()
}

func isLifecycleReauth(err error) bool {
	if err == nil {
		return false
	}
	var classified app.ProviderLifecycleError
	return errors.As(err, &classified) && classified.Classification() == app.ProviderLifecycleReauthRequired
}

func transientHTTPStatus(status int) bool {
	return status == 500 || status == 502 || status == 503 || status == 504
}
