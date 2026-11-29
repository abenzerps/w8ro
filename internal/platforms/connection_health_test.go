package platforms

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/app"
)

type healthCoordinator struct {
	app.PlatformCredentialCoordinator
	key                                   *app.PlatformGatewayKey
	withCalls, generateCalls, removeCalls int
}

func (c *healthCoordinator) WithGatewayKey(_ context.Context, _ string, validate func(*app.PlatformGatewayKey) error, generate func() (*app.PlatformGatewayKey, error), apply func(*app.PlatformGatewayKey, app.PlatformCredentialAction) error) (app.PlatformCredentialAction, error) {
	c.withCalls++
	if c.key == nil {
		c.generateCalls++
		_, err := generate()
		return "", err
	}
	if err := validate(c.key); err != nil {
		return "", err
	}
	return app.PlatformCredentialReused, apply(c.key, app.PlatformCredentialReused)
}
func (c *healthCoordinator) RemoveGatewayKeyAfter(context.Context, string, func() error) (app.PlatformCredentialAction, error) {
	c.removeCalls++
	return "", fmt.Errorf("unexpected_remove")
}

type healthCase struct {
	name    string
	subject conformanceCase
	variant *healthVariant
	target  int
}

func connectionHealthCases(t *testing.T) []healthCase {
	var result []healthCase
	for _, subject := range conformanceCases(t) {
		if !strings.HasPrefix(subject.name, "registered_") {
			continue
		}
		result = append(result, healthCase{name: subject.name, subject: subject})
		for index := range subject.healthVariants {
			variant := subject.healthVariants[index]
			result = append(result, healthCase{
				name:    variant.name,
				subject: subject,
				variant: &variant,
				target:  variant.target,
			})
		}
	}
	return result
}
func healthSubject(t *testing.T, tc healthCase) (app.PlatformPort, conformanceFixture, *conformanceCoordinator, []string) {
	t.Helper()
	port, f := tc.subject.newSubject(t)
	c := newConformanceCoordinator(t, port.Descriptor().ID)
	applyDesired(t, port, c, app.PlatformDesiredConnected)
	defaultPath := filepath.Join(f.Root(), f.OwnedConfigRelativePath())
	paths := []string{defaultPath}
	if tc.variant != nil && tc.variant.setup != nil {
		paths = tc.variant.setup(t, f, defaultPath)
	}
	return port, f, c, paths
}
func replaceHealthConfig(t *testing.T, path string, change func([]byte) []byte) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, change(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPlatformConnectionHealthConformance(t *testing.T) {
	for _, tc := range connectionHealthCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			for _, test := range []struct {
				name  string
				issue app.PlatformConnectionIssue
			}{
				{"healthy", ""}, {"key_mismatch", app.PlatformIssueKeyMismatch}, {"key_empty", app.PlatformIssueKeyMissing}, {"key_absent", app.PlatformIssueKeyMissing}, {"state_key_absent", app.PlatformIssueKeyMissing}, {"permissions", app.PlatformIssueConfigPermissions},
				{"invalid", app.PlatformIssueConfigInvalid}, {"symlink", app.PlatformIssueConfigUnsafe}, {"hardlink", app.PlatformIssueConfigUnsafe}, {"nonregular", app.PlatformIssueConfigUnsafe}, {"directory", app.PlatformIssueConfigUnsafe},
				{"mismatch_before_permissions", app.PlatformIssueKeyMismatch}, {"missing_before_permissions", app.PlatformIssueKeyMissing}, {"invalid_before_key", app.PlatformIssueConfigInvalid},
			} {
				t.Run(test.name, func(t *testing.T) {
					port, f, c, paths := healthSubject(t, tc)
					path := paths[tc.target]
					key := c.key
					probe := &healthCoordinator{key: key}
					switch test.name {
					case "key_mismatch", "mismatch_before_permissions":
						replaceHealthConfig(t, path, func(b []byte) []byte {
							return bytes.ReplaceAll(b, []byte(conformanceGatewayKey), []byte("SENTINEL_WRONG_PLATFORM_KEY"))
						})
					case "key_empty", "missing_before_permissions":
						replaceHealthConfig(t, path, func(b []byte) []byte { return bytes.ReplaceAll(b, []byte(conformanceGatewayKey), nil) })
					case "key_absent":
						replaceHealthConfig(t, path, func(b []byte) []byte {
							if filepath.Ext(path) == ".yaml" {
								return regexp.MustCompile(`(?m)^ *api_key:.*\n`).ReplaceAll(b, nil)
							}
							return regexp.MustCompile(`"(?:api_key|apiKey)"\s*:\s*"`+conformanceGatewayKey+`"\s*,?`).ReplaceAll(b, nil)
						})
					case "state_key_absent":
						probe.key = nil
					case "invalid", "invalid_before_key":
						replaceHealthConfig(t, path, func(b []byte) []byte {
							return bytes.ReplaceAll(b, []byte("http://127.0.0.1:8765/v1"), []byte("http://127.0.0.1:9999/v1"))
						})
					case "symlink":
						target := path + ".target"
						if err := os.Rename(path, target); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(target, path); err != nil {
							t.Fatal(err)
						}
					case "hardlink":
						if err := os.Link(path, path+".link"); err != nil {
							t.Fatal(err)
						}
					case "nonregular":
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(path, 0o700); err != nil {
							t.Fatal(err)
						}
					case "directory":
						if err := os.Chmod(filepath.Dir(path), 0o777); err != nil {
							t.Fatal(err)
						}
					}
					if test.name == "permissions" || strings.HasSuffix(test.name, "before_permissions") {
						if err := os.Chmod(path, 0o644); err != nil {
							t.Fatal(err)
						}
					}
					if test.name == "invalid_before_key" {
						probe.key = nil
					}
					before := snapshotTree(t, f.Root())
					inspected, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), probe)
					if err != nil {
						t.Fatal(err)
					}
					v := inspected.View()
					want := app.PlatformEndpointMisconfigured
					if test.issue == "" {
						want = app.PlatformEndpointVisible
					}
					if v.Validate() != nil || v.EndpointVisibility != want || v.ConnectionIssue != test.issue {
						t.Fatalf("health=%+v, want %s %s", v, want, test.issue)
					}
					if probe.removeCalls != 0 || c.key != key || test.issue == app.PlatformIssueConfigUnsafe && probe.withCalls != 0 {
						t.Fatal("inspection reached forbidden credential path")
					}
					if test.name == "state_key_absent" && (probe.generateCalls != 1 || probe.withCalls != 1) {
						t.Fatal("missing canonical key did not use the rejecting generation callback")
					}
					if probe.generateCalls != 0 && test.name != "state_key_absent" && test.name != "invalid_before_key" {
						t.Fatal("unexpected generation callback")
					}
					if !reflect.DeepEqual(before, snapshotTree(t, f.Root())) {
						t.Fatal("inspection changed config")
					}
					public := fmt.Sprintf("%v %+v %#v", v, v, v)
					if plan, err := port.Plan(inspected, app.PlatformDesiredConnected); err == nil {
						public += fmt.Sprintf("%v %+v %#v", plan.View(), plan.View(), plan.View())
					} else {
						public += fmt.Sprint(err)
					}
					if strings.Contains(public, conformanceGatewayKey) || strings.Contains(public, "SENTINEL_WRONG_PLATFORM_KEY") {
						t.Fatal("key leaked through public values")
					}
					if syncer, ok := port.(app.PlatformModelListSynchronizer); ok && test.issue != "" {
						_, err := syncer.SynchronizeModelList(context.Background(), probe)
						if err != nil && strings.Contains(err.Error(), "SENTINEL") {
							t.Fatal("key leaked through synchronization error")
						}
						if !reflect.DeepEqual(before, snapshotTree(t, f.Root())) {
							t.Fatal("automatic sync changed unhealthy config")
						}
					}
				})
			}
		})
	}
}

func TestPlatformManualPermissionReplacementConformance(t *testing.T) {
	for _, tc := range connectionHealthCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			for _, desired := range []app.PlatformDesiredState{app.PlatformDesiredConnected, app.PlatformDesiredDisconnected} {
				t.Run(string(desired), func(t *testing.T) {
					port, _, c, paths := healthSubject(t, tc)
					originals := make([]os.FileInfo, len(paths))
					for i, path := range paths {
						if err := os.Chmod(path, 0o644); err != nil {
							t.Fatal(err)
						}
						originals[i], _ = os.Stat(path)
					}
					value, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), c)
					if err != nil {
						t.Fatal(err)
					}
					planned, err := port.Plan(value, desired)
					if err != nil {
						t.Fatal(err)
					}
					if !planned.View().MakeConfigPrivate {
						t.Fatal("permission replacement missing from plan")
					}
					result, err := port.Apply(context.Background(), planned, c)
					if err != nil || result.Status != app.PlatformApplyChanged {
						t.Fatalf("apply=%+v %v", result, err)
					}
					for i, path := range paths {
						info, err := os.Stat(path)
						if err != nil || info.Mode().Perm() != 0o600 || os.SameFile(originals[i], info) {
							t.Fatal("config was not replaced with a private file")
						}
					}
					inspected, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), c)
					if err != nil {
						t.Fatal(err)
					}
					want := app.PlatformEndpointVisible
					if desired == app.PlatformDesiredDisconnected {
						want = app.PlatformEndpointAbsent
					}
					if inspected.View().EndpointVisibility != want || inspected.View().ConnectionIssue != "" {
						t.Fatalf("after=%+v", inspected.View())
					}
				})
			}
		})
	}
}

func TestPlatformPendingModelListKeepsHealthyConnectionVisible(t *testing.T) {
	for _, tc := range connectionHealthCases(t) {
		if !tc.subject.descriptor.Supports(app.PlatformCapabilityStaticModelList) {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			port, f, c, paths := healthSubject(t, tc)
			syncer, ok := port.(app.PlatformModelListSynchronizer)
			if !ok {
				t.Fatalf("%s does not implement PlatformModelListSynchronizer", port.Descriptor().ID)
			}
			drifter, ok := f.(modelListDriftFixture)
			if !ok {
				t.Fatalf("%s fixture does not implement modelListDriftFixture", port.Descriptor().ID)
			}
			status, err := syncer.SynchronizeModelList(context.Background(), c)
			if err != nil || status != app.PlatformModelListCurrent {
				t.Fatalf("baseline SynchronizeModelList() = (%s, %v), want (%s, nil)", status, err, app.PlatformModelListCurrent)
			}
			replaceHealthConfig(t, paths[tc.target], func(raw []byte) []byte {
				drifted := drifter.DriftModelList(raw)
				if bytes.Equal(raw, drifted) {
					t.Fatalf("%s DriftModelList produced a no-op byte slice", port.Descriptor().ID)
				}
				return drifted
			})
			inspected, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), c)
			if err != nil || inspected.View().EndpointVisibility != app.PlatformEndpointVisible || inspected.View().ConnectionIssue != "" || inspected.View().ModelList != app.PlatformModelListPending {
				t.Fatalf("pending health=%v %v", inspected, err)
			}
			repaired, err := syncer.SynchronizeModelList(context.Background(), c)
			if err != nil || repaired != app.PlatformModelListCurrent {
				t.Fatalf("repair SynchronizeModelList() = (%s, %v), want (%s, nil)", repaired, err, app.PlatformModelListCurrent)
			}
			afterRepair, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), c)
			if err != nil || afterRepair.View().EndpointVisibility != app.PlatformEndpointVisible || afterRepair.View().ConnectionIssue != "" || afterRepair.View().ModelList != app.PlatformModelListCurrent {
				t.Fatalf("repaired health=%v %v", afterRepair, err)
			}
		})
	}
}
func TestPlatformManualRepairReplacesIncorrectOrMissingKey(t *testing.T) {
	for _, tc := range connectionHealthCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			for _, replacement := range []string{"", "SENTINEL_WRONG_PLATFORM_KEY"} {
				t.Run(fmt.Sprintf("length_%d", len(replacement)), func(t *testing.T) {
					port, _, c, paths := healthSubject(t, tc)
					replaceHealthConfig(t, paths[tc.target], func(raw []byte) []byte {
						return bytes.ReplaceAll(raw, []byte(conformanceGatewayKey), []byte(replacement))
					})
					before := c.key
					inspected, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), c)
					if err != nil {
						t.Fatal(err)
					}
					planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
					if err != nil {
						t.Fatal(err)
					}
					_, err = port.Apply(context.Background(), planned, c)
					if err != nil {
						t.Fatal(err)
					}
					final, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), c)
					if err != nil || final.View().EndpointVisibility != app.PlatformEndpointVisible || c.key != before {
						t.Fatalf("repair health=%v %v", final, err)
					}
				})
			}
		})
	}
}

func TestPlatformPermissionPlanRejectsMetadataDriftBeforeCredentials(t *testing.T) {
	for _, tc := range connectionHealthCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			port, f, c, paths := healthSubject(t, tc)
			path := paths[tc.target]
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
			inspected, err := port.(app.PlatformConnectionInspector).InspectConnection(context.Background(), c)
			if err != nil {
				t.Fatal(err)
			}
			planned, err := port.Plan(inspected, app.PlatformDesiredConnected)
			if err != nil {
				t.Fatal(err)
			}
			calls := c.callbackCalls
			if err := os.Chmod(path, 0o640); err != nil {
				t.Fatal(err)
			}
			before := snapshotTree(t, f.Root())
			_, err = port.Apply(context.Background(), planned, c)
			if err == nil || c.callbackCalls != calls || !reflect.DeepEqual(before, snapshotTree(t, f.Root())) {
				t.Fatalf("metadata drift reached mutation: %v", err)
			}
		})
	}
}
