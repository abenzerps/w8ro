package main

import (
	"net/http"
)

func newActivationHTTPClient(roundTripper http.RoundTripper) (*activationHTTPClient, error) {
	return newActivationHTTPClientWithAddress(roundTripper, "")
}
