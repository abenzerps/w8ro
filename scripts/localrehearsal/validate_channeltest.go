//go:build channeltest

package main

import (
	"errors"
	"github.com/abenzerps/w8ro/internal/semver"
	"github.com/abenzerps/w8ro/internal/update"
	"regexp"
)

func validateBuild(o options) error {
	if !semver.IsRelease(o.version) || !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+-alpha\.(0|[1-9][0-9]*)$`).MatchString(o.version) {
		return errors.New("alpha version required")
	}
	_, err := update.ValidateTestChannel(o.origin, o.ca)
	return err
}
