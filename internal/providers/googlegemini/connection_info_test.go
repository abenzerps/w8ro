package googlegemini

import "testing"

func TestPersonalConnectionInfoMatchesOwnerTextInUnboundRegistration(t *testing.T) {
	const wantNote = "Using w8ro may violate your provider's terms and put your account at risk of suspension."
	const want = "About this connection\n\n" +
		wantNote + "\n\n" +
		"1. Sign in to Antigravity with your Google account.\n" +
		"2. Enter the authorization code or link here.\n" +
		"3. Credentials are stored on this computer and sent only to Google."
	registration, err := NewRegistration()
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := LifecycleDescriptor()
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range append(registration.Descriptor.AccountKinds, descriptor.AccountKinds...) {
		notes := kind.ConnectionInfo.Notes()
		if kind.ConnectionInfo.Validate() != nil || len(notes) != 1 || notes[0] != wantNote || kind.ConnectionInfo.Text() != want {
			t.Fatalf("connection information notes=%q text=%q", notes, kind.ConnectionInfo.Text())
		}
	}
}
