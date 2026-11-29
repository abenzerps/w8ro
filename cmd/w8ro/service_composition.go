package main

import (
	"context"
	"errors"

	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

var errServiceComposition = errors.New("service_composition_unavailable")

type productionServiceComposer struct {
	command w8runtime.CommandPort
}

func (composer productionServiceComposer) Compose(
	ctx context.Context,
) (serviceCommandService, error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errServiceComposition
	}
	command := composer.command
	if command == nil {
		command = w8runtime.NewExecCommandPort()
	}
	adapter, err := w8runtime.New(command)
	if err != nil {
		return nil, errServiceComposition
	}
	return adapter, nil
}

var _ serviceCommandService = (*w8runtime.Adapter)(nil)
