package productchannel

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestRestoreFloorStrict(t *testing.T) {
	raw := signed(fixtureDocument())
	floor, err := RestoreFloor(raw, "stable")
	if err != nil || floor != mustVerify(t, fixtureDocument()).Floor() {
		t.Fatal("floor round trip", err)
	}
	old := fixtureDocument()
	old.Issued = 1
	old.Expires = 2
	if _, err := RestoreFloor(signWith(old, "SENTINEL ROTATED KEY", signingDomain), "stable"); err != nil {
		t.Fatal("expired old-pin baseline lost", err)
	}
	for _, raw := range [][]byte{nil, []byte("{}"), append(bytes.Clone(raw), ' '), bytes.Replace(raw, []byte(`"schema": 1`), []byte(`"schema": 1, "schema": 1`), 1), bytes.Replace(raw, []byte(`"channel"`), []byte(`"unknown"`), 1), []byte(strings.Repeat("x", 16385))} {
		if _, err := RestoreFloor(raw, "stable"); err == nil {
			t.Fatalf("invalid floor accepted: %q", raw[:min(len(raw), 40)])
		}
	}
	if _, err := RestoreFloor(raw, "rc"); err == nil {
		t.Fatal("cross channel floor")
	}
	// Expiry does not remove the restored sequence floor.
	older := fixtureDocument()
	older.Sequence--
	if _, rejection := Verify(signed(older), "stable", floor, testNow.Add(2*time.Hour), testPins()); rejection != Invalid {
		t.Fatal(rejection)
	}
}

func FuzzRestoreFloor(f *testing.F) {
	f.Add(signed(fixtureDocument()), "stable")
	f.Add([]byte("{}"), "rc")
	f.Fuzz(func(t *testing.T, raw []byte, channel string) {
		floor, err := RestoreFloor(raw, channel)
		if err == nil && (floor.sequence == 0 || floor.version == "") {
			t.Fatal("invalid restored value")
		}
	})
}
