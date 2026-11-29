// Package imageconformance checks image forwarding, tool-result association,
// public image errors, and text-only wire parity in provider tests.
package imageconformance

import (
	"bytes"
	"net/http"
	"slices"
	"testing"
)

const (
	inlineData = "U0VOVElORUw="
	inlineURL  = "data:image/png;base64," + inlineData
	remoteURL  = "https://images.example.test/SENTINEL.PNG"
)

// Image is the projection of one image part captured on the provider wire.
type Image struct {
	Base64 string
	URL    string
}

type ToolIdentity struct {
	ID   string
	Name string
}

// Fixture adapts the provider-specific fake transport and its wire projection.
type Fixture struct {
	UserImages  func(t *testing.T, dataURL, address string) []Image
	ToolImages  func(t *testing.T, dataURL, address string) (call, result ToolIdentity, images []Image)
	RejectImage func(t *testing.T, code string, stream bool) (status int, body string)
	TextBody    func(t *testing.T) (body, baseline []byte)
}

func Run(t *testing.T, fixture Fixture) {
	t.Helper()
	wantImages := []Image{{Base64: inlineData}, {URL: remoteURL}}
	t.Run("user_images", func(t *testing.T) {
		if got := fixture.UserImages(t, inlineURL, remoteURL); !slices.Equal(got, wantImages) {
			t.Fatal("user images did not reach the provider wire in order")
		}
	})
	t.Run("tool_result_images", func(t *testing.T) {
		call, result, images := fixture.ToolImages(t, inlineURL, remoteURL)
		if call.ID == "" || call.Name == "" || result != call || !slices.Equal(images, wantImages) {
			t.Fatal("images were not attached to the matching tool result")
		}
	})
	t.Run("image_errors", func(t *testing.T) {
		for _, tt := range []struct{ code, want string }{
			{"invalid_image", `{"error":{"message":"The image data you provided does not represent a valid image, or its format is not supported by this model.","type":"invalid_request_error","code":"invalid_image"}}` + "\n"},
			{"image_url_unsupported", `{"error":{"message":"This model does not accept image URLs. Send the image as a base64 data URL instead.","type":"invalid_request_error","code":"image_url_unsupported"}}` + "\n"},
		} {
			for _, mode := range []struct {
				name   string
				stream bool
			}{{"nonstream", false}, {"stream", true}} {
				t.Run(tt.code+"/"+mode.name, func(t *testing.T) {
					status, body := fixture.RejectImage(t, tt.code, mode.stream)
					if status != http.StatusBadRequest || body != tt.want {
						t.Fatal("provider image error did not match the public response")
					}
				})
			}
		}
	})
	t.Run("text_only_parity", func(t *testing.T) {
		body, baseline := fixture.TextBody(t)
		if len(baseline) == 0 || !bytes.Equal(body, baseline) {
			t.Fatal("provider text-only body changed")
		}
	})
}
