package productchannel

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

const sentinelTestSeedLabel = "w8ro product channel SENTINEL TEST ONLY v1"

var testNow = time.Unix(1793577600, 0).UTC()

func sentinelKey(label string) (ed25519.PrivateKey, [32]byte) {
	seed := sha256.Sum256([]byte(label))
	key := ed25519.NewKeyFromSeed(seed[:])
	var pin [32]byte
	copy(pin[:], key.Public().(ed25519.PublicKey))
	return key, pin
}

func fixtureDocument() document {
	artifact := wireArtifact{URL: "https://w8ro.com/releases/v1.0.0/w8ro", SHA256: strings.Repeat("a", 64), Size: 1024}
	return document{unsignedDocument: unsignedDocument{Schema: 1, Channel: "stable", Sequence: 10, Issued: testNow.Unix(), Expires: testNow.Unix() + 3600, Version: "v1.0.0", MinimumVersion: "v0.9.0", Artifacts: wireArtifacts{DarwinARM64: artifact, LinuxAMD64: artifact}, Notices: []string{}, NotesURL: "https://w8ro.com/releases/v1.0.0/notes"}}
}

func signWith(dto document, label, domain string) []byte {
	key, _ := sentinelKey(label)
	dto.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(domain), canonicalJSON(dto.unsignedDocument)...)))
	return canonicalJSON(dto)
}
func signed(dto document) []byte { return signWith(dto, sentinelTestSeedLabel, signingDomain) }
func testPins() [][32]byte       { _, pin := sentinelKey(sentinelTestSeedLabel); return [][32]byte{pin} }
func mustVerify(t *testing.T, dto document) Verified {
	t.Helper()
	result, reason := Verify(signed(dto), dto.Channel, Floor{}, testNow, testPins())
	if reason != "" {
		t.Fatalf("fixture rejected: %s", reason)
	}
	return result
}

func TestDocumentRules(t *testing.T) {
	cases := []struct {
		name   string
		change func(*document)
	}{
		{"schema", func(d *document) { d.Schema = 2 }},
		{"channel mismatch", func(d *document) { d.Channel = "rc" }},
		{"channel unknown", func(d *document) { d.Channel = "other" }},
		{"zero sequence", func(d *document) { d.Sequence = 0 }},
		{"negative issued", func(d *document) { d.Issued = -1 }},
		{"expires equals issued", func(d *document) { d.Expires = d.Issued }},
		{"expires before issued", func(d *document) { d.Expires = d.Issued - 1 }},
		{"over thirty days", func(d *document) { d.Expires = d.Issued + 30*24*3600 + 1 }},
		{"lifetime overflow", func(d *document) { d.Expires = math.MaxInt64 }},
		{"invalid version", func(d *document) { d.Version = "1.0.0" }},
		{"development version", func(d *document) { d.Version = "v0.0.0-dev" }},
		{"invalid minimum", func(d *document) { d.MinimumVersion = "bad" }},
		{"development minimum", func(d *document) { d.MinimumVersion = "v0.0.0-dev" }},
		{"minimum exceeds version", func(d *document) { d.MinimumVersion = "v1.0.1" }},
		{"darwin absent", func(d *document) { d.Artifacts.DarwinARM64 = wireArtifact{} }},
		{"linux absent", func(d *document) { d.Artifacts.LinuxAMD64 = wireArtifact{} }},
		{"artifact http", func(d *document) { d.Artifacts.LinuxAMD64.URL = "http://w8ro.com/v1.0.0/w8ro" }},
		{"artifact relative", func(d *document) { d.Artifacts.LinuxAMD64.URL = "/v1.0.0/w8ro" }},
		{"artifact host absent", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https:///v1.0.0/w8ro" }},
		{"artifact credentials", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://user:pass@w8ro.com/v1.0.0/w8ro" }},
		{"artifact fragment", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/v1.0.0/w8ro#fragment" }},
		{"artifact empty fragment", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/v1.0.0/w8ro#" }},
		{"artifact query", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/v1.0.0/w8ro?x=1" }},
		{"artifact empty query", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/v1.0.0/w8ro?" }},
		{"artifact version missing", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/releases/w8ro" }},
		{"artifact version prefix", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/v1.0.00/w8ro" }},
		{"artifact encoded version", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/%761.0.0/w8ro" }},
		{"artifact encoded path", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/v1.0.0/%77" }},
		{"artifact dot segment", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/v1.0.0/../w8ro" }},
		{"artifact current segment", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/v1.0.0/./w8ro" }},
		{"artifact invalid url", func(d *document) { d.Artifacts.LinuxAMD64.URL = "https://w8ro.com/%xx" }},
		{"hash uppercase", func(d *document) { d.Artifacts.LinuxAMD64.SHA256 = strings.Repeat("A", 64) }},
		{"hash short", func(d *document) { d.Artifacts.LinuxAMD64.SHA256 = strings.Repeat("a", 63) }},
		{"hash nonhex", func(d *document) { d.Artifacts.LinuxAMD64.SHA256 = strings.Repeat("g", 64) }},
		{"zero size", func(d *document) { d.Artifacts.LinuxAMD64.Size = 0 }},
		{"negative size", func(d *document) { d.Artifacts.LinuxAMD64.Size = -1 }},
		{"excess size", func(d *document) { d.Artifacts.LinuxAMD64.Size = maxArtifactBytes + 1 }},
		{"null notices", func(d *document) { d.Notices = nil }},
		{"four notices", func(d *document) { d.Notices = []string{"1", "2", "3", "4"} }},
		{"long notice", func(d *document) { d.Notices = []string{strings.Repeat("界", 201)} }},
		{"notice control", func(d *document) { d.Notices = []string{"hello\nworld"} }},
		{"notice nul", func(d *document) { d.Notices = []string{"hello\x00world"} }},
		{"notice format", func(d *document) { d.Notices = []string{"hello\u202eworld"} }},
		{"notice separator", func(d *document) { d.Notices = []string{"hello\u2028world"} }},
		{"notice paragraph", func(d *document) { d.Notices = []string{"hello\u2029world"} }},
		{"notes http", func(d *document) { d.NotesURL = "http://w8ro.com/notes" }},
		{"notes credentials", func(d *document) { d.NotesURL = "https://user@w8ro.com/notes" }},
		{"notes fragment", func(d *document) { d.NotesURL = "https://w8ro.com/notes#part" }},
		{"notes relative", func(d *document) { d.NotesURL = "notes" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dto := fixtureDocument()
			tc.change(&dto)
			if _, got := Verify(signed(dto), "stable", Floor{}, testNow, testPins()); got != Invalid {
				t.Fatalf("got %q", got)
			}
		})
	}
}

func TestWireRules(t *testing.T) {
	raw := signed(fixtureDocument())
	replacements := []struct{ name, old, new string }{
		{"unknown root", "  \"schema\": 1,", "  \"unknown\": 1,\n  \"schema\": 1,"},
		{"missing root", "  \"schema\": 1,\n", ""},
		{"duplicate root", "  \"schema\": 1,", "  \"schema\": 1,\n  \"schema\": 1,"},
		{"null root", "\"issued\": 1793577600", "\"issued\": null"},
		{"case alias", "\"schema\"", "\"Schema\""},
		{"unknown artifact", "\"size\": 1024", "\"size\": 1024, \"unknown\": true"},
		{"renamed artifact field", "      \"size\": 1024", "      \"other\": 1024"},
		{"duplicate artifact field", "\"size\": 1024", "\"size\": 1024, \"size\": 1024"},
		{"null artifact field", "\"size\": 1024", "\"size\": null"},
		{"extra platform", "\"artifacts\": {", "\"artifacts\": {\"windows-amd64\": {},"},
		{"duplicate platform", "\"darwin-arm64\": {", "\"darwin-arm64\": {},\"darwin-arm64\": {"},
		{"null platform", "\"darwin-arm64\": {", "\"darwin-arm64\": null,\"darwin-arm64\": {"},
		{"null artifacts", "\"artifacts\": {", "\"artifacts\": null, \"artifacts\": {"},
		{"noncanonical number", "\"schema\": 1", "\"schema\": 1.0"},
		{"negative unsigned", "\"sequence\": 10", "\"sequence\": -1"},
		{"overflow sequence", "\"sequence\": 10", "\"sequence\": 18446744073709551616"},
		{"overflow issued", "\"issued\": 1793577600", "\"issued\": 9223372036854775808"},
		{"wrong type", "\"schema\": 1", "\"schema\": \"1\""},
		{"noncanonical spacing", "  \"schema\"", " \"schema\""},
		{"noncanonical escape", "\"stable\"", "\"st\\u0061ble\""},
		{"noncanonical order", "\"schema\": 1,\n  \"channel\": \"stable\"", "\"channel\": \"stable\",\n  \"schema\": 1"},
		{"invalid utf8", "\"notices\": []", "\"notices\": [\"\xff\"]"},
		{"null signature", "\"signature\": \"", "\"signature\": null, \"signature\": \""},
	}
	for _, tc := range replacements {
		t.Run(tc.name, func(t *testing.T) {
			changed := bytes.Replace(raw, []byte(tc.old), []byte(tc.new), 1)
			if bytes.Equal(changed, raw) {
				t.Fatal("mutation did not apply")
			}
			if _, got := Verify(changed, "stable", Floor{}, testNow, testPins()); got != Invalid {
				t.Fatalf("got %q", got)
			}
		})
	}
	for name, changed := range map[string][]byte{"empty": nil, "trailing": append(bytes.Clone(raw), []byte("{}")...), "missing final LF": raw[:len(raw)-1], "extra LF": append(bytes.Clone(raw), '\n'), "bom": append([]byte{0xef, 0xbb, 0xbf}, raw...)} {
		t.Run(name, func(t *testing.T) {
			if _, got := Verify(changed, "stable", Floor{}, testNow, testPins()); got != Invalid {
				t.Fatalf("got %q", got)
			}
		})
	}
}

func TestSignatureAndPins(t *testing.T) {
	dto := fixtureDocument()
	raw := signed(dto)
	_, other := sentinelKey(sentinelTestSeedLabel + " alternate")
	for name, pins := range map[string][][32]byte{"empty": nil, "unknown": {other}, "duplicate": {testPins()[0], testPins()[0]}, "too many": {other, testPins()[0], other}} {
		t.Run(name, func(t *testing.T) {
			if _, got := Verify(raw, "stable", Floor{}, testNow, pins); got != Invalid {
				t.Fatalf("got %q", got)
			}
		})
	}
	for _, pins := range [][][32]byte{{testPins()[0], other}, {other, testPins()[0]}} {
		if _, reason := Verify(raw, "stable", Floor{}, testNow, pins); reason != "" {
			t.Fatal(reason)
		}
	}
	for name, changed := range map[string][]byte{
		"wrong domain":          signWith(dto, sentinelTestSeedLabel, "wrong\x00"),
		"wrong key":             signWith(dto, sentinelTestSeedLabel+" alternate", signingDomain),
		"tampered signed value": bytes.Replace(raw, []byte("\"sequence\": 10"), []byte("\"sequence\": 11"), 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, got := Verify(changed, "stable", Floor{}, testNow, testPins()); got != Invalid {
				t.Fatalf("got %q", got)
			}
		})
	}
	for name, sig := range map[string]string{"missing": "", "short": base64.StdEncoding.EncodeToString(make([]byte, 63)), "invalid base64": "!", "bad signature": base64.StdEncoding.EncodeToString(make([]byte, 64)), "noncanonical base64": strings.Repeat("A", 85) + "B=="} {
		t.Run(name, func(t *testing.T) {
			dto.Signature = sig
			if _, got := Verify(canonicalJSON(dto), "stable", Floor{}, testNow, testPins()); got != Invalid {
				t.Fatalf("got %q", got)
			}
		})
	}
	for _, expected := range []string{"", "beta", "Stable", "rc"} {
		if _, got := Verify(raw, expected, Floor{}, testNow, testPins()); got != Invalid {
			t.Fatalf("expected=%q got=%q", expected, got)
		}
	}
}

func TestBoundaries(t *testing.T) {
	dto := fixtureDocument()
	dto.Expires = dto.Issued + 30*24*3600
	mustVerify(t, dto)
	dto.Sequence = math.MaxUint64
	dto.Artifacts.DarwinARM64.Size = 1
	dto.Artifacts.LinuxAMD64.Size = maxArtifactBytes
	dto.Notices = []string{strings.Repeat("界", 200), "", "third"}
	dto.MinimumVersion = dto.Version
	mustVerify(t, dto)
	for _, tc := range []struct {
		name string
		now  time.Time
		want Rejection
	}{
		{"exact future tolerance", testNow.Add(-5 * time.Minute), ""},
		{"over future tolerance", testNow.Add(-5*time.Minute - time.Nanosecond), ClockSkew},
		{"just before expiry", time.Unix(dto.Expires, 0).Add(-time.Nanosecond), ""},
		{"exact expiry", time.Unix(dto.Expires, 0), Expired},
		{"after expiry", time.Unix(dto.Expires, 1), Expired},
		{"negative current unix", time.Unix(-1, 0), ClockSkew},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, got := Verify(signed(dto), "stable", Floor{}, tc.now, testPins()); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
	dto = fixtureDocument()
	dto.NotesURL += strings.Repeat("a", maxDocumentBytes-len(signed(dto)))
	raw := signed(dto)
	if len(raw) != maxDocumentBytes {
		t.Fatalf("length %d", len(raw))
	}
	if _, got := Verify(raw, "stable", Floor{}, testNow, testPins()); got != "" {
		t.Fatal(got)
	}
	dto.NotesURL += "a"
	if _, got := Verify(signed(dto), "stable", Floor{}, testNow, testPins()); got != Invalid {
		t.Fatalf("over limit got %q", got)
	}
	dto = fixtureDocument()
	dto.Channel = "rc"
	mustVerify(t, dto)
	dto.NotesURL += "?lang=en"
	mustVerify(t, dto)
}

func TestFloorRules(t *testing.T) {
	dto := fixtureDocument()
	floor := mustVerify(t, dto).Floor()
	for _, tc := range []struct {
		name   string
		change func(*document)
		want   Rejection
	}{
		{"equal identical", func(*document) {}, ""},
		{"lower sequence", func(d *document) { d.Sequence-- }, Invalid},
		{"equal changed", func(d *document) { d.Notices = []string{"changed"} }, Invalid},
		{"higher same version", func(d *document) { d.Sequence++ }, ""},
		{"higher lower version", func(d *document) {
			d.Sequence++
			d.Version = "v0.9.0"
			d.Artifacts.DarwinARM64.URL = strings.ReplaceAll(d.Artifacts.DarwinARM64.URL, "v1.0.0", d.Version)
			d.Artifacts.LinuxAMD64.URL = d.Artifacts.DarwinARM64.URL
		}, Invalid},
		{"higher greater version", func(d *document) {
			d.Sequence++
			d.Version = "v1.0.1"
			d.Artifacts.DarwinARM64.URL = strings.ReplaceAll(d.Artifacts.DarwinARM64.URL, "v1.0.0", d.Version)
			d.Artifacts.LinuxAMD64.URL = d.Artifacts.DarwinARM64.URL
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := fixtureDocument()
			tc.change(&candidate)
			if _, got := Verify(signed(candidate), "stable", floor, testNow, testPins()); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
	for name, bad := range map[string]Floor{"zero sequence": {version: "v1.0.0"}, "bad version": {sequence: 1, version: "bad"}, "reserved version": {sequence: 1, version: "v0.0.0-dev"}, "digest only": {digest: sha256.Sum256(nil)}} {
		t.Run(name, func(t *testing.T) {
			if _, got := Verify(signed(dto), "stable", bad, testNow, testPins()); got != Invalid {
				t.Fatalf("got %q", got)
			}
		})
	}
	t.Run("rotation ignores old signature", func(t *testing.T) {
		dto.Sequence++
		_, newPin := sentinelKey(sentinelTestSeedLabel + " alternate")
		if _, got := Verify(signWith(dto, sentinelTestSeedLabel+" alternate", signingDomain), "stable", floor, testNow, [][32]byte{newPin}); got != "" {
			t.Fatal(got)
		}
	})
	t.Run("equal sequence different signature", func(t *testing.T) {
		dto := fixtureDocument()
		_, pin := sentinelKey(sentinelTestSeedLabel + " alternate")
		if _, got := Verify(signWith(dto, sentinelTestSeedLabel+" alternate", signingDomain), "stable", floor, testNow, [][32]byte{pin}); got != Invalid {
			t.Fatal(got)
		}
	})
	t.Run("expired floor retained", func(t *testing.T) {
		now := testNow.Add(2 * time.Hour)
		candidate := fixtureDocument()
		candidate.Issued = now.Unix()
		candidate.Expires = now.Unix() + 3600
		candidate.Sequence--
		if _, got := Verify(signed(candidate), "stable", floor, now, testPins()); got != Invalid {
			t.Fatal(got)
		}
		candidate.Sequence = 11
		if _, got := Verify(signed(candidate), "stable", floor, now, testPins()); got != "" {
			t.Fatal(got)
		}
	})
	t.Run("invalid before expired", func(t *testing.T) {
		dto := fixtureDocument()
		dto.Schema = 2
		if _, got := Verify(signed(dto), "stable", Floor{}, testNow.Add(2*time.Hour), testPins()); got != Invalid {
			t.Fatal(got)
		}
	})
}

func TestVerifiedCopies(t *testing.T) {
	dto := fixtureDocument()
	dto.Notices = []string{"notice"}
	raw := signed(dto)
	v := mustVerify(t, dto)
	raw[0] = '!'
	copyRaw := v.Canonical()
	copyRaw[0] = '!'
	notices := v.Notices()
	notices[0] = "changed"
	if v.Canonical()[0] != '{' || v.Notices()[0] != "notice" || v.Version() != dto.Version || v.MinimumVersion() != dto.MinimumVersion || v.NotesURL() != dto.NotesURL {
		t.Fatal("verified value changed")
	}
	a, ok := v.Artifact("linux-amd64")
	if !ok || a.Size != 1024 || a.URL != dto.Artifacts.LinuxAMD64.URL || a.SHA256[0] != 0xaa {
		t.Fatal("artifact projection")
	}
	a.SHA256[0] = 0
	if _, ok := v.Artifact("unsupported"); ok {
		t.Fatal("unknown platform")
	}
	if _, ok := (Verified{}).Artifact("linux-amd64"); ok {
		t.Fatal("zero verified")
	}
	if (Verified{}).Floor() != (Floor{}) {
		t.Fatal("zero floor")
	}
}

// This vector is signed from literal wire bytes independently of the DTO encoder.
func TestIndependentSigningVector(t *testing.T) {
	raw, err := os.ReadFile("testdata/golden-stable.json")
	if err != nil {
		t.Fatal(err)
	}
	verified, reason := Verify(raw, "stable", Floor{}, testNow, testPins())
	if reason != "" || !bytes.Equal(verified.Canonical(), raw) {
		t.Fatalf("literal vector rejected: %s", reason)
	}
	if !bytes.Equal(raw, signed(fixtureDocument())) {
		t.Fatal("DTO encoding or signature domain differs from literal wire vector")
	}
}
