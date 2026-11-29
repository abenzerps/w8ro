package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/version"
)

var noticeNow = time.Unix(1793577600, 0)

func noticeHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return home
}

func noticeRoot(t *testing.T, home string) string {
	t.Helper()
	root := filepath.Join(home, ".w8ro")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestCheckStampRoundTrip(t *testing.T) {
	home := noticeHome(t)
	noticeRoot(t, home)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if state := readCheckState(ctx, home, Channel()); !state.rootReady || state.known {
		t.Fatalf("empty state = %#v", state)
	}
	if err := saveCheckStamp(ctx, home, Channel(), noticeNow); err != nil {
		t.Fatal(err)
	}
	state := readCheckState(ctx, home, Channel())
	if !state.rootReady || !state.known || !state.checkedAt.Equal(noticeNow) {
		t.Fatalf("state = %#v", state)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".w8ro", "product-channel-check.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"schema\": 1,\n  \"channel\": \"" + Channel() + "\",\n  \"checked_at\": 1793577600\n}\n"
	if string(raw) != want {
		t.Fatalf("stamp = %q, want %q", raw, want)
	}
}

func TestCheckStampCorruptChannelMismatchAndOversizeAreIgnored(t *testing.T) {
	for _, test := range []struct {
		name    string
		content string
	}{
		{"corrupt", "SENTINEL CORRUPT"},
		{"trailing", "{\n  \"schema\": 1,\n  \"channel\": \"" + Channel() + "\",\n  \"checked_at\": 1793577600\n}\ntrailing"},
		{"unknown field", "{\n  \"schema\": 1,\n  \"channel\": \"" + Channel() + "\",\n  \"checked_at\": 1793577600,\n  \"extra\": true\n}\n"},
		{"wrong schema", "{\n  \"schema\": 2,\n  \"channel\": \"" + Channel() + "\",\n  \"checked_at\": 1793577600\n}\n"},
		{"channel mismatch", "{\n  \"schema\": 1,\n  \"channel\": \"other\",\n  \"checked_at\": 1793577600\n}\n"},
		{"zero time", "{\n  \"schema\": 1,\n  \"channel\": \"" + Channel() + "\",\n  \"checked_at\": 0\n}\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := noticeHome(t)
			root := noticeRoot(t, home)
			if err := os.WriteFile(filepath.Join(root, "product-channel-check.json"), []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			state := readCheckState(context.Background(), home, Channel())
			if !state.rootReady || state.known {
				t.Fatalf("state = %#v", state)
			}
		})
	}

	home := noticeHome(t)
	root := noticeRoot(t, home)
	if err := os.WriteFile(filepath.Join(root, "product-channel-check.json"), []byte(strings.Repeat("A", checkStampLimit+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	state := readCheckState(context.Background(), home, Channel())
	if !state.rootReady || state.known {
		t.Fatalf("oversize state = %#v", state)
	}
}

func TestRefreshChannelWithoutStateRootStaysSilent(t *testing.T) {
	home := noticeHome(t)
	requests := 0
	updater := &Updater{
		Home: home, Version: "v1.4.2", Platform: "darwin/arm64",
		Do: func(*http.Request) (*http.Response, error) {
			requests++
			return nil, errors.New("SENTINEL_UNEXPECTED_REQUEST")
		},
		Now: func() time.Time { return noticeNow },
	}
	if next := updater.RefreshChannel(context.Background()); next != NotificationInterval {
		t.Fatalf("next = %s", next)
	}
	if requests != 0 {
		t.Fatalf("requests = %d", requests)
	}
	if _, err := os.Lstat(filepath.Join(home, ".w8ro")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state root created: %v", err)
	}
}

func TestRefreshChannelUnsafeRootStaysSilent(t *testing.T) {
	home := noticeHome(t)
	root := filepath.Join(home, ".w8ro")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	requests := 0
	updater := &Updater{
		Home: home, Version: "v1.4.2", Platform: "darwin/arm64",
		Do: func(*http.Request) (*http.Response, error) {
			requests++
			return nil, errors.New("SENTINEL_UNEXPECTED_REQUEST")
		},
		Now: func() time.Time { return noticeNow },
	}
	if next := updater.RefreshChannel(context.Background()); next != NotificationInterval {
		t.Fatalf("next = %s", next)
	}
	if requests != 0 {
		t.Fatalf("requests = %d", requests)
	}
	if _, err := os.Lstat(filepath.Join(root, "product-channel-check.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stamp written into unsafe root: %v", err)
	}
}

func TestRefreshChannelDevelopmentBuildStaysSilent(t *testing.T) {
	home := noticeHome(t)
	noticeRoot(t, home)
	requests := 0
	updater := &Updater{
		Home: home, Version: version.DevelopmentVersion, Platform: "darwin/arm64",
		Do: func(*http.Request) (*http.Response, error) {
			requests++
			return nil, errors.New("SENTINEL_UNEXPECTED_REQUEST")
		},
		Now: func() time.Time { return noticeNow },
	}
	if next := updater.RefreshChannel(context.Background()); next != NotificationInterval {
		t.Fatalf("next = %s", next)
	}
	if requests != 0 {
		t.Fatalf("requests = %d", requests)
	}
	if _, err := os.Lstat(filepath.Join(home, ".w8ro", "product-channel-check.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("development build wrote a stamp: %v", err)
	}
}

func TestRefreshChannelWaitsForNextAllowedCheck(t *testing.T) {
	home := noticeHome(t)
	noticeRoot(t, home)
	ctx := context.Background()
	requests := 0
	now := noticeNow
	updater := &Updater{
		Home: home, Version: "v1.4.2", Platform: "darwin/arm64",
		Do: func(*http.Request) (*http.Response, error) {
			requests++
			return nil, errors.New("SENTINEL_CHANNEL_UNAVAILABLE")
		},
		Now: func() time.Time { return now },
	}
	if err := saveCheckStamp(ctx, home, Channel(), noticeNow.Add(-23*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if next := updater.RefreshChannel(ctx); next != time.Hour {
		t.Fatalf("next = %s, want 1h", next)
	}
	if requests != 0 {
		t.Fatalf("requests = %d", requests)
	}
	// A clock that moved backwards rewrites the future stamp without a request.
	if err := saveCheckStamp(ctx, home, Channel(), noticeNow.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if next := updater.RefreshChannel(ctx); next != NotificationInterval {
		t.Fatalf("backward clock next = %s", next)
	}
	if requests != 0 {
		t.Fatalf("backward clock requests = %d", requests)
	}
	state := readCheckState(ctx, home, Channel())
	if !state.known || !state.checkedAt.Equal(noticeNow) {
		t.Fatalf("backward clock stamp = %#v", state)
	}
	// The interval now runs from the rewritten wall-clock time, not the future.
	now = noticeNow.Add(23 * time.Hour)
	if next := updater.RefreshChannel(ctx); next != time.Hour {
		t.Fatalf("before due next = %s", next)
	}
	if requests != 0 {
		t.Fatalf("before due requests = %d", requests)
	}
	now = noticeNow.Add(24 * time.Hour)
	if next := updater.RefreshChannel(ctx); next != NotificationInterval {
		t.Fatalf("due next = %s", next)
	}
	if requests != 1 {
		t.Fatalf("due requests = %d", requests)
	}
	state = readCheckState(ctx, home, Channel())
	if !state.known || !state.checkedAt.Equal(now) {
		t.Fatalf("recorded state = %#v", state)
	}
	if next := updater.RefreshChannel(ctx); next != NotificationInterval {
		t.Fatalf("repeat next = %s", next)
	}
	if requests != 1 {
		t.Fatalf("repeat requests = %d", requests)
	}
}

func TestRefreshChannelReplacesOversizedSafeStamp(t *testing.T) {
	home := noticeHome(t)
	root := noticeRoot(t, home)
	path := filepath.Join(root, "product-channel-check.json")
	if err := os.WriteFile(path, bytes.Repeat([]byte("X"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	requests := 0
	updater := &Updater{
		Home: home, Version: "v1.4.2", Platform: "darwin/arm64",
		Do: func(*http.Request) (*http.Response, error) {
			requests++
			return nil, errors.New("SENTINEL_CHANNEL_UNAVAILABLE")
		},
		Now: func() time.Time { return noticeNow },
	}
	if next := updater.RefreshChannel(context.Background()); next != NotificationInterval {
		t.Fatalf("next = %s", next)
	}
	if requests != 1 {
		t.Fatalf("requests = %d", requests)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := encodeCheckStamp(Channel(), noticeNow)
	if err != nil || !bytes.Equal(raw, want) {
		t.Fatalf("stamp = %q err = %v", raw, err)
	}
	state := readCheckState(context.Background(), home, Channel())
	if !state.known || !state.checkedAt.Equal(noticeNow) {
		t.Fatalf("state = %#v", state)
	}
	if next := updater.RefreshChannel(context.Background()); next != NotificationInterval {
		t.Fatalf("repeat next = %s", next)
	}
	if requests != 1 {
		t.Fatalf("repeat requests = %d", requests)
	}
}

func TestRefreshChannelStampWriteFailureSkipsRequest(t *testing.T) {
	home := noticeHome(t)
	root := noticeRoot(t, home)
	// A symlinked stamp is not a safe localfs target, so the attempt cannot be
	// recorded and the request must not be made.
	if err := os.Symlink(filepath.Join(home, "elsewhere"), filepath.Join(root, "product-channel-check.json")); err != nil {
		t.Fatal(err)
	}
	requests := 0
	updater := &Updater{
		Home: home, Version: "v1.4.2", Platform: "darwin/arm64",
		Do: func(*http.Request) (*http.Response, error) {
			requests++
			return nil, errors.New("SENTINEL_UNEXPECTED_REQUEST")
		},
		Now: func() time.Time { return noticeNow },
	}
	if next := updater.RefreshChannel(context.Background()); next != NotificationInterval {
		t.Fatalf("next = %s", next)
	}
	if requests != 0 {
		t.Fatalf("requests = %d", requests)
	}
}

func TestReadNoticeWithoutChannelIsUnknown(t *testing.T) {
	home := noticeHome(t)
	notice := ReadNotice(context.Background(), home, Channel(), "darwin/arm64", "v1.4.2", [32]byte{}, func() time.Time { return noticeNow })
	if notice.Status != NoticeUnknown || notice.Version != "" {
		t.Fatalf("notice = %#v", notice)
	}
	if _, err := os.Lstat(filepath.Join(home, ".w8ro")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state root created: %v", err)
	}
}

func TestReadNoticeIgnoresInvalidContent(t *testing.T) {
	home := noticeHome(t)
	root := noticeRoot(t, home)
	for _, raw := range [][]byte{[]byte("SENTINEL INVALID"), []byte("{}")} {
		if err := os.WriteFile(filepath.Join(root, "product-channel-"+Channel()+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		notice := ReadNotice(context.Background(), home, Channel(), "darwin/arm64", "v1.4.2", [32]byte{}, func() time.Time { return noticeNow })
		if notice.Status != NoticeUnknown {
			t.Fatalf("notice = %#v", notice)
		}
	}
}

func TestInstalledDigestRequiresTheRunningCanonicalFile(t *testing.T) {
	home := noticeHome(t)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(bin, "w8ro")
	content := []byte("SENTINEL INSTALLED BINARY")
	if err := os.WriteFile(installed, content, 0o700); err != nil {
		t.Fatal(err)
	}
	digest, ok := InstalledDigest(context.Background(), home, installed)
	if !ok || digest != sha256.Sum256(content) {
		t.Fatal("canonical installed digest not measured")
	}
	other := filepath.Join(home, "other-binary")
	if err := os.WriteFile(other, content, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, ok := InstalledDigest(context.Background(), home, other); ok {
		t.Fatal("digest attributed to a different file")
	}
	if _, ok := InstalledDigest(context.Background(), home, filepath.Join(home, "missing")); ok {
		t.Fatal("digest attributed to a missing file")
	}
	if _, err := os.Lstat(filepath.Join(home, ".w8ro")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("digest measurement created state: %v", err)
	}
}

func TestInstalledDigestWithoutInstalledBinary(t *testing.T) {
	home := noticeHome(t)
	if _, ok := InstalledDigest(context.Background(), home, filepath.Join(home, "w8ro")); ok {
		t.Fatal("digest reported without an installed binary")
	}
}

func TestReadNoticeIgnoresCallerInputs(t *testing.T) {
	notice := ReadNotice(nil, "", "", "", "", [32]byte{}, nil)
	if notice.Status != NoticeUnknown {
		t.Fatalf("nil context notice = %#v", notice)
	}
	if notice := ReadNotice(context.Background(), "", Channel(), "darwin/arm64", "v1.4.2", [32]byte{}, nil); notice.Status != NoticeUnknown {
		t.Fatalf("empty home notice = %#v", notice)
	}
	// A rejected channel is not a decision input.
	verified := productchannel.Verified{}
	if _, err := productchannel.Decide("v1.4.2", [32]byte{}, "darwin-arm64", verified); err == nil {
		t.Fatal("invalid decision input accepted")
	}
}
