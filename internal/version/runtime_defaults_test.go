package version

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestModuleRuntimeDefaults(t *testing.T) {
	command := exec.Command("go", "mod", "edit", "-json", filepath.Join("..", "..", "go.mod"))
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("read module directives: %v: %s", err, output)
	}
	type debugSetting struct{ Key, Value string }
	var module struct {
		Go, Toolchain string
		GoDebug       []debugSetting
	}
	if err := json.Unmarshal(output, &module); err != nil {
		t.Fatal(err)
	}
	if module.Go != "1.26.0" || module.Toolchain != "go1.27.4" {
		t.Fatalf("module Go/toolchain = %q/%q", module.Go, module.Toolchain)
	}
	want := []debugSetting{
		{Key: "tracebacklabels", Value: "0"},
		{Key: "x509sslcertoverrideplatform", Value: "0"},
	}
	if !reflect.DeepEqual(module.GoDebug, want) {
		t.Fatalf("module godebug = %v, want %v", module.GoDebug, want)
	}
}
