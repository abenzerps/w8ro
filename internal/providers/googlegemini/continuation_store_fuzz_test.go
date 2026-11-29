package googlegemini

import (
	"bytes"
	"testing"
	"time"
)

func FuzzContinuationStore(f *testing.F) {
	f.Add("call00000000000000000000000000000000", []byte(`"signature"`), []byte{1})
	f.Add("callshort", []byte(`"signature"`), []byte{0})
	f.Add("call0000000000000000000000000000000G", []byte(`"signature"`), []byte{2})
	f.Add("call000000000000000000000000000000000", []byte(`"signature"`), []byte{4})
	f.Add("callffffffffffffffffffffffffffffffff", []byte(`"escaped\\u0020signature"`), []byte{5})
	f.Add("callFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF", []byte(`"signature"`), []byte{6})
	f.Add("call_00000000000000000000000000000000", []byte(`"signature"`), []byte{8})
	f.Add("call00000000000000000000000000000000", []byte{}, []byte{9})
	f.Add("call00000000000000000000000000000000", []byte(`"`), []byte{7})
	f.Add("", bytes.Repeat([]byte{'x'}, maxContinuationSignatureBytes+1), []byte{3})
	f.Fuzz(func(t *testing.T, candidateID string, signature []byte, entropySeed []byte) {
		if len(signature) > maxContinuationSignatureBytes+1 {
			signature = signature[:maxContinuationSignatureBytes+1]
		}
		seed := byte(0)
		if len(entropySeed) > 0 {
			seed = entropySeed[0]
		}
		entropy := bytes.NewReader(bytes.Repeat([]byte{seed}, toolCallIDRandomBytes*(toolCallIDAttempts+1)))
		store, err := newSignatureStore(func() time.Time { return executionTestNow }, entropy)
		if err != nil {
			t.Fatal(err)
		}
		binding := continuationTestBinding(t)
		first, firstErr := store.putBatch([]continuationPut{{
			binding: binding, name: "tool", arguments: []byte(`{}`), signature: signature,
		}})
		if firstErr == nil {
			if len(first) != 1 || !validPublicToolCallID(first[0]) {
				t.Fatal("store returned an invalid public tool-call ID")
			}
			_, _ = store.putBatch([]continuationPut{{
				binding: binding, name: "tool", arguments: []byte(`{}`), signature: signature,
			}})
		}
		firstParse := validPublicToolCallID(candidateID)
		secondParse := validPublicToolCallID(candidateID)
		if firstParse != secondParse {
			t.Fatal("public tool-call ID parser is not deterministic")
		}
		store.reset()
	})
}
