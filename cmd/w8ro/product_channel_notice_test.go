package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/version"
)

func unknownUpdateInspector(home string) doctorUpdateInspector {
	return doctorUpdateInspector{
		home: home,
		executable: func() (string, error) {
			return filepath.Join(home, ".local", "bin", "w8ro"), nil
		},
		now:     func() time.Time { return time.Unix(1793577600, 0) },
		product: func() string { return "v1.4.2" },
	}
}

func assertNoStateRoot(t *testing.T, home string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(home, ".w8ro")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("update notice created the state root: %v", err)
	}
}

func TestUpdateNoticeUnknownPathsSilentAndReadOnly(t *testing.T) {
	home := t.TempDir()
	inspector := unknownUpdateInspector(home)
	ctx := context.Background()

	assertNoNotice := func(name string, candidate doctorUpdateInspector) {
		t.Helper()
		noticeVersion, available := candidate.ReadUpdateNotice(ctx)
		if available || noticeVersion != "" {
			t.Fatalf("%s produced notice %q/%t", name, noticeVersion, available)
		}
		inspection, err := candidate.InspectUpdate(ctx)
		if err != nil || inspection.Status() != app.UpdateStatusUnknown {
			t.Fatalf("%s doctor status = %q, %v", name, inspection.Status(), err)
		}
		assertNoStateRoot(t, home)
	}

	assertNoNotice("missing channel", inspector)

	nonCanonical := inspector
	nonCanonical.executable = func() (string, error) {
		return filepath.Join(home, "elsewhere", "w8ro"), nil
	}
	assertNoNotice("non-canonical executable", nonCanonical)

	development := inspector
	development.product = func() string { return version.DevelopmentVersion }
	assertNoNotice("development build", development)

	failing := inspector
	failing.executable = func() (string, error) {
		return "", errors.New("SENTINEL executable failure")
	}
	assertNoNotice("executable failure", failing)

	missingHome := inspector
	missingHome.home = ""
	if _, err := missingHome.InspectUpdate(ctx); !errors.Is(err, errDoctorUpdateUnavailable) {
		t.Fatalf("missing home error = %v", err)
	}
	if noticeVersion, available := missingHome.ReadUpdateNotice(ctx); available || noticeVersion != "" {
		t.Fatalf("missing home notice = %q/%t", noticeVersion, available)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := inspector.InspectUpdate(canceled); !errors.Is(err, errDoctorUpdateUnavailable) {
		t.Fatalf("canceled context error = %v", err)
	}
	if noticeVersion, available := inspector.ReadUpdateNotice(canceled); available || noticeVersion != "" {
		t.Fatalf("canceled context notice = %q/%t", noticeVersion, available)
	}
	assertNoStateRoot(t, home)
}

func TestUpdateNoticeCompositionHelpers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	resolved, ok := newDoctorUpdateInspectorForHome(home)
	if !ok || resolved.home != home {
		t.Fatalf("resolved inspector = %#v, %t", resolved, ok)
	}
	if noticeVersion, available := resolved.ReadUpdateNotice(context.Background()); available || noticeVersion != "" {
		t.Fatalf("resolved notice = %q/%t", noticeVersion, available)
	}

	reader := composeTUIUpdateNotice(home)
	if reader == nil {
		t.Fatal("TUI update notice reader missing")
	}
	if noticeVersion, available := reader.ReadUpdateNotice(context.Background()); available || noticeVersion != "" {
		t.Fatalf("TUI notice = %q/%t", noticeVersion, available)
	}
	assertNoStateRoot(t, home)

	inspector := composeDoctorInspectorForHome(home)
	if inspector == nil {
		t.Fatal("composed doctor inspector missing")
	}
	updateInspector, ok := inspector.(app.UpdateInspector)
	if !ok {
		t.Fatal("composed doctor inspector lacks update capability")
	}
	inspection, err := updateInspector.InspectUpdate(context.Background())
	if err != nil || inspection.Status() != app.UpdateStatusUnknown {
		t.Fatalf("composed doctor status = %q, %v", inspection.Status(), err)
	}
	assertNoStateRoot(t, home)
}

func TestUpdateNoticeCompositionWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	if _, ok := newDoctorUpdateInspectorForHome(""); ok {
		t.Fatal("inspector resolved without a home")
	}
	if composeTUIUpdateNotice("") != nil {
		t.Fatal("TUI notice reader composed without a home")
	}
}
