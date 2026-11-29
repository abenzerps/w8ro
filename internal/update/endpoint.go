//go:build !channeltest

package update

import "net/http"

// Endpoint is fixed by the embedded product version, never by user input.
func Endpoint() string { return "https://dl.w8ro.com/channel/v1/" + Channel() + ".json" }

func configureHTTP(*http.Client) {}
