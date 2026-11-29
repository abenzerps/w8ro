//go:build channeltest

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/update"
	"github.com/abenzerps/w8ro/internal/version"
)

func TestDoctorUpdateInspectorReleaseComposition(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{filepath.Join(home, ".local"), bin} {
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	installedPath := filepath.Join(bin, "w8ro")
	installed := []byte("SENTINEL INSTALLED BINARY")
	if err := os.WriteFile(installedPath, installed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(installedPath, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, ".w8ro")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}

	issued := time.Unix(1793577600, 0)
	artifactBody := []byte("SENTINEL CHANNEL ARTIFACT")
	artifact := productchannel.Artifact{
		URL: "https://w8ro.com/releases/v1.5.0/w8ro", SHA256: sha256.Sum256(artifactBody), Size: int64(len(artifactBody)),
	}
	seed := sha256.Sum256([]byte("w8ro product channel SENTINEL TEST ONLY v1"))
	raw, err := productchannel.Sign(productchannel.SigningInput{
		Channel: update.Channel(), Sequence: 1, Issued: issued.Unix(), Expires: issued.Add(time.Hour).Unix(),
		Version: "v1.5.0", MinimumVersion: "v1.0.0", DarwinARM64: artifact, LinuxAMD64: artifact,
		Notices: []string{}, NotesURL: "https://w8ro.com/notes",
	}, ed25519.NewKeyFromSeed(seed[:]))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "product-channel-"+update.Channel()+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	inspector := doctorUpdateInspector{
		home:       home,
		executable: func() (string, error) { return installedPath, nil },
		now:        func() time.Time { return issued },
		product:    func() string { return "v1.4.2" },
	}
	status := inspectDoctorUpdate(t, inspector)
	if status != app.UpdateStatusAvailable {
		t.Fatalf("different installed binary = %q", status)
	}

	if err := os.WriteFile(installedPath, artifactBody, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(installedPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if status := inspectDoctorUpdate(t, inspector); status != app.UpdateStatusUpToDate {
		t.Fatalf("matching installed binary = %q", status)
	}

	if err := os.WriteFile(installedPath, installed, 0o700); err != nil {
		t.Fatal(err)
	}
	otherPath := filepath.Join(home, "other-binary")
	if err := os.WriteFile(otherPath, installed, 0o700); err != nil {
		t.Fatal(err)
	}
	other := inspector
	other.executable = func() (string, error) { return otherPath, nil }
	if status := inspectDoctorUpdate(t, other); status != app.UpdateStatusUnknown {
		t.Fatalf("non-canonical executable = %q", status)
	}

	development := inspector
	development.product = func() string { return version.DevelopmentVersion }
	if status := inspectDoctorUpdate(t, development); status != app.UpdateStatusUnknown {
		t.Fatalf("development build = %q", status)
	}
}

func inspectDoctorUpdate(t *testing.T, inspector doctorUpdateInspector) app.UpdateStatus {
	t.Helper()
	inspection, err := inspector.InspectUpdate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return inspection.Status()
}

// seedReleaseChannelHome builds a release-shaped home whose last known good
// channel announces channelVersion for the given artifact body.
func seedReleaseChannelHome(
	t *testing.T,
	channelVersion string,
	installed, artifactBody []byte,
) (home, installedPath string, issued time.Time) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{filepath.Join(home, ".local"), bin} {
		if err := os.Chmod(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	installedPath = filepath.Join(bin, "w8ro")
	if err := os.WriteFile(installedPath, installed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(installedPath, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, ".w8ro")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}

	issued = time.Unix(1793577600, 0)
	artifact := productchannel.Artifact{
		URL:    "https://w8ro.com/releases/" + channelVersion + "/w8ro",
		SHA256: sha256.Sum256(artifactBody),
		Size:   int64(len(artifactBody)),
	}
	seed := sha256.Sum256([]byte("w8ro product channel SENTINEL TEST ONLY v1"))
	raw, err := productchannel.Sign(productchannel.SigningInput{
		Channel: update.Channel(), Sequence: 1, Issued: issued.Unix(), Expires: issued.Add(time.Hour).Unix(),
		Version: channelVersion, MinimumVersion: "v1.0.0", DarwinARM64: artifact, LinuxAMD64: artifact,
		Notices: []string{}, NotesURL: "https://w8ro.com/notes",
	}, ed25519.NewKeyFromSeed(seed[:]))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "product-channel-"+update.Channel()+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return home, installedPath, issued
}

func TestTUIUpdateNoticeMatchesDoctorUpdateStatus(t *testing.T) {
	artifactBody := []byte("SENTINEL CHANNEL ARTIFACT")
	home, installedPath, issued := seedReleaseChannelHome(
		t,
		"v1.5.0",
		[]byte("SENTINEL INSTALLED BINARY"),
		artifactBody,
	)
	inspector := doctorUpdateInspector{
		home:       home,
		executable: func() (string, error) { return installedPath, nil },
		now:        func() time.Time { return issued },
		product:    func() string { return "v1.4.2" },
	}
	ctx := context.Background()

	noticeVersion, available := inspector.ReadUpdateNotice(ctx)
	if !available || noticeVersion != "v1.5.0" {
		t.Fatalf("TUI notice = %q/%t", noticeVersion, available)
	}
	if status := inspectDoctorUpdate(t, inspector); status != app.UpdateStatusAvailable {
		t.Fatalf("different installed binary = %q", status)
	}

	if err := os.WriteFile(installedPath, artifactBody, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(installedPath, 0o700); err != nil {
		t.Fatal(err)
	}
	noticeVersion, available = inspector.ReadUpdateNotice(ctx)
	if available || noticeVersion != "" {
		t.Fatalf("up-to-date TUI notice = %q/%t", noticeVersion, available)
	}
	if status := inspectDoctorUpdate(t, inspector); status != app.UpdateStatusUpToDate {
		t.Fatalf("matching installed binary = %q", status)
	}

	development := inspector
	development.product = func() string { return version.DevelopmentVersion }
	noticeVersion, available = development.ReadUpdateNotice(ctx)
	if available || noticeVersion != "" {
		t.Fatalf("development TUI notice = %q/%t", noticeVersion, available)
	}
	if status := inspectDoctorUpdate(t, development); status != app.UpdateStatusUnknown {
		t.Fatalf("development build = %q", status)
	}

	nonCanonical := inspector
	nonCanonical.executable = func() (string, error) {
		return filepath.Join(home, "other-binary"), nil
	}
	noticeVersion, available = nonCanonical.ReadUpdateNotice(ctx)
	if available || noticeVersion != "" {
		t.Fatalf("non-canonical TUI notice = %q/%t", noticeVersion, available)
	}
	if status := inspectDoctorUpdate(t, nonCanonical); status != app.UpdateStatusUnknown {
		t.Fatalf("non-canonical executable = %q", status)
	}
}

func TestTUIDiagnosticsUpdatesGroupMatchesHeaderNotice(t *testing.T) {
	home, installedPath, issued := seedReleaseChannelHome(
		t,
		"v1.5.0",
		[]byte("SENTINEL INSTALLED BINARY"),
		[]byte("SENTINEL CHANNEL ARTIFACT"),
	)
	inspector := doctorUpdateInspector{
		home:       home,
		executable: func() (string, error) { return installedPath, nil },
		now:        func() time.Time { return issued },
		product:    func() string { return "v1.4.2" },
	}
	noticeVersion, available := inspector.ReadUpdateNotice(context.Background())
	if !available || noticeVersion != "v1.5.0" {
		t.Fatalf("header notice = %q/%t", noticeVersion, available)
	}

	inspection, err := app.NewStateInspection([]app.StateReason{app.StateReasonReady})
	if err != nil {
		t.Fatal(err)
	}
	doctor, err := app.NewDoctor(doctorStateInspector{
		StateInspector: &tuiStateInspectorStub{inspection: inspection},
		update:         inspector,
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := (tuiDiagnosticsAdapter{source: doctor}).ReadDiagnostics(
		context.Background(),
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range report.Groups {
		if group.ID != "updates" {
			continue
		}
		if len(group.Checks) != 2 || group.Checks[0].Code != "update_available" || group.Checks[1].Code != "background_update_checks_enabled" {
			t.Fatalf("TUI Diagnostics updates group = %#v", group)
		}
		return
	}
	t.Fatalf("TUI Diagnostics updates group missing: %#v", report.Groups)
}
