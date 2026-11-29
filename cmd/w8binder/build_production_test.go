//go:build !channeltest

package main

import (
	"os/exec"
	"reflect"
	"testing"
)

func TestProductionBuildHook(t *testing.T) {
	args := []string{"SENTINEL_DEFAULT_BUILD", "--overlay", "SENTINEL_OVERLAY"}
	got, err := artifactBuildArguments(binderConfig{}, args)
	if err != nil || !reflect.DeepEqual(got, args) || &got[0] != &args[0] {
		t.Fatal("production build command changed")
	}
}
func TestRehearsalBuildHookSubprocess(t *testing.T) {
	c := exec.Command("go", "test", "-count=1", "-tags=channeltest", "-run=^TestRehearsalBuildHook$", ".")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("test hook: %v %s", err, out)
	}
}
