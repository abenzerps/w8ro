package hermes

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestPreserveOwnedYAMLTriviaSingleAllocation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, newline string }{{"LF", "\n"}, {"CRLF", "\r\n"}} {
		t.Run(test.name, func(t *testing.T) {
			newline := test.newline
			canonical := []byte(strings.ReplaceAll("  w8ro.com:\n    api: \"http://127.0.0.1:8765/v1\"\n    api_key: \"SENTINEL_NEW\"\n    transport: \"chat_completions\"\n", "\n", newline))
			defer clear(canonical)
			comment := strings.Repeat("    # api_key: \"SENTINEL_COMMENT\""+newline, 64)
			original := bytes.Replace(canonical, []byte("SENTINEL_NEW"), []byte("SENTINEL_OLD"), 1)
			original = bytes.Replace(original, []byte("    api_key:"), []byte(comment+"    api_key:"), 1)
			defer clear(original)
			result, err := preserveOwnedYAMLTrivia(original, canonical)
			if err != nil {
				t.Fatalf("preserveOwnedYAMLTrivia() error = %v", err)
			}
			defer clear(result)
			if want := len(original) + len(canonical); cap(result) != want {
				t.Fatalf("replacement capacity = %d, want single allocation capacity %d", cap(result), want)
			}
			want := bytes.Replace(original, []byte("SENTINEL_OLD"), []byte("SENTINEL_NEW"), 1)
			defer clear(want)
			if !bytes.Equal(result, want) {
				t.Fatal("replacement did not preserve comments and canonical fields")
			}
		})
	}
}

// mustSpliceConnect parses content, splices in the owned entry for key, and
// returns the candidate bytes plus the original raw bytes for comparison.
func mustSpliceConnect(t *testing.T, content string, keyValue string) (raw, candidate []byte) {
	t.Helper()
	raw = []byte(content)
	root, err := parseYAML(raw)
	if err != nil {
		t.Fatalf("parseYAML() error = %v", err)
	}
	defer disposeNode(root)
	key := mustGatewayKey(t, keyValue)
	candidate, err = spliceYAMLConnect(root, raw, key)
	if err != nil {
		t.Fatalf("spliceYAMLConnect() error = %v", err)
	}
	return raw, candidate
}

func TestSpliceYAMLConnectProvidersAbsentNullEmptyNonEmpty(t *testing.T) {
	t.Parallel()

	t.Run("absent inserts a new providers block at end of document", func(t *testing.T) {
		raw, candidate := mustSpliceConnect(t, "model: sentinel\n", "SENTINEL_KEY_ABSENT")
		defer clear(candidate)
		if !bytes.HasPrefix(candidate, []byte("model: sentinel\n")) {
			t.Fatalf("unrelated prefix not preserved: %q", candidate)
		}
		if !bytes.Contains(candidate, []byte("providers:\n  w8ro.com:\n")) {
			t.Fatalf("owned block not inserted: %q", candidate)
		}
		roundTrip, err := parseYAML(candidate)
		if err != nil {
			t.Fatalf("candidate did not round-trip: %v", err)
		}
		disposeNode(roundTrip)
		_ = raw
	})

	t.Run("implicit-null providers (key with no value) is replaced with an owned block", func(t *testing.T) {
		// "providers:" with nothing after the colon and no more-indented
		// child line is YAML's implicit null — the parser resolves it to a
		// true nodeNull node directly.
		_, candidate := mustSpliceConnect(t, "model: sentinel\nproviders:\ntrailing: value\n", "SENTINEL_KEY_NULL")
		defer clear(candidate)
		want := "model: sentinel\nproviders:\n  w8ro.com:\n    api: \"http://127.0.0.1:8765/v1\"\n    api_key: \"SENTINEL_KEY_NULL\"\n    transport: \"chat_completions\"\ntrailing: value\n"
		if string(candidate) != want {
			t.Fatalf("candidate =\n%s\nwant =\n%s", candidate, want)
		}
	})

	// Accepted null shapes for the providers position are the bare (not
	// quoted, not folded/continued) YAML null literal in any case, and "~".
	// Each must splice identically to the implicit-null case above.
	for _, literal := range []string{"null", "Null", "NULL", "~"} {
		t.Run("explicit null literal '"+literal+"' is replaced with an owned block", func(t *testing.T) {
			content := "model: sentinel\nproviders: " + literal + "\ntrailing: value\n"
			_, candidate := mustSpliceConnect(t, content, "SENTINEL_KEY_NULL_LITERAL")
			defer clear(candidate)
			want := "model: sentinel\nproviders:\n  w8ro.com:\n    api: \"http://127.0.0.1:8765/v1\"\n    api_key: \"SENTINEL_KEY_NULL_LITERAL\"\n    transport: \"chat_completions\"\ntrailing: value\n"
			if string(candidate) != want {
				t.Fatalf("candidate =\n%s\nwant =\n%s", candidate, want)
			}
		})
	}

	t.Run("empty flow mapping is replaced with an owned block", func(t *testing.T) {
		_, candidate := mustSpliceConnect(t, "providers: {}\ntrailing: value\n", "SENTINEL_KEY_EMPTY")
		defer clear(candidate)
		want := "providers:\n  w8ro.com:\n    api: \"http://127.0.0.1:8765/v1\"\n    api_key: \"SENTINEL_KEY_EMPTY\"\n    transport: \"chat_completions\"\ntrailing: value\n"
		if string(candidate) != want {
			t.Fatalf("candidate =\n%s\nwant =\n%s", candidate, want)
		}
	})

	// A quoted "null" is the literal three-letter string, not the null
	// literal, and is a plain-mapping-shape violation for the providers
	// position (providers must be a mapping, not an arbitrary scalar) —
	// this is unchanged, pre-existing rejection behavior, not something
	// this fix narrows or widens.
	t.Run("quoted null string is a literal string, not the null literal, and stays unsupported", func(t *testing.T) {
		home := t.TempDir()
		path := writeHermesConfig(t, home, "config.yaml", "providers: \"null\"\n")
		before := mustReadFile(t, path)
		defer clear(before)
		adapter := mustAdapter(t, home)
		_, err := adapter.Inspect(context.Background())
		assertCode(t, err, CodeInvalid)
		after := mustReadFile(t, path)
		defer clear(after)
		if !bytes.Equal(before, after) {
			t.Fatal("quoted-null rejection mutated the config")
		}
	})

	t.Run("non-empty providers without owned entry inserts after the last sibling", func(t *testing.T) {
		content := "providers:\n  other:\n    api: \"https://sentinel.invalid/v1\"\n    api_key: \"SENTINEL_OTHER_KEY\"\ntrailing: value\n"
		_, candidate := mustSpliceConnect(t, content, "SENTINEL_KEY_INSERT")
		defer clear(candidate)
		for _, want := range []string{
			"other:",
			"SENTINEL_OTHER_KEY",
			"w8ro.com:",
			"SENTINEL_KEY_INSERT",
			"trailing: value",
		} {
			if !bytes.Contains(candidate, []byte(want)) {
				t.Fatalf("candidate lost %q: %q", want, candidate)
			}
		}
		otherIndex := bytes.Index(candidate, []byte("other:"))
		ownedIndex := bytes.Index(candidate, []byte("w8ro.com:"))
		trailingIndex := bytes.Index(candidate, []byte("trailing: value"))
		if !(otherIndex < ownedIndex && ownedIndex < trailingIndex) {
			t.Fatalf("insertion order wrong: other=%d owned=%d trailing=%d", otherIndex, ownedIndex, trailingIndex)
		}
	})
}

func TestSpliceYAMLConnectOwnedReplacePreservesSiblingsByteExact(t *testing.T) {
	t.Parallel()

	content := "providers:\n" +
		"  before:\n" +
		"    api: \"https://sentinel.invalid/v1\"\n" +
		"    api_key: \"SENTINEL_BEFORE_KEY\"\n" +
		"  w8ro.com:\n" +
		"    api: \"http://127.0.0.1:9999/v1\"\n" +
		"    api_key: \"SENTINEL_STALE_KEY\"\n" +
		"    transport: \"chat_completions\"\n" +
		"  after:\n" +
		"    api: \"https://sentinel.invalid/v2\"\n" +
		"    api_key: \"SENTINEL_AFTER_KEY\"\n"
	raw, candidate := mustSpliceConnect(t, content, "SENTINEL_FRESH_KEY")
	defer clear(candidate)

	if bytes.Contains(candidate, []byte("SENTINEL_STALE_KEY")) {
		t.Fatal("stale owned credential was not replaced")
	}
	for _, want := range []string{"SENTINEL_BEFORE_KEY", "SENTINEL_AFTER_KEY", "before:", "after:"} {
		if !bytes.Contains(candidate, []byte(want)) {
			t.Fatalf("sibling content lost: %q missing from %q", want, candidate)
		}
	}
	ownedIndex := bytes.Index(raw, []byte("  w8ro.com:"))
	afterIndex := bytes.Index(raw, []byte("  after:"))
	if ownedIndex < 0 || afterIndex <= ownedIndex {
		t.Fatal("fixture is missing the owned entry or following sibling")
	}
	beforeSpan := raw[:ownedIndex]
	if !bytes.HasPrefix(candidate, beforeSpan) {
		t.Fatal("bytes preceding the owned span were not preserved verbatim")
	}
	afterSpan := raw[afterIndex:]
	if !bytes.HasSuffix(candidate, afterSpan) {
		t.Fatal("bytes following the owned span were not preserved verbatim")
	}

	roundTrip, err := parseYAML(candidate)
	if err != nil {
		t.Fatalf("candidate did not round-trip: %v", err)
	}
	defer disposeNode(roundTrip)
	providers, ok := roundTrip.get("providers")
	if !ok || providers.kind != nodeMapping || len(providers.mapping) != 3 {
		t.Fatalf("providers after replace = %#v", providers)
	}
}

func mustSpliceDisconnect(t *testing.T, content string) (raw, candidate []byte) {
	t.Helper()
	raw = []byte(content)
	root, err := parseYAML(raw)
	if err != nil {
		t.Fatalf("parseYAML() error = %v", err)
	}
	defer disposeNode(root)
	candidate, err = spliceYAMLDisconnect(raw, root)
	if err != nil {
		t.Fatalf("spliceYAMLDisconnect() error = %v", err)
	}
	return raw, candidate
}

func TestSpliceYAMLDisconnectRemovesOwnedSpanOnly(t *testing.T) {
	t.Parallel()

	t.Run("owned among siblings removes only the owned span", func(t *testing.T) {
		content := "sentinel_root: preserve\nproviders:\n" +
			"  before:\n    api: \"https://sentinel.invalid/v1\"\n" +
			"  w8ro.com:\n    api: \"http://127.0.0.1:8765/v1\"\n    api_key: \"SENTINEL_REMOVE_ME\"\n" +
			"  after:\n    api: \"https://sentinel.invalid/v2\"\n"
		_, candidate := mustSpliceDisconnect(t, content)
		defer clear(candidate)
		if bytes.Contains(candidate, []byte("SENTINEL_REMOVE_ME")) || bytes.Contains(candidate, []byte("w8ro.com:")) {
			t.Fatal("owned entry was not removed")
		}
		for _, want := range []string{"sentinel_root: preserve", "before:", "after:"} {
			if !bytes.Contains(candidate, []byte(want)) {
				t.Fatalf("unrelated content lost: %q", want)
			}
		}
		roundTrip, err := parseYAML(candidate)
		if err != nil {
			t.Fatalf("candidate did not round-trip: %v", err)
		}
		disposeNode(roundTrip)
	})

	// When the owned entry is the sole providers child, removing just its
	// own span would leave an implicit-null "providers:" line — which is a
	// different accepted shape (absent-equivalent) than what the accepted
	// design specifies for this case. The whole providers block collapses
	// to an explicit "providers: {}" instead, using the root-level
	// "providers" entry's own span so the replacement is well-formed
	// regardless of what was nested under it.
	t.Run("owned is the sole entry collapses providers to an explicit empty mapping", func(t *testing.T) {
		content := "providers:\n  w8ro.com:\n    api: \"http://127.0.0.1:8765/v1\"\n    api_key: \"SENTINEL_SOLE\"\ntrailing: value\n"
		_, candidate := mustSpliceDisconnect(t, content)
		defer clear(candidate)
		want := "providers: {}\ntrailing: value\n"
		if string(candidate) != want {
			t.Fatalf("candidate = %q, want %q", candidate, want)
		}
		roundTrip, err := parseYAML(candidate)
		if err != nil {
			t.Fatalf("candidate did not round-trip: %v", err)
		}
		defer disposeNode(roundTrip)
		afterProviders, ok := roundTrip.get("providers")
		if !ok || afterProviders.kind != nodeMapping || len(afterProviders.mapping) != 0 {
			t.Fatalf("providers after sole removal = %#v", afterProviders)
		}
	})

	t.Run("sole-entry collapse preserves root-level adjacent comments outside the providers span", func(t *testing.T) {
		content := "# leading comment\n" +
			"providers:\n" +
			"  # comment describing the sole owned entry\n" +
			"  w8ro.com:\n" +
			"    api: \"http://127.0.0.1:8765/v1\"\n" +
			"    api_key: \"SENTINEL_SOLE_COMMENT\"\n" +
			"# trailing comment\n" +
			"trailing: value # trailing inline comment\n"
		_, candidate := mustSpliceDisconnect(t, content)
		defer clear(candidate)
		want := "# leading comment\n" +
			"providers: {}\n" +
			"# trailing comment\n" +
			"trailing: value # trailing inline comment\n"
		if string(candidate) != want {
			t.Fatalf("candidate = %q, want %q", candidate, want)
		}
		if bytes.Contains(candidate, []byte("SENTINEL_SOLE_COMMENT")) ||
			bytes.Contains(candidate, []byte("comment describing the sole owned entry")) {
			t.Fatal("collapsed providers block retained internal content that should have been discarded")
		}
	})

	t.Run("sole-entry collapse matches CRLF and preserves final-newline absence", func(t *testing.T) {
		content := "providers:\r\n  w8ro.com:\r\n    api: \"http://127.0.0.1:8765/v1\"\r\n    api_key: \"SENTINEL_CRLF_SOLE\"\r\ntrailing: value"
		raw, candidate := mustSpliceDisconnect(t, content)
		defer clear(candidate)
		if bytes.HasSuffix(raw, []byte("\n")) {
			t.Fatal("test fixture unexpectedly has a trailing newline")
		}
		want := "providers: {}\r\ntrailing: value"
		if string(candidate) != want {
			t.Fatalf("candidate = %q, want %q", candidate, want)
		}
	})
}

func TestSpliceYAMLPreservesCommentsBlankLinesAndLineEndings(t *testing.T) {
	t.Parallel()

	t.Run("adjacent comments and blank lines around owned entry", func(t *testing.T) {
		content := "model: sentinel # inline comment\n\n" +
			"# section comment\n" +
			"providers:\n" +
			"  # sibling comment\n" +
			"  other:\n" +
			"    api: \"https://sentinel.invalid/v1\" # trailing comment\n\n" +
			"  w8ro.com:\n" +
			"    api: \"http://127.0.0.1:9999/v1\"\n" +
			"\n" +
			"trailing: value # final comment\n"
		_, candidate := mustSpliceConnect(t, content, "SENTINEL_COMMENT_KEY")
		defer clear(candidate)
		for _, want := range []string{
			"model: sentinel # inline comment",
			"# section comment",
			"  # sibling comment",
			"api: \"https://sentinel.invalid/v1\" # trailing comment",
			"trailing: value # final comment",
		} {
			if !bytes.Contains(candidate, []byte(want)) {
				t.Fatalf("comment/blank-line content lost: %q not in %q", want, candidate)
			}
		}
		roundTrip, err := parseYAML(candidate)
		if err != nil {
			t.Fatalf("candidate did not round-trip: %v", err)
		}
		disposeNode(roundTrip)
	})

	t.Run("CRLF line endings are preserved and matched for inserted text", func(t *testing.T) {
		content := "model: sentinel\r\nproviders:\r\n  other:\r\n    api: \"https://sentinel.invalid/v1\"\r\ntrailing: value\r\n"
		_, candidate := mustSpliceConnect(t, content, "SENTINEL_CRLF_KEY")
		defer clear(candidate)
		if bytes.Contains(candidate, []byte("\n")) && !bytes.Contains(candidate, []byte("\r\n")) {
			t.Fatal("candidate mixed newline styles unexpectedly")
		}
		for _, line := range bytes.Split(candidate, []byte("\n")) {
			trimmed := bytes.TrimSuffix(line, []byte("\r"))
			if len(trimmed) == len(line) && len(line) != 0 {
				t.Fatalf("line missing CR terminator: %q", line)
			}
			_ = trimmed
		}
		if !bytes.HasPrefix(candidate, []byte("model: sentinel\r\n")) {
			t.Fatalf("unrelated CRLF prefix not preserved: %q", candidate)
		}
		roundTrip, err := parseYAML(candidate)
		if err != nil {
			t.Fatalf("candidate did not round-trip: %v", err)
		}
		disposeNode(roundTrip)
	})

	t.Run("final newline presence is preserved when absent providers is inserted", func(t *testing.T) {
		content := "model: sentinel"
		raw, candidate := mustSpliceConnect(t, content, "SENTINEL_NO_FINAL_NEWLINE")
		defer clear(candidate)
		if bytes.HasSuffix(raw, []byte("\n")) {
			t.Fatal("test fixture unexpectedly has a trailing newline")
		}
		if bytes.HasSuffix(candidate, []byte("\n")) {
			t.Fatalf("candidate gained a trailing newline the source did not have: %q", candidate)
		}
	})

	t.Run("final newline presence is preserved when it is present", func(t *testing.T) {
		content := "model: sentinel\n"
		_, candidate := mustSpliceConnect(t, content, "SENTINEL_FINAL_NEWLINE")
		defer clear(candidate)
		if !bytes.HasSuffix(candidate, []byte("\n")) {
			t.Fatalf("candidate lost the source's trailing newline: %q", candidate)
		}
	})
}

// TestApplyYAMLOwnedEntryStrictRejectionNoMutation proves that even though
// sibling providers entries are opaque under Option A, the owned w8ro.com
// entry itself is still strict-parsed: malformed/unsupported syntax there
// fails the whole Apply closed with no mutation, exactly like before.
func TestApplyYAMLOwnedEntryStrictRejectionNoMutation(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml", "providers:\n  w8ro.com: &anchor\n    api: http://127.0.0.1:8765/v1\n")
	before := mustReadFile(t, path)
	defer clear(before)
	adapter := mustAdapter(t, home)

	ctx := context.Background()
	_, err := adapter.Inspect(ctx)
	assertCode(t, err, CodeUnsupported)

	after := mustReadFile(t, path)
	defer clear(after)
	if !bytes.Equal(before, after) {
		t.Fatal("owned-entry strict rejection mutated the config")
	}
}

// TestApplyYAMLUndecodableSiblingKeyFailsClosedNoMutation proves a malformed
// sibling key still fails the whole document closed at Apply time (keys are
// never opaque, only sibling values are), with no partial mutation and no
// sentinel leakage in the error.
func TestApplyYAMLUndecodableSiblingKeyFailsClosedNoMutation(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml",
		"providers:\n  w8ro.com:\n    api: http://127.0.0.1:8765/v1\n  &badanchor: value\n")
	before := mustReadFile(t, path)
	defer clear(before)
	adapter := mustAdapter(t, home)

	_, err := adapter.Inspect(context.Background())
	assertCode(t, err, CodeUnsupported)

	after := mustReadFile(t, path)
	defer clear(after)
	if !bytes.Equal(before, after) {
		t.Fatal("undecodable sibling key rejection mutated the config")
	}
}

// TestApplyYAMLSiblingSecretSentinelNeverLeaksOnError extends the existing
// secret-safety coverage to the splice path specifically: a sibling
// provider's credential-shaped value must never appear in an Apply error
// even when the same document is rejected for an unrelated reason (owned
// entry strict-parse failure).
func TestApplyYAMLSiblingSecretSentinelNeverLeaksOnError(t *testing.T) {
	t.Parallel()

	const secret = "SENTINEL_SIBLING_MUST_NOT_LEAK_ANYWHERE"
	home := t.TempDir()
	path := writeHermesConfig(t, home, "config.yaml",
		"providers:\n  sibling:\n    api_key: \""+secret+"\"\n  w8ro.com: &anchor\n    api: http://127.0.0.1:8765/v1\n")
	adapter := mustAdapter(t, home)

	_, err := adapter.Inspect(context.Background())
	assertCode(t, err, CodeUnsupported)
	if strings.Contains(errString(err), secret) {
		t.Fatal("sibling secret sentinel leaked into Apply/Inspect error")
	}

	raw := mustReadFile(t, path)
	defer clear(raw)
	if !bytes.Contains(raw, []byte(secret)) {
		t.Fatal("test fixture lost its own sentinel before assertion")
	}
}

func TestSpliceYAMLByteExactPreservationWithMultilineDoubleQuotedAndBlockScalars(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		nl   string
	}{
		{"LF", "\n"},
		{"CRLF", "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nl := tc.nl

			opaqueHeader := "system_prompt: \"You are Hermes Agent." + nl +
				"  You are an AI assistant configured by the user." + nl +
				"  Use available tools.\"" + nl
			blockScalarHeader := "notes: |" + nl +
				"  line one with \"quotes\"" + nl +
				"  line two" + nl
			siblingHeader := "providers:" + nl +
				"  sibling:" + nl +
				"    notes: \"first line" + nl +
				"      second line\"" + nl

			// 1. spliceYAMLConnect
			t.Run("spliceYAMLConnect", func(t *testing.T) {
				content := opaqueHeader + blockScalarHeader + siblingHeader
				_, candidate := mustSpliceConnect(t, content, "SENTINEL_APPLY_KEY")
				defer clear(candidate)

				wantCandidate := opaqueHeader + blockScalarHeader + siblingHeader +
					"  w8ro.com:" + nl +
					"    api: \"http://127.0.0.1:8765/v1\"" + nl +
					"    api_key: \"SENTINEL_APPLY_KEY\"" + nl +
					"    transport: \"chat_completions\"" + nl

				if !bytes.Equal(candidate, []byte(wantCandidate)) {
					t.Fatalf("candidate mismatch for %s:\ngot:\n%s\nwant:\n%s", tc.name, candidate, wantCandidate)
				}
				// Outside-mutation check: everything before the w8ro.com insertion is byte-exact
				insertionPrefix := []byte(content)
				if !bytes.Equal(candidate[:len(insertionPrefix)], insertionPrefix) {
					t.Fatalf("outside-mutation prefix altered in %s spliceYAMLConnect", tc.name)
				}

				roundTrip, err := parseYAML(candidate)
				if err != nil {
					t.Fatalf("candidate did not round-trip: %v", err)
				}
				disposeNode(roundTrip)
			})

			// 2. spliceYAMLDisconnect
			t.Run("spliceYAMLDisconnect", func(t *testing.T) {
				ownedBlock := "  w8ro.com:" + nl +
					"    api: \"http://127.0.0.1:8765/v1\"" + nl +
					"    api_key: \"SENTINEL_APPLY_KEY\"" + nl +
					"    transport: \"chat_completions\"" + nl
				content := opaqueHeader + blockScalarHeader + siblingHeader + ownedBlock
				_, candidate := mustSpliceDisconnect(t, content)
				defer clear(candidate)

				wantCandidate := opaqueHeader + blockScalarHeader + siblingHeader
				if !bytes.Equal(candidate, []byte(wantCandidate)) {
					t.Fatalf("disconnect candidate mismatch for %s:\ngot:\n%s\nwant:\n%s", tc.name, candidate, wantCandidate)
				}
				// Outside-mutation check: outside the removed owned block, everything is byte-exact
				prefix := []byte(opaqueHeader + blockScalarHeader + siblingHeader)
				if !bytes.Equal(candidate[:len(prefix)], prefix) {
					t.Fatalf("outside-mutation prefix altered in %s spliceYAMLDisconnect", tc.name)
				}

				roundTrip, err := parseYAML(candidate)
				if err != nil {
					t.Fatalf("candidate did not round-trip: %v", err)
				}
				disposeNode(roundTrip)
			})

			// 3. Full Inspect -> Plan -> Apply lifecycle (Connect then Disconnect)
			t.Run("full_Inspect_Plan_Apply_lifecycle", func(t *testing.T) {
				home := t.TempDir()
				content := opaqueHeader + blockScalarHeader + siblingHeader
				path := writeHermesConfig(t, home, "config.yaml", content)
				adapter := mustAdapter(t, home)

				// Step A: Inspect absent
				inspectRes, err := adapter.Inspect(context.Background())
				if err != nil {
					t.Fatalf("Inspect failed: %v", err)
				}
				snap, ok := inspectRes.Snapshot()
				if !ok || snap.EndpointVisibility != EndpointAbsent {
					t.Fatalf("expected EndpointAbsent, got %v (ok=%v)", snap.EndpointVisibility, ok)
				}

				// Step B: Plan and Apply Connect
				key := mustGatewayKey(t, "SENTINEL_LIFECYCLE_KEY")
				planRes, err := adapter.Plan(inspectRes, DesiredConnected)
				if err != nil {
					t.Fatalf("Plan failed: %v", err)
				}

				coordinator := &fakePlatformKeyCoordinator{key: key, adapter: adapter}
				applyRes, err := adapter.Apply(context.Background(), planRes, coordinator)
				if err != nil {
					t.Fatalf("Apply failed: %v", err)
				}
				if applyRes.Status != ApplyChanged {
					t.Fatalf("expected ApplyChanged, got %v", applyRes.Status)
				}

				after := mustReadFile(t, path)
				defer clear(after)

				wantConnected := opaqueHeader + blockScalarHeader + siblingHeader +
					"  w8ro.com:" + nl +
					"    api: \"http://127.0.0.1:8765/v1\"" + nl +
					"    api_key: \"SENTINEL_LIFECYCLE_KEY\"" + nl +
					"    transport: \"chat_completions\"" + nl
				if !bytes.Equal(after, []byte(wantConnected)) {
					t.Fatalf("Inspect/Plan/Apply connect exact bytes mismatch for %s:\ngot:\n%s\nwant:\n%s", tc.name, after, wantConnected)
				}

				// Step C: Plan and Apply Disconnect
				inspectRes2, err := adapter.Inspect(context.Background())
				if err != nil {
					t.Fatalf("Inspect after connect failed: %v", err)
				}
				planRes2, err := adapter.Plan(inspectRes2, DesiredDisconnected)
				if err != nil {
					t.Fatalf("Plan disconnect failed: %v", err)
				}
				applyRes2, err := adapter.Apply(context.Background(), planRes2, coordinator)
				if err != nil {
					t.Fatalf("Apply disconnect failed: %v", err)
				}
				if applyRes2.Status != ApplyChanged {
					t.Fatalf("expected ApplyChanged on disconnect, got %v", applyRes2.Status)
				}

				afterDisconnected := mustReadFile(t, path)
				defer clear(afterDisconnected)
				if !bytes.Equal(afterDisconnected, []byte(content)) {
					t.Fatalf("Inspect/Plan/Apply disconnect did not restore exact original bytes for %s:\ngot:\n%s\nwant:\n%s", tc.name, afterDisconnected, content)
				}
			})
		})
	}
}
