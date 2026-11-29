package googlegemini

import (
	"context"
	"crypto/ed25519"
	"errors"

	"github.com/abenzerps/w8ro/internal/localfs"
)

var (
	errClientPresentationStale       = errors.New("google_client_presentation_stale")
	errClientPresentationInvalid     = errors.New("google_client_presentation_invalid")
	errClientPresentationUnavailable = errors.New("google_client_presentation_unavailable")
	errClientPresentationUncertain   = errors.New("google_client_presentation_commit_uncertain")
)

type clientPresentationLoadState uint8

const (
	clientPresentationBaselineMissing clientPresentationLoadState = iota + 1
	clientPresentationSignedLKG
	clientPresentationBaselineInvalid
	clientPresentationBaselineUnavailable
)

type clientPresentationLoadResult struct {
	snapshot clientPresentationSnapshot
	state    clientPresentationLoadState
}

type clientPresentationCommitResult struct {
	revision  uint64
	changed   bool
	recovered bool
}

type clientPresentationRepository struct {
	entry    *localfs.ScopedEntry
	verifier *clientPresentationVerifier
}

func (repository *clientPresentationRepository) load(
	ctx context.Context,
) clientPresentationLoadResult {
	baseline := baselineClientPresentationResult(clientPresentationBaselineUnavailable)
	if repository == nil || repository.entry == nil || repository.verifier == nil || ctx == nil {
		return baseline
	}
	document, exists, err := repository.entry.Read(ctx, maxClientPresentationManifestBytes)
	if err != nil {
		var localError *localfs.Error
		if errors.As(err, &localError) && localError.Code() == localfs.CodeTooLarge {
			return baselineClientPresentationResult(clientPresentationBaselineInvalid)
		}
		return baseline
	}
	if !exists {
		return baselineClientPresentationResult(clientPresentationBaselineMissing)
	}
	verified, ok := repository.verifier.verifyV3(document)
	if !ok {
		return baselineClientPresentationResult(clientPresentationBaselineInvalid)
	}
	snapshot, ok := verified.presentation.snapshot()
	if !ok {
		return baselineClientPresentationResult(clientPresentationBaselineInvalid)
	}
	return clientPresentationLoadResult{snapshot: snapshot, state: clientPresentationSignedLKG}
}

func baselineClientPresentationResult(
	state clientPresentationLoadState,
) clientPresentationLoadResult {
	baseline, _ := baselineClientPresentation()
	return clientPresentationLoadResult{snapshot: baseline, state: state}
}

func newClientPresentationRepositoryV3(
	entry *localfs.ScopedEntry,
	verifier *clientPresentationVerifier,
) (*clientPresentationRepository, bool) {
	if entry == nil || verifier == nil || len(verifier.publicKey) != ed25519.PublicKeySize {
		return nil, false
	}
	return &clientPresentationRepository{entry: entry, verifier: verifier}, true
}

func (repository *clientPresentationRepository) commitV3(
	ctx context.Context,
	expectedRevision uint64,
	candidate verifiedPersonalPresentationV3,
) (clientPresentationCommitResult, error) {
	if repository == nil || repository.entry == nil || repository.verifier == nil || ctx == nil {
		return clientPresentationCommitResult{}, errClientPresentationUnavailable
	}
	verified, ok := repository.verifier.verifyV3([]byte(candidate.canonical))
	if !ok || verified.presentation != candidate.presentation || verified.canonical != candidate.canonical {
		return clientPresentationCommitResult{}, errClientPresentationInvalid
	}
	result := clientPresentationCommitResult{}
	err := repository.entry.WithExclusiveRecovery(
		ctx,
		maxClientPresentationManifestBytes,
		func(current []byte, exists bool, oversize bool, replace func([]byte) error) error {
			if !exists {
				if expectedRevision != 0 || candidate.presentation.revision == 0 {
					return errClientPresentationStale
				}
			} else if currentManifest, currentOK := repository.verifier.verifyV3(current); currentOK && !oversize {
				currentRevision := currentManifest.presentation.revision
				if expectedRevision != currentRevision ||
					candidate.presentation.revision <= currentRevision {
					return errClientPresentationStale
				}
			} else {
				if expectedRevision != 0 {
					return errClientPresentationStale
				}
				result.recovered = true
			}
			if err := replace([]byte(candidate.canonical)); err != nil {
				return err
			}
			result.revision = candidate.presentation.revision
			result.changed = true
			return nil
		},
	)
	if err == nil {
		return result, nil
	}
	if errors.Is(err, errClientPresentationStale) {
		return clientPresentationCommitResult{}, errClientPresentationStale
	}
	var localError *localfs.Error
	if result.changed || errors.As(err, &localError) && localError.Code() == localfs.CodeDurability {
		return result, errClientPresentationUncertain
	}
	return clientPresentationCommitResult{}, errClientPresentationUnavailable
}
