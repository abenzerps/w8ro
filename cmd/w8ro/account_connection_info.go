package main

import (
	"context"
	"io"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func providerConnectionInfo(
	descriptors []app.ProviderDescriptor,
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) (app.ConnectionInfo, error) {
	for _, descriptor := range descriptors {
		if descriptor.ProviderID != providerID {
			continue
		}
		for _, candidate := range descriptor.AccountKinds {
			if candidate.Kind == kind && candidate.ConnectionInfo.Validate() == nil {
				return candidate.ConnectionInfo, nil
			}
		}
	}
	return app.ConnectionInfo{}, commandError(codeAccountUnavailable)
}

func confirmAccountConnection(
	ctx context.Context,
	interaction *terminalSetupInteraction,
	info app.ConnectionInfo,
) bool {
	if info.Validate() != nil {
		return false
	}
	if info.IsZero() {
		return true
	}
	text, err := app.NewSetupPresentation(info.Text() + "\n")
	if err != nil || interaction.Present(ctx, text) != nil {
		return false
	}
	prompt, err := app.NewSetupPresentation("Continue? [Y/n] ")
	if err != nil {
		return false
	}
	request, err := app.NewSetupInputRequest(prompt, 32, app.SetupInputNormal)
	if err != nil {
		return false
	}
	input, terminated, readErr := interaction.readInput(ctx, request, terminalInputOptions{
		allowEmpty: true, inlinePrompt: true, keepCarriageReturn: true,
	})
	defer clear(input)
	if !terminated {
		if written, err := io.WriteString(interaction.output, "\n"); err != nil || written != 1 {
			return false
		}
	}
	if readErr != nil {
		return false
	}
	approved, err := parseConfirmationAnswer(string(input))
	return err == nil && approved
}

func presentSetupConnectionInfo(
	ctx context.Context,
	interaction app.SetupInteraction,
	descriptors []app.ProviderDescriptor,
	providerID accounts.ProviderID,
	kind accounts.AccountKind,
) error {
	info, err := providerConnectionInfo(descriptors, providerID, kind)
	if err != nil || info.IsZero() {
		return err
	}
	return presentSetup(ctx, interaction, info.Text())
}
