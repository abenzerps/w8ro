//go:build !channeltest

package main

import "errors"

func validateBuild(options) error { return errors.New("test build required") }
