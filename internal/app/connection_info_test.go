package app

import (
	"strings"
	"testing"
)

func TestConnectionInfoValidationAndIsolation(t *testing.T) {
	for _, test := range []struct {
		name, title  string
		steps, notes []string
		valid        bool
	}{
		{"zero", "", nil, nil, true},
		{"minimal", "Title", []string{"Step"}, nil, true},
		{"maximum", strings.Repeat("t", 256), repeatInfoLines(5, 253), repeatInfoLines(3, 256), true},
		{"unicode", "Bağlantı", []string{strings.Repeat("é", 126) + "x"}, []string{"日本語"}, true},
		{"missing title", "", []string{"Step"}, nil, false},
		{"missing steps", "Title", nil, nil, false},
		{"six steps", "Title", repeatInfoLines(6, 1), nil, false},
		{"four notes", "Title", []string{"Step"}, repeatInfoLines(4, 1), false},
		{"long title", strings.Repeat("t", 257), []string{"Step"}, nil, false},
		{"long rendered step", "Title", []string{strings.Repeat("s", 254)}, nil, false},
		{"long note", "Title", []string{"Step"}, []string{strings.Repeat("n", 257)}, false},
		{"unicode byte limit", "Title", []string{strings.Repeat("é", 127)}, nil, false},
		{"empty step", "Title", []string{""}, nil, false},
		{"empty note", "Title", []string{"Step"}, []string{""}, false},
		{"leading space", " Title", []string{"Step"}, nil, false},
		{"trailing space", "Title", []string{"Step "}, nil, false},
		{"note edge whitespace", "Title", []string{"Step"}, []string{"Note\u00a0"}, false},
		{"invalid UTF8", "Title", []string{"\xff"}, nil, false},
		{"newline", "Title", []string{"Step\nOther"}, nil, false},
		{"tab", "Title", []string{"Step\tOther"}, nil, false},
		{"escape", "Title", []string{"\x1b[31m"}, nil, false},
		{"format rune", "Title", []string{"Step\u202eOther"}, nil, false},
		{"delete", "Title", []string{"Step\x7f"}, nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			info, err := NewConnectionInfo(test.title, test.steps, test.notes)
			if (err == nil) != test.valid {
				t.Fatalf("constructor error = %v, valid = %t", err, test.valid)
			}
			if test.valid && (info.Validate() != nil || len(info.Text()) > maxSetupPresentationBytes) {
				t.Fatal("valid value exceeded total bound or failed validation")
			}
		})
	}
	steps, notes := []string{"First", "Second"}, []string{"Note"}
	info, err := NewConnectionInfo("Title", steps, notes)
	if err != nil {
		t.Fatal(err)
	}
	steps[0], notes[0] = "Changed", "Changed"
	info.Steps()[0], info.Notes()[0] = "Changed", "Changed"
	if info.Title() != "Title" || info.Text() != "Title\n\nNote\n\n1. First\n2. Second" || info.IsZero() {
		t.Fatal("connection information aliases mutable inputs or has wrong grammar")
	}
	withoutNotes, err := NewConnectionInfo("Title", []string{"First"}, nil)
	if err != nil || withoutNotes.Text() != "Title\n\n1. First" {
		t.Fatalf("connection information without notes = %q, err=%v", withoutNotes.Text(), err)
	}
	multipleNotes, err := NewConnectionInfo("Title", []string{"First"}, []string{"Note one", "Note two"})
	if err != nil || multipleNotes.Text() != "Title\n\nNote one\nNote two\n\n1. First" {
		t.Fatalf("connection information with multiple notes = %q, err=%v", multipleNotes.Text(), err)
	}
	var zero ConnectionInfo
	if !zero.IsZero() || zero.Validate() != nil || zero.Text() != "" || len(zero.Steps()) != 0 || len(zero.Notes()) != 0 {
		t.Fatal("zero value is not an absent step")
	}
}

func repeatInfoLines(count, length int) []string {
	lines := make([]string, count)
	for index := range lines {
		lines[index] = strings.Repeat("x", length)
	}
	return lines
}

func TestProviderRegistryValidatesConnectionInfo(t *testing.T) {
	for _, invalid := range []ConnectionInfo{
		{title: "Title"}, {stepCount: -1}, {stepCount: 6}, {noteCount: 4},
		{title: "Title", steps: [5]string{"Step", "unused"}, stepCount: 1},
		{title: "Title", steps: [5]string{"Step"}, stepCount: 1, notes: [3]string{"unused"}},
	} {
		registration := providerRegistrationFixture(t, "sentinel")
		registration.Descriptor.AccountKinds[0].ConnectionInfo = invalid
		if _, err := NewProviderRegistry([]ProviderRegistration{registration}); err == nil {
			t.Fatal("registry accepted malformed connection information")
		}
	}
	registration := providerRegistrationFixture(t, "sentinel")
	info, err := NewConnectionInfo("Title", []string{"Step"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	registration.Descriptor.AccountKinds[0].ConnectionInfo = info
	registry, err := NewProviderRegistry([]ProviderRegistration{registration})
	if err != nil {
		t.Fatal(err)
	}
	if got := registry.Descriptors()[0].AccountKinds[0].ConnectionInfo; got != info {
		t.Fatal("descriptor lost connection information")
	}
}
