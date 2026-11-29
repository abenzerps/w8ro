//go:build channeltest

package productchannel

import "testing"

func TestSentinelPinnedChannel(t *testing.T) {
	pins := PinnedKeys()
	want := testPins()
	if len(pins) != 1 || pins[0] != want[0] {
		t.Fatal("unexpected sentinel pin")
	}
	pins[0][0] ^= 0xff
	if PinnedKeys()[0] != want[0] {
		t.Fatal("mutable pin storage escaped")
	}
	if _, got := Verify(signed(fixtureDocument()), "stable", Floor{}, testNow, PinnedKeys()); got != "" {
		t.Fatalf("sentinel rejected: %s", got)
	}
}
