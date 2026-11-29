package googlegemini

import (
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/core/accounts"
)

func TestPreferredAccountReadsIdentityWithoutRefreshingHints(t *testing.T) {
	clock := &continuationTestClock{now: executionTestNow}
	store, err := newSignatureStore(clock.read, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.reset()
	a := continuationTestBinding(t)
	b := a
	b.accountID, _ = accounts.ParseAccountID("sentinel-other-account")
	ids, err := store.putBatch([]continuationPut{
		{binding: a, name: "lookup", arguments: []byte(`{}`), signature: []byte(`"SENTINEL_SIGNATURE_A"`)},
		{binding: a, name: "lookup", arguments: []byte(`{}`)},
		{binding: b, name: "lookup", arguments: []byte(`{}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	before := make([]string, 0)
	for entry := store.lru.Front(); entry != nil; entry = entry.Next() {
		before = append(before, entry.Value.(string))
	}
	timestamp := store.records[ids[0]].lastUsed
	clock.advance(time.Hour)
	for _, test := range []struct {
		name  string
		ids   []string
		want  accounts.AccountID
		found bool
	}{
		{"one", []string{ids[0]}, a.accountID, true},
		{"same", ids[:2], a.accountID, true},
		{"partial", []string{"invalid", "call00000000000000000000000000000000", ids[0]}, a.accountID, true},
		{"conflict", []string{ids[0], ids[2]}, accounts.AccountID{}, false},
		{"missing", []string{"invalid"}, accounts.AccountID{}, false},
		{"empty", nil, accounts.AccountID{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, found := store.preferredAccount(test.ids)
			if got != test.want || found != test.found {
				t.Fatalf("preference=%s/%v", got, found)
			}
		})
	}
	after := make([]string, 0)
	for entry := store.lru.Front(); entry != nil; entry = entry.Next() {
		after = append(after, entry.Value.(string))
	}
	if !reflect.DeepEqual(before, after) || store.records[ids[0]].lastUsed != timestamp {
		t.Fatal("preference refreshed LRU/TTL")
	}
	clock.advance(23 * time.Hour)
	if _, found := store.preferredAccount(ids); found {
		t.Fatal("expired record produced preference")
	}
	if len(store.records) != 3 {
		t.Fatal("read query mutated expired records")
	}
	provider, _ := accounts.ParseProviderID(providerIDValue)
	executor := &Executor{continuations: store}
	other, _ := accounts.ParseProviderID("other-provider")
	if _, found := executor.PreferredAccount(other, ids); found {
		t.Fatal("cross-provider preference")
	}
	clock.now = time.Time{}
	if _, found := executor.PreferredAccount(provider, ids); found {
		t.Fatal("invalid clock produced preference")
	}
	var absent *Executor
	if _, found := absent.PreferredAccount(provider, ids); found {
		t.Fatal("nil executor produced preference")
	}
}

func TestPreferredAccountConcurrentReadsAndEvictions(t *testing.T) {
	store, err := newSignatureStore(func() time.Time { return executionTestNow }, &incrementingEntropy{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.reset()
	binding := continuationTestBinding(t)
	seed, err := store.putBatch([]continuationPut{{binding: binding, name: "lookup", arguments: []byte(`{}`)}})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 600 {
				if _, err := store.putBatch([]continuationPut{{binding: binding, name: "lookup", arguments: []byte(`{}`)}}); err != nil {
					t.Error(err)
					return
				}
				got, found := store.preferredAccount(seed)
				if found && got != binding.accountID {
					t.Error("wrong source account")
				}
			}
		})
	}
	wg.Wait()
	if _, found := store.preferredAccount(seed); found {
		t.Fatal("evicted hint produced preference")
	}
}
