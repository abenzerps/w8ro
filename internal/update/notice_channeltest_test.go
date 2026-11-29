//go:build channeltest

package update

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/version"
)

func noticeRootForFixture(t *testing.T, f *updateFixture) string {
	t.Helper()
	root := filepath.Join(f.u.Home, ".w8ro")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

type recordedRequests struct {
	mu       sync.Mutex
	requests []*http.Request
}

func (recorded *recordedRequests) record(request *http.Request) {
	recorded.mu.Lock()
	defer recorded.mu.Unlock()
	recorded.requests = append(recorded.requests, request.Clone(context.Background()))
}

func (recorded *recordedRequests) snapshot() []*http.Request {
	recorded.mu.Lock()
	defer recorded.mu.Unlock()
	return append([]*http.Request(nil), recorded.requests...)
}

func recordChannelRequests(f *updateFixture) *recordedRequests {
	recorded := &recordedRequests{}
	f.request = recorded.record
	return recorded
}

func serveChannel(t *testing.T, f *updateFixture, raw []byte) {
	t.Helper()
	f.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/channel/"+Channel()+".json" {
			return false
		}
		_, _ = w.Write(raw)
		return true
	}
}

func TestRefreshChannelWritesVerifiedChannel(t *testing.T) {
	f := newUpdateFixture(t)
	root := noticeRootForFixture(t, f)
	recorded := recordChannelRequests(f)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if next := f.u.RefreshChannel(ctx); next != NotificationInterval {
		t.Fatalf("next = %s", next)
	}
	stored, err := os.ReadFile(filepath.Join(root, "product-channel-"+Channel()+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, f.raw) {
		t.Fatal("verified canonical bytes not stored")
	}
	floor, err := ReadFloor(ctx, f.u.Home, Channel())
	if err != nil || floor == (productchannel.Floor{}) {
		t.Fatalf("floor = %#v err = %v", floor, err)
	}
	state := readCheckState(ctx, f.u.Home, Channel())
	if !state.known || !state.checkedAt.Equal(fixtureNow) {
		t.Fatalf("state = %#v", state)
	}
	requests := recorded.snapshot()
	if len(requests) != 1 {
		t.Fatalf("requests = %d", len(requests))
	}
	request := requests[0]
	if request.Method != http.MethodGet || "https://"+request.Host+request.URL.RequestURI() != Endpoint() ||
		request.URL.RequestURI() != "/channel/"+Channel()+".json" || request.URL.RawQuery != "" {
		t.Fatalf("request = %s %q", request.Method, request.URL.String())
	}
	wantUserAgent := "w8ro/" + f.u.Version + " (" + f.u.Platform + "; update)"
	if request.Header.Get("User-Agent") != wantUserAgent {
		t.Fatalf("user-agent = %q", request.Header.Get("User-Agent"))
	}
	if request.Header.Get("Accept-Encoding") != "identity" {
		t.Fatalf("accept-encoding = %q", request.Header.Get("Accept-Encoding"))
	}
	if len(request.Header) != 2 {
		t.Fatalf("headers = %#v", request.Header)
	}
	for _, name := range []string{"Cookie", "Authorization", "Proxy-Authorization"} {
		if request.Header.Get(name) != "" {
			t.Fatalf("credential header %q present", name)
		}
	}
	// The recorded attempt suppresses an immediate second request.
	if next := f.u.RefreshChannel(ctx); next != NotificationInterval {
		t.Fatalf("second next = %s", next)
	}
	if len(recorded.snapshot()) != 1 {
		t.Fatal("immediate restart issued a second request")
	}
}

func TestRefreshChannelSilentFailuresKeepFloor(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*productchannel.SigningInput)
		respond func(t *testing.T, f *updateFixture, w http.ResponseWriter, r *http.Request) bool
	}{
		{
			name: "unavailable",
			respond: func(_ *testing.T, _ *updateFixture, w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/channel/"+Channel()+".json" {
					return false
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			},
		},
		{
			name: "invalid",
			respond: func(_ *testing.T, _ *updateFixture, w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/channel/"+Channel()+".json" {
					return false
				}
				_, _ = w.Write([]byte("SENTINEL INVALID CHANNEL"))
				return true
			},
		},
		{
			name: "expired",
			mutate: func(input *productchannel.SigningInput) {
				input.Issued = 1
				input.Expires = 2
			},
		},
		{
			name: "clock skew",
			mutate: func(input *productchannel.SigningInput) {
				input.Issued = fixtureNow.Add(301 * time.Second).Unix()
				input.Expires = input.Issued + 3600
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newUpdateFixture(t)
			noticeRootForFixture(t, f)
			if test.mutate != nil {
				raw := signedChannel(t, f.server.URL, f.artifact, test.mutate)
				serveChannel(t, f, raw)
			} else {
				respond := test.respond
				f.respond = func(w http.ResponseWriter, r *http.Request) bool {
					return respond(t, f, w, r)
				}
			}
			ctx := context.Background()
			if next := f.u.RefreshChannel(ctx); next != NotificationInterval {
				t.Fatalf("next = %s", next)
			}
			if _, err := os.Lstat(filepath.Join(f.u.Home, ".w8ro", "product-channel-"+Channel()+".json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("channel written on failure: %v", err)
			}
			floor, err := ReadFloor(ctx, f.u.Home, Channel())
			if err != nil || floor != (productchannel.Floor{}) {
				t.Fatalf("floor = %#v err = %v", floor, err)
			}
			state := readCheckState(ctx, f.u.Home, Channel())
			if !state.known || !state.checkedAt.Equal(fixtureNow) {
				t.Fatalf("failed attempt was not recorded: %#v", state)
			}
			// The failed attempt still suppresses a second request.
			if next := f.u.RefreshChannel(ctx); next != NotificationInterval {
				t.Fatalf("next = %s", next)
			}
		})
	}
}

func TestRefreshChannelDevelopmentBuildIssuesNoRequest(t *testing.T) {
	f := newUpdateFixture(t)
	noticeRootForFixture(t, f)
	recorded := recordChannelRequests(f)
	updater := f.u
	updater.Version = version.DevelopmentVersion
	if next := updater.RefreshChannel(context.Background()); next != NotificationInterval {
		t.Fatalf("next = %s", next)
	}
	if len(recorded.snapshot()) != 0 {
		t.Fatal("development build issued a request")
	}
	state := readCheckState(context.Background(), f.u.Home, Channel())
	if state.known {
		t.Fatal("development build recorded an attempt")
	}
}

func TestRefreshChannelKeepsHigherPersistedFloor(t *testing.T) {
	f := newUpdateFixture(t)
	root := noticeRootForFixture(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	channel, rejected := productchannel.Verify(f.raw, Channel(), productchannel.Floor{}, fixtureNow, productchannel.PinnedKeys())
	if rejected != "" {
		t.Fatal(rejected)
	}
	if err := SaveChannel(ctx, f.u.Home, Channel(), channel, f.u.Now); err != nil {
		t.Fatal(err)
	}
	lower := signedChannel(t, f.server.URL, f.artifact, func(input *productchannel.SigningInput) {
		input.Sequence = 9
	})
	serveChannel(t, f, lower)
	if next := f.u.RefreshChannel(ctx); next != NotificationInterval {
		t.Fatalf("next = %s", next)
	}
	stored, err := os.ReadFile(filepath.Join(root, "product-channel-"+Channel()+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, f.raw) {
		t.Fatal("stale channel lowered the persisted floor")
	}
	state := readCheckState(ctx, f.u.Home, Channel())
	if !state.known {
		t.Fatal("attempt not recorded")
	}
}

func TestRefreshChannelConcurrentWritersKeepHighestSequence(t *testing.T) {
	f := newUpdateFixture(t)
	root := noticeRootForFixture(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	lower := signedChannel(t, f.server.URL, f.artifact, func(input *productchannel.SigningInput) {
		input.Sequence = 20
		input.Version = "v1.6.0"
		input.DarwinARM64.URL = f.server.URL + "/v1.6.0/w8ro"
		input.LinuxAMD64.URL = f.server.URL + "/v1.6.0/w8ro"
	})
	higher := signedChannel(t, f.server.URL, f.artifact, func(input *productchannel.SigningInput) {
		input.Sequence = 21
		input.Version = "v1.7.0"
		input.DarwinARM64.URL = f.server.URL + "/v1.7.0/w8ro"
		input.LinuxAMD64.URL = f.server.URL + "/v1.7.0/w8ro"
	})
	serveChannel(t, f, lower)
	higherChannel, rejected := productchannel.Verify(higher, Channel(), productchannel.Floor{}, fixtureNow, productchannel.PinnedKeys())
	if rejected != "" {
		t.Fatal(rejected)
	}
	var wait sync.WaitGroup
	wait.Add(2)
	go func() {
		defer wait.Done()
		f.u.RefreshChannel(ctx)
	}()
	go func() {
		defer wait.Done()
		if err := SaveChannel(ctx, f.u.Home, Channel(), higherChannel, f.u.Now); err != nil {
			t.Errorf("higher writer: %v", err)
		}
	}()
	wait.Wait()
	stored, err := os.ReadFile(filepath.Join(root, "product-channel-"+Channel()+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, higher) {
		t.Fatal("concurrent writers did not keep the highest sequence")
	}
	floor, err := ReadFloor(ctx, f.u.Home, Channel())
	if err != nil || floor != higherChannel.Floor() {
		t.Fatalf("floor = %#v err = %v", floor, err)
	}
	// A later cycle still works even though the stamp and channel differ.
	if err := os.Remove(filepath.Join(root, "product-channel-check.json")); err != nil {
		t.Fatal(err)
	}
	next := signedChannel(t, f.server.URL, f.artifact, func(input *productchannel.SigningInput) {
		input.Sequence = 22
		input.Version = "v1.8.0"
		input.DarwinARM64.URL = f.server.URL + "/v1.8.0/w8ro"
		input.LinuxAMD64.URL = f.server.URL + "/v1.8.0/w8ro"
	})
	serveChannel(t, f, next)
	if duration := f.u.RefreshChannel(ctx); duration != NotificationInterval {
		t.Fatalf("next = %s", duration)
	}
	stored, err = os.ReadFile(filepath.Join(root, "product-channel-"+Channel()+".json"))
	if err != nil || !bytes.Equal(stored, next) {
		t.Fatalf("later cycle did not converge: %v", err)
	}
}

func TestReadNoticeStatus(t *testing.T) {
	f := newUpdateFixture(t)
	noticeRootForFixture(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	channel, rejected := productchannel.Verify(f.raw, Channel(), productchannel.Floor{}, fixtureNow, productchannel.PinnedKeys())
	if rejected != "" {
		t.Fatal(rejected)
	}
	if err := SaveChannel(ctx, f.u.Home, Channel(), channel, f.u.Now); err != nil {
		t.Fatal(err)
	}
	platform := strings.ReplaceAll(f.u.Platform, "/", "-")
	artifact, ok := channel.Artifact(platform)
	if !ok {
		t.Fatalf("no artifact for %q", platform)
	}
	now := func() time.Time { return fixtureNow }
	different := [32]byte{1}
	if notice := ReadNotice(ctx, f.u.Home, Channel(), f.u.Platform, "v1.4.2", different, now); notice.Status != NoticeAvailable || notice.Version != "v1.5.0" {
		t.Fatalf("available notice = %#v", notice)
	}
	if notice := ReadNotice(ctx, f.u.Home, Channel(), f.u.Platform, "v1.4.2", artifact.SHA256, now); notice.Status != NoticeUpToDate {
		t.Fatalf("up-to-date notice = %#v", notice)
	}
	if notice := ReadNotice(ctx, f.u.Home, Channel(), f.u.Platform, "v1.6.0", different, now); notice.Status != NoticeUpToDate {
		t.Fatalf("newer installed notice = %#v", notice)
	}
	if notice := ReadNotice(ctx, f.u.Home, Channel(), f.u.Platform, version.DevelopmentVersion, different, now); notice.Status != NoticeUnknown {
		t.Fatalf("development notice = %#v", notice)
	}
	expired := func() time.Time { return fixtureNow.Add(48 * time.Hour) }
	if notice := ReadNotice(ctx, f.u.Home, Channel(), f.u.Platform, "v1.4.2", different, expired); notice.Status != NoticeUnknown {
		t.Fatalf("expired notice = %#v", notice)
	}
}
