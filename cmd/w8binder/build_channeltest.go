//go:build channeltest

package main

import (
	"errors"
	"github.com/abenzerps/w8ro/internal/update"
	"regexp"
)

var rehearsalOrigin, rehearsalCA string

func artifactBuildArguments(config binderConfig, args []string) ([]string, error) {
	if !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+-alpha\.(0|[1-9][0-9]*)$`).MatchString(config.productVersion) {
		return nil, errors.New(codeInvalidArguments)
	}
	if _, err := update.ValidateTestChannel(rehearsalOrigin, rehearsalCA); err != nil {
		return nil, err
	}
	return append(args, "--test-channel-origin", rehearsalOrigin, "--test-channel-ca", rehearsalCA), nil
}
