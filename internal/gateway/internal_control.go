package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

const (
	internalActiveAccountPath         = "/internal/v1/active-account"
	internalExecutionObservationsPath = "/internal/v1/execution-observations"
	internalPlatformModelSyncPrefix   = "/internal/v1/platform-model-sync/"
	maxInternalControlBytes           = 4 * 1024
	authorizationPrefix               = "Bearer "
	minGatewayKeyBytes                = 16
	maxGatewayKeyBytes                = 64
	maxGatewayKeySlots                = 64
	normalizedGatewayKeyBytes         = 1 + maxGatewayKeyBytes

	codeGatewayUnauthorized = "gateway_unauthorized"
	codeGatewayInvalid      = "gateway_invalid_request"
	codeRuntimeUnavailable  = "runtime_unavailable"
	codeActivationRejected  = "activation_rejected"
)

type gatewayAuthorizationResult struct {
	authorized  bool
	comparisons int
}

// ActiveAccountAccessor resolves request-scoped, validated application facts.
// Implementations are read-only and must not perform upstream mutation.
type ActiveAccountAccessor interface {
	ResolveActiveAccount(
		context.Context,
		accounts.AccountID,
	) (accounts.Account, bool, error)
}

// AccountActivator is the exact runtime mutation consumed by this adapter.
// *router.Router satisfies this interface without a concrete gateway import.
type AccountActivator interface {
	ApplyActivation(accounts.Account) error
}

type activeAccountRequest struct {
	accountID accounts.AccountID
}

type gatewayResponse struct {
	Status string `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

func nilDependency(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func (s *Server) protectGatewayRoute(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveRecovered(w, r, false, func(tracked http.ResponseWriter) {
			next.ServeHTTP(tracked, r)
		})
	})
}

func (s *Server) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveRecovered(w, r, false, func(tracked http.ResponseWriter) {
			if !s.authorizedForPurpose(r, GatewayPurposeInternalControl) {
				writeGatewayResponse(tracked, http.StatusUnauthorized, gatewayResponse{Error: codeGatewayUnauthorized})
				return
			}
			next.ServeHTTP(tracked, r)
		})
	})
}

func (s *Server) protectOpenAI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveRecovered(w, r, true, func(tracked http.ResponseWriter) {
			if !s.authorizedForPurpose(r, GatewayPurposeClient) {
				if r != nil && r.URL != nil && r.URL.RawPath == "" && r.URL.Path == chatCompletionsPath {
					s.recordGatewayPreExecutionRejection(gatewayPreExecutionAuthorization)
				}
				writeOpenAIError(tracked, codeGatewayUnauthorized)
				return
			}
			next.ServeHTTP(tracked, r)
		})
	})
}

func (s *Server) authorizedForPurpose(r *http.Request, purpose GatewayPurpose) bool {
	return s.authorizeForPurpose(r, purpose).authorized
}

func (s *Server) authorizeForPurpose(r *http.Request, purpose GatewayPurpose) gatewayAuthorizationResult {
	var result gatewayAuthorizationResult
	if s == nil || r == nil || s.credentialProvider == nil ||
		s.gatewayKeySlots <= 0 || s.gatewayKeySlots > maxGatewayKeySlots {
		return result
	}
	values := r.Header.Values("Authorization")
	if len(values) != 1 || values[0] == "" || !strings.HasPrefix(values[0], authorizationPrefix) {
		return result
	}

	rawToken := []byte(values[0][len(authorizationPrefix):])
	defer clear(rawToken)

	credentials, providerErr := s.credentialProvider.CurrentGatewayCredentials(r.Context())
	defer credentials.Dispose()

	validState := providerErr == nil &&
		credentials.PlatformKeyCount() == s.gatewayKeySlots &&
		credentials.Validate() == nil

	borrowFailed := false

	switch purpose {
	case GatewayPurposeClient:
		providedPlatformDigest, providedPlatformValid := normalizedGatewayKeyDigest(rawToken)
		providedGenericDigest, providedGenericValid := normalizedGenericKeyDigest(rawToken)

		matchedPlatform := 0
		for slot := 0; slot < 64; slot++ {
			var candidateDigest [32]byte
			slotValid := 0
			if validState && slot < s.gatewayKeySlots {
				useErr := credentials.UsePlatformKey(slot, func(k []byte) error {
					candidateDigest, slotValid = normalizedGatewayKeyDigest(k)
					return nil
				})
				if useErr != nil {
					borrowFailed = true
				}
			}
			matchedPlatform |= subtle.ConstantTimeCompare(
				providedPlatformDigest[:],
				candidateDigest[:],
			) & slotValid & providedPlatformValid
			result.comparisons++
		}

		verifiers := credentials.GenericVerifiers()
		defer func() {
			for i := range verifiers {
				verifiers[i] = app.GenericAPIKeyVerifier{}
			}
		}()

		matchedGeneric := 0
		for index := 0; index < 64; index++ {
			var verifier app.GenericAPIKeyVerifier
			verifierValid := 0
			if validState && index < len(verifiers) {
				verifier = verifiers[index]
				verifierValid = 1
			}
			matchedGeneric |= verifier.EqualDigest(providedGenericDigest) &
				verifierValid & providedGenericValid
			result.comparisons++
		}

		result.authorized = validState && !borrowFailed && (matchedPlatform|matchedGeneric) == 1

	case GatewayPurposeInternalControl:
		providedManagementDigest, providedManagementValid := normalizedManagementKeyDigest(rawToken)

		var storedManagementDigest [32]byte
		storedManagementValid := 0
		if validState {
			useErr := credentials.UseManagementKey(func(mgmt []byte) error {
				if len(mgmt) >= 32 && len(mgmt) <= 64 {
					storedManagementDigest = sha256.Sum256(mgmt)
					storedManagementValid = 1
				}
				return nil
			})
			if useErr != nil {
				borrowFailed = true
			}
		}
		matchedManagement := subtle.ConstantTimeCompare(
			providedManagementDigest[:],
			storedManagementDigest[:],
		) & storedManagementValid & providedManagementValid
		result.comparisons++
		result.authorized = validState && !borrowFailed && matchedManagement == 1
	}

	return result
}

func (s *Server) handlePlatformModelSync(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawPath != "" {
		writeGatewayResponse(w, http.StatusBadRequest, gatewayResponse{Error: codeGatewayInvalid})
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeGatewayResponse(w, http.StatusMethodNotAllowed, gatewayResponse{Error: codeGatewayInvalid})
		return
	}
	id := strings.TrimPrefix(r.URL.Path, internalPlatformModelSyncPrefix)
	if _, err := app.ParsePlatformID(id); err != nil || r.URL.RawQuery != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		writeGatewayResponse(w, http.StatusBadRequest, gatewayResponse{Error: codeGatewayInvalid})
		return
	}
	s.lifecycleMu.RLock()
	read, closed := s.platformModelSyncStatus, s.admissionClosed
	s.lifecycleMu.RUnlock()
	if read == nil || closed || !s.controlAvailable() || r.Context().Err() != nil {
		writeGatewayResponse(w, http.StatusServiceUnavailable, gatewayResponse{Error: codeRuntimeUnavailable})
		return
	}
	status, allowlist, found := read(id)
	if !found {
		writeGatewayResponse(w, http.StatusNotFound, gatewayResponse{Error: codeGatewayInvalid})
		return
	}
	if status.ValidateForPlatform(id, allowlist) != nil || status.Result == "unavailable" {
		writeGatewayResponse(w, http.StatusServiceUnavailable, gatewayResponse{Error: codeRuntimeUnavailable})
		return
	}
	body, err := json.Marshal(status)
	if err != nil || len(body)+1 > maxInternalControlBytes {
		writeGatewayResponse(w, http.StatusServiceUnavailable, gatewayResponse{Error: codeRuntimeUnavailable})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(append(body, '\n'))
}

func normalizedGenericKeyDigest(token []byte) ([sha256.Size]byte, int) {
	if len(token) < 16 || len(token) > 256 {
		return [sha256.Size]byte{}, 0
	}
	for _, b := range token {
		if b > 127 {
			return [sha256.Size]byte{}, 0
		}
	}
	return sha256.Sum256(token), 1
}

func normalizedManagementKeyDigest(token []byte) ([sha256.Size]byte, int) {
	if len(token) < 43 || len(token) > 86 {
		return [sha256.Size]byte{}, 0
	}
	for _, b := range token {
		if !((b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' || b == '_') {
			return [sha256.Size]byte{}, 0
		}
	}
	decoded, err := base64.RawURLEncoding.DecodeString(string(token))
	if decoded != nil {
		defer clear(decoded)
	}
	if err != nil || len(decoded) < 32 || len(decoded) > 64 {
		return [sha256.Size]byte{}, 0
	}
	reencoded := base64.RawURLEncoding.EncodeToString(decoded)
	if subtle.ConstantTimeCompare(token, []byte(reencoded)) != 1 {
		return [sha256.Size]byte{}, 0
	}
	return sha256.Sum256(decoded), 1
}

func normalizedGatewayKeyDigest(key []byte) ([sha256.Size]byte, int) {
	var normalized [normalizedGatewayKeyBytes]byte
	valid := 0
	if len(key) >= minGatewayKeyBytes && len(key) <= maxGatewayKeyBytes {
		normalized[0] = byte(len(key)) //nolint:gosec // The length is bounded by maxGatewayKeyBytes (64), which fits one byte.
		copy(normalized[1:], key)
		valid = 1
	}
	digest := sha256.Sum256(normalized[:])
	clear(normalized[:])
	return digest, valid
}

func (s *Server) handleActiveAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		writeGatewayResponse(w, http.StatusMethodNotAllowed, gatewayResponse{Error: codeGatewayInvalid})
		return
	}
	if r.URL == nil || r.URL.RawQuery != "" {
		writeGatewayResponse(w, http.StatusBadRequest, gatewayResponse{Error: codeGatewayInvalid})
		return
	}
	var request activeAccountRequest
	var ok bool
	if err := s.withBodyReadDeadline(w, s.controlBodyReadTimeout, defaultControlBodyReadTimeout, func() {
		request, ok = decodeActiveAccountRequest(r)
	}); err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		writeGatewayResponse(w, http.StatusBadRequest, gatewayResponse{Error: codeGatewayInvalid})
		return
	}
	if !ok {
		writeGatewayResponse(w, http.StatusBadRequest, gatewayResponse{Error: codeGatewayInvalid})
		return
	}
	if !s.controlAvailable() || r.Context().Err() != nil {
		writeGatewayResponse(w, http.StatusServiceUnavailable, gatewayResponse{Error: codeRuntimeUnavailable})
		return
	}

	account, found, err := s.accountAccessor.ResolveActiveAccount(r.Context(), request.accountID)
	if err != nil || r.Context().Err() != nil {
		writeGatewayResponse(w, http.StatusServiceUnavailable, gatewayResponse{Error: codeRuntimeUnavailable})
		return
	}
	if !found || account.Validate() != nil || account.ID != request.accountID {
		writeGatewayResponse(w, http.StatusConflict, gatewayResponse{Error: codeActivationRejected})
		return
	}
	if !s.controlAvailable() || r.Context().Err() != nil {
		writeGatewayResponse(w, http.StatusServiceUnavailable, gatewayResponse{Error: codeRuntimeUnavailable})
		return
	}
	if err := s.accountActivator.ApplyActivation(account); err != nil {
		writeGatewayResponse(w, http.StatusConflict, gatewayResponse{Error: codeActivationRejected})
		return
	}
	writeGatewayResponse(w, http.StatusOK, gatewayResponse{Status: "ok"})
}

func (s *Server) handleExecutionObservations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeGatewayResponse(w, http.StatusMethodNotAllowed, gatewayResponse{Error: codeGatewayInvalid})
		return
	}
	if r.URL == nil || r.URL.RawQuery != "" || r.ContentLength != 0 ||
		len(r.TransferEncoding) != 0 {
		writeGatewayResponse(w, http.StatusBadRequest, gatewayResponse{Error: codeGatewayInvalid})
		return
	}
	if !s.controlAvailable() || r.Context().Err() != nil ||
		nilDependency(s.executionObservations) {
		writeGatewayResponse(w, http.StatusServiceUnavailable, gatewayResponse{Error: codeRuntimeUnavailable})
		return
	}
	snapshot, ok := s.executionObservationSnapshot()
	if !ok {
		writeGatewayResponse(w, http.StatusServiceUnavailable, gatewayResponse{Error: codeRuntimeUnavailable})
		return
	}
	writeExecutionObservations(w, snapshot)
}

func (s *Server) controlAvailable() bool {
	s.lifecycleMu.RLock()
	defer s.lifecycleMu.RUnlock()
	return s.status == StatusReady || s.status == StatusDegraded
}

func decodeActiveAccountRequest(r *http.Request) (activeAccountRequest, bool) {
	if r.Body == nil {
		return activeAccountRequest{}, false
	}
	defer func() { _ = r.Body.Close() }()
	if r.ContentLength == 0 || r.ContentLength > maxInternalControlBytes {
		return activeAccountRequest{}, false
	}
	body, err := readBoundedRequestBody(r.Body, r.ContentLength, maxInternalControlBytes)
	defer clear(body)
	if err != nil || len(body) == 0 || len(body) > maxInternalControlBytes {
		return activeAccountRequest{}, false
	}

	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return activeAccountRequest{}, false
	}
	var accountID string
	found := false
	for decoder.More() {
		key, err := decoder.Token()
		field, stringKey := key.(string)
		if err != nil || !stringKey || field != "account_id" || found {
			return activeAccountRequest{}, false
		}
		if err := decoder.Decode(&accountID); err != nil {
			return activeAccountRequest{}, false
		}
		found = true
	}
	token, err = decoder.Token()
	if err != nil || token != json.Delim('}') || !found {
		return activeAccountRequest{}, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return activeAccountRequest{}, false
	}
	parsed, err := accounts.ParseAccountID(accountID)
	if err != nil {
		return activeAccountRequest{}, false
	}
	return activeAccountRequest{accountID: parsed}, true
}

func writeGatewayResponse(w http.ResponseWriter, status int, response gatewayResponse) {
	body, err := json.Marshal(response)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

func writeExecutionObservations(w http.ResponseWriter, snapshot app.ExecutionObservationSnapshot) {
	body, err := json.Marshal(snapshot)
	if err != nil {
		writeGatewayResponse(w, http.StatusServiceUnavailable, gatewayResponse{Error: codeRuntimeUnavailable})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(body, '\n'))
}
