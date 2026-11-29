package productchannel

import (
	"bytes"
	"testing"
)

func FuzzVerify(f *testing.F) {
	stable := fixtureDocument()
	rc := fixtureDocument()
	rc.Channel = "rc"
	f.Add(signed(stable))
	f.Add(signed(rc))
	f.Add([]byte("{}\n"))
	f.Add([]byte("null\n"))
	pins := testPins()
	f.Fuzz(func(t *testing.T, raw []byte) {
		for _, expected := range []string{"stable", "rc"} {
			verified, reason := Verify(raw, expected, Floor{}, testNow, pins)
			switch reason {
			case "":
				if !bytes.Equal(raw, verified.Canonical()) || !bytes.Equal(raw, canonicalJSON(verified.document)) {
					t.Fatal("accepted noncanonical document")
				}
				if again, reason := Verify(raw, expected, verified.Floor(), testNow, pins); reason != "" || !bytes.Equal(again.Canonical(), raw) {
					t.Fatal("accepted channel cannot verify against its own floor")
				}
			case Invalid, Expired, ClockSkew:
			default:
				t.Fatalf("unknown rejection %q", reason)
			}
		}
	})
}
