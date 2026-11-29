//go:build channeltest

package main

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestRehearsalBuildHook(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	oldOrigin, oldCA := rehearsalOrigin, rehearsalCA
	t.Cleanup(func() { rehearsalOrigin, rehearsalCA = oldOrigin, oldCA })
	rehearsalOrigin, rehearsalCA = server.URL, base64.StdEncoding.EncodeToString(server.Certificate().Raw)
	args := []string{"SENTINEL_BUILD_DEFINITION"}
	for _, v := range []string{"v1.0.0", "v1.0.0-rc.1", "v1.0.0-alpha.01", "v1.0.0-alpha.1-extra", "v1.0.0-alpha.1"} {
		got, err := artifactBuildArguments(binderConfig{productVersion: v}, args)
		if (err == nil) != (v == "v1.0.0-alpha.1") {
			t.Fatal(v, err)
		}
		if err == nil && !reflect.DeepEqual(got, []string{args[0], "--test-channel-origin", rehearsalOrigin, "--test-channel-ca", rehearsalCA}) {
			t.Fatal("unexpected test argv")
		}
	}
	rehearsalCA = ""
	if _, err := artifactBuildArguments(binderConfig{productVersion: "v1.0.0-alpha.1"}, args); err == nil {
		t.Fatal("missing CA admitted")
	}
}
