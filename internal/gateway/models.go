package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"

	"github.com/abenzerps/w8ro/internal/core/models"
)

const (
	modelsPath                         = "/v1/models"
	modelCatalogRefreshHeader          = "W8-Model-Catalog-Refresh-Required"
	modelCatalogIdentityConflictHeader = "W8-Model-Catalog-Identity-Conflict"
	maxModelResponseEntries            = 4096
	maxModelsResponseBytes             = 8 * 1024 * 1024
	modelResponseObject                = "model"
	modelResponseOwner                 = "w8ro"
	modelsResponseObject               = "list"
)

var errModelsResponseTooLarge = errors.New(codeGatewayResponseTooLarge)

// HostModelListing is a presentation-only host identity group. Alias mappings
// are resolver-owned facts; the gateway never invents compatibility aliases.
type HostModelListing struct {
	Primary           models.HostModelID
	Aliases           []models.HostModelID
	ContextTokenLimit models.TokenLimit
	OutputTokenLimit  models.TokenLimit
	ImageInput        bool
}

type ModelListResult struct {
	Listings                     []HostModelListing
	ModelCatalogRefreshRequired  bool
	ModelCatalogIdentityConflict bool
}

// ModelListResolver supplies the current read-only host model surface.
// Implementations must not refresh catalogs or perform durable/upstream
// mutation.
type ModelListResolver interface {
	ListHostModels(context.Context) (ModelListResult, error)
}

type modelResponseEntry struct {
	ID            string            `json:"id"`
	Object        string            `json:"object"`
	Created       int64             `json:"created"`
	OwnedBy       string            `json:"owned_by"`
	Permission    []struct{}        `json:"permission"`
	Root          string            `json:"root"`
	Parent        *string           `json:"parent"`
	ContextLength uint64            `json:"context_length,omitempty"`
	Architecture  modelArchitecture `json:"architecture"`
	TopProvider   *modelTopProvider `json:"top_provider,omitempty"`
}

type modelArchitecture struct {
	InputModalities  []string  `json:"input_modalities"`
	OutputModalities [1]string `json:"output_modalities"`
}

type modelTopProvider struct {
	ContextLength       uint64 `json:"context_length,omitempty"`
	MaxCompletionTokens uint64 `json:"max_completion_tokens,omitempty"`
}

type modelsResponse struct {
	Object string               `json:"object"`
	Data   []modelResponseEntry `json:"data"`
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != modelsRequestMatrix.Method {
		w.Header().Set("Allow", modelsRequestMatrix.Method)
		writeOpenAIInvalidMethod(w)
		return
	}
	if !s.controlAvailable() || r.Context().Err() != nil {
		writeOpenAIError(w, codeRuntimeUnavailable)
		return
	}
	if !validModelsRequest(r) {
		writeOpenAIError(w, codeInvalidRequest)
		return
	}

	result, err := s.modelListResolver.ListHostModels(r.Context())
	if err != nil || r.Context().Err() != nil {
		writeOpenAIError(w, codeRuntimeUnavailable)
		return
	}
	if !s.controlAvailable() || r.Context().Err() != nil {
		writeOpenAIError(w, codeRuntimeUnavailable)
		return
	}
	created, ok := s.modelResponseTimestamp()
	if !ok {
		writeOpenAIError(w, codeRuntimeUnavailable)
		return
	}
	entries, ok := buildModelResponseEntries(result.Listings, created)
	if !ok {
		writeOpenAIError(w, codeRuntimeUnavailable)
		return
	}
	body, err := encodeModelsResponse(modelsResponse{
		Object: modelsResponseObject,
		Data:   entries,
	})
	if err != nil {
		code := codeRuntimeUnavailable
		if errors.Is(err, errModelsResponseTooLarge) {
			code = codeGatewayResponseTooLarge
		}
		writeOpenAIError(w, code)
		return
	}
	defer clear(body)
	if !s.controlAvailable() || r.Context().Err() != nil {
		writeOpenAIError(w, codeRuntimeUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if result.ModelCatalogRefreshRequired {
		w.Header().Set(modelCatalogRefreshHeader, "true")
	}
	if result.ModelCatalogIdentityConflict {
		w.Header().Set(modelCatalogIdentityConflictHeader, "true")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func validModelsRequest(r *http.Request) bool {
	if r == nil || r.URL == nil ||
		(!modelsRequestMatrix.AllowQuery && r.URL.RawQuery != "") {
		return false
	}
	if modelsRequestMatrix.AllowBody {
		return true
	}
	if r.Body != nil && r.Body != http.NoBody {
		defer func() { _ = r.Body.Close() }()
	}
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		return false
	}
	if r.Body == nil || r.Body == http.NoBody {
		return true
	}
	var probe [1]byte
	read, err := r.Body.Read(probe[:])
	return read == 0 && errors.Is(err, io.EOF)
}

func (s *Server) modelResponseTimestamp() (int64, bool) {
	if s == nil || s.now == nil {
		return 0, false
	}
	now := s.now()
	if now.IsZero() {
		return 0, false
	}
	created := now.UTC().Unix()
	return created, created >= 0
}

func buildModelResponseEntries(
	input []HostModelListing,
	created int64,
) ([]modelResponseEntry, bool) {
	if len(input) > maxModelResponseEntries || created < 0 {
		return nil, false
	}
	totalEntries := len(input)
	for _, listing := range input {
		if len(listing.Aliases) > maxModelResponseEntries-totalEntries {
			return nil, false
		}
		totalEntries += len(listing.Aliases)
	}
	listings := make([]HostModelListing, len(input))
	for index, listing := range input {
		listings[index] = listing
		listings[index].Aliases = append([]models.HostModelID(nil), listing.Aliases...)
	}
	sort.Slice(listings, func(left, right int) bool {
		return models.CompareHostModelPresentation(
			listings[left].Primary,
			listings[right].Primary,
		) < 0
	})

	entries := make([]modelResponseEntry, 0, totalEntries)
	seen := make(map[models.HostModelID]struct{}, totalEntries)
	for _, listing := range listings {
		if listing.Primary.Validate() != nil ||
			listing.ContextTokenLimit.Validate() != nil ||
			listing.OutputTokenLimit.Validate() != nil {
			return nil, false
		}
		if _, duplicate := seen[listing.Primary]; duplicate {
			return nil, false
		}
		seen[listing.Primary] = struct{}{}
		sort.Slice(listing.Aliases, func(left, right int) bool {
			return models.CompareHostModelPresentation(
				listing.Aliases[left],
				listing.Aliases[right],
			) < 0
		})
		primary := listing.Primary.String()
		contextLength, contextPresent := listing.ContextTokenLimit.Value()
		outputLength, outputPresent := listing.OutputTokenLimit.Value()
		var topProvider *modelTopProvider
		if contextPresent || outputPresent {
			topProvider = &modelTopProvider{
				ContextLength:       contextLength,
				MaxCompletionTokens: outputLength,
			}
		}
		inputModalities := []string{"text"}
		if listing.ImageInput {
			inputModalities = append(inputModalities, "image")
		}
		architecture := modelArchitecture{InputModalities: inputModalities, OutputModalities: [1]string{"text"}}
		entries = append(entries, newModelResponseEntry(primary, primary, nil, created, contextLength, architecture, topProvider))
		for _, alias := range listing.Aliases {
			if alias.Validate() != nil || len(entries) >= maxModelResponseEntries {
				return nil, false
			}
			if _, duplicate := seen[alias]; duplicate {
				return nil, false
			}
			seen[alias] = struct{}{}
			parent := primary
			entries = append(entries, newModelResponseEntry(
				alias.String(),
				primary,
				&parent,
				created,
				contextLength,
				architecture,
				topProvider,
			))
		}
	}
	return entries, true
}

func newModelResponseEntry(
	id string,
	root string,
	parent *string,
	created int64,
	contextLength uint64,
	architecture modelArchitecture,
	topProvider *modelTopProvider,
) modelResponseEntry {
	return modelResponseEntry{
		ID:            id,
		Object:        modelResponseObject,
		Created:       created,
		OwnedBy:       modelResponseOwner,
		Permission:    []struct{}{},
		Root:          root,
		Parent:        parent,
		ContextLength: contextLength,
		Architecture:  architecture,
		TopProvider:   topProvider,
	}
}

func encodeModelsResponse(response modelsResponse) ([]byte, error) {
	var output boundedModelsResponse
	encoder := json.NewEncoder(&output)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(response); err != nil {
		output.dispose()
		if errors.Is(err, errModelsResponseTooLarge) {
			return nil, errModelsResponseTooLarge
		}
		return nil, errors.New(codeRuntimeUnavailable)
	}
	return output.take(), nil
}

type boundedModelsResponse struct {
	buffer bytes.Buffer
}

func (output *boundedModelsResponse) Write(value []byte) (int, error) {
	if len(value) > maxModelsResponseBytes-output.buffer.Len() {
		return 0, errModelsResponseTooLarge
	}
	return output.buffer.Write(value)
}

func (output *boundedModelsResponse) take() []byte {
	value := bytes.Clone(output.buffer.Bytes())
	output.dispose()
	return value
}

func (output *boundedModelsResponse) dispose() {
	clear(output.buffer.Bytes())
	output.buffer.Reset()
}

var _ io.Writer = (*boundedModelsResponse)(nil)
