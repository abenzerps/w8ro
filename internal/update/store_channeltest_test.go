//go:build channeltest

package update

import (
	"bytes"
	"context"
	"github.com/abenzerps/w8ro/internal/lifecycle"
	"github.com/abenzerps/w8ro/internal/localfs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/productchannel"
)

func TestFloorPersistence(t *testing.T) {
	f := newUpdateFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	channel, rejected := productchannel.Verify(f.raw, Channel(), productchannel.Floor{}, fixtureNow, productchannel.PinnedKeys())
	if rejected != "" {
		t.Fatal(rejected)
	}
	if err := SaveChannel(ctx, f.u.Home, Channel(), channel, f.u.Now); err != nil {
		t.Fatal(err)
	}
	floor, err := ReadFloor(ctx, f.u.Home, Channel())
	if err != nil || floor != channel.Floor() {
		t.Fatal("floor lost", err)
	}
	for _, test := range []struct {
		name     string
		mutate   func(*productchannel.SigningInput)
		accepted bool
	}{
		{"same", func(*productchannel.SigningInput) {}, true},
		{"lower sequence", func(i *productchannel.SigningInput) { i.Sequence = 9 }, false},
		{"same different", func(i *productchannel.SigningInput) { i.Notices = []string{"SENTINEL NOTICE"} }, false},
		{"higher older", func(i *productchannel.SigningInput) {
			i.Sequence = 11
			i.Version = "v1.4.0"
			i.DarwinARM64.URL = "https://localhost/v1.4.0/w8ro"
			i.LinuxAMD64.URL = i.DarwinARM64.URL
		}, false},
		{"higher", func(i *productchannel.SigningInput) { i.Sequence = 11 }, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := signedChannel(t, f.server.URL, f.artifact, test.mutate)
			candidate, rej := productchannel.Verify(raw, Channel(), productchannel.Floor{}, fixtureNow, productchannel.PinnedKeys())
			if rej != "" {
				t.Fatal(rej)
			}
			err := SaveChannel(ctx, f.u.Home, Channel(), candidate, f.u.Now)
			if (err == nil) != test.accepted {
				t.Fatal(err)
			}
			if !test.accepted {
				stored, _ := os.ReadFile(filepath.Join(f.u.Home, ".w8ro/product-channel-"+Channel()+".json"))
				if !bytes.Equal(stored, f.raw) {
					t.Fatal("stale write lowered baseline")
				}
			}
		})
	}
}
func TestExpiredAndCorruptStore(t *testing.T) {
	f := newUpdateFixture(t)
	root := filepath.Join(f.u.Home, ".w8ro")
	os.Mkdir(root, 0700)
	path := filepath.Join(root, "product-channel-"+Channel()+".json")
	old := signedChannel(t, f.server.URL, f.artifact, func(i *productchannel.SigningInput) { i.Issued = 1; i.Expires = 2 })
	os.WriteFile(path, old, 0600)
	floor, err := ReadFloor(context.Background(), f.u.Home, Channel())
	if err != nil || floor == (productchannel.Floor{}) {
		t.Fatal("expired floor reset", err)
	}
	for _, raw := range [][]byte{[]byte("CORRUPT SENTINEL"), make([]byte, 16385)} {
		os.WriteFile(path, raw, 0600)
		before, _ := os.ReadFile(path)
		if _, err := ReadFloor(context.Background(), f.u.Home, Channel()); ErrorCode(err) != "channel_invalid" {
			t.Fatal(err)
		}
		after, _ := os.ReadFile(path)
		if !bytes.Equal(before, after) {
			t.Fatal("corrupt store repaired")
		}
	}
	os.Remove(path)
	os.Symlink("missing", path)
	if _, err := ReadFloor(context.Background(), f.u.Home, Channel()); ErrorCode(err) != "permission_denied" {
		t.Fatal(err)
	}
}
func TestConcurrentFloorAdvance(t *testing.T) {
	f := newUpdateFixture(t)
	f.service.onStop = func() {
		raw := signedChannel(t, f.server.URL, f.artifact, func(i *productchannel.SigningInput) { i.Sequence = 11 })
		channel, rejected := productchannel.Verify(raw, Channel(), productchannel.Floor{}, fixtureNow, productchannel.PinnedKeys())
		if rejected != "" {
			t.Fatal(rejected)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := SaveChannel(ctx, f.u.Home, Channel(), channel, f.u.Now); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.u.Update(context.Background(), false); ErrorCode(err) != "channel_invalid" {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.path("w8ro"))
	if !bytes.Equal(got, f.artifact) {
		t.Fatal("stale write reverted committed binary")
	}
}
func TestStoreLockOrder(t *testing.T) {
	f := newUpdateFixture(t)
	held := make(chan *localfs.LockLease, 1)
	committed := make(chan struct{}, 1)
	f.service.onStop = func() {
		entry, _ := channelEntry(f.u.Home, Channel())
		lease, err := entry.TryLock(context.Background())
		if err != nil {
			t.Error("Replace held state lock", err)
		}
		held <- lease
	}
	f.u.Emit = func(event lifecycle.Event) {
		if strings.HasPrefix(event.Text, "Replaced binary") {
			committed <- struct{}{}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- f.u.Update(ctx, false) }()
	var stateLease *localfs.LockLease
	select {
	case stateLease = <-held:
	case err := <-result:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("no replacement")
	}
	if stateLease == nil {
		t.Fatal("state lock unavailable")
	}
	defer stateLease.Close()
	select {
	case <-committed:
	case err := <-result:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("no commit")
	}
	second, err := lifecycle.Acquire(context.Background(), f.u.Home)
	if second != nil {
		second.Close()
	}
	if lifecycle.ErrorCode(err) != "busy" {
		t.Fatal("lifecycle lease released before state write", err)
	}
	stateLease.Close()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("metadata did not finish")
	}
}
