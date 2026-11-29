//go:build channeltest

package update

import (
	"strings"
	"testing"
)

func TestChannelTestEndpoint(t *testing.T) {
	if !strings.HasPrefix(Endpoint(), TestOrigin+"/channel/") {
		t.Fatal(Endpoint())
	}
}
