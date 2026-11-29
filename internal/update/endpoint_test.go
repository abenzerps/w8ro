//go:build !channeltest

package update

import (
	"bytes"
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestProductionEndpointIsolation(t *testing.T) {
	if !strings.HasPrefix(Endpoint(), "https://dl.w8ro.com/channel/v1/") {
		t.Fatal(Endpoint())
	}
	command := exec.Command("go", "list", "-f", "{{join .GoFiles \",\"}}", ".")
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatal(err, string(out))
	}
	if strings.Contains(string(out), "endpoint_channeltest.go") || !strings.Contains(string(out), "endpoint.go") {
		t.Fatal("test endpoint compiled")
	}
	binary := filepath.Join(t.TempDir(), "endpointprobe")
	command = exec.Command("go", "build", "-o", binary, "./testdata/endpointprobe")
	out, err = command.CombinedOutput()
	if err != nil {
		t.Fatal(err, string(out))
	}
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	seed := sha256.Sum256([]byte("w8ro product channel SENTINEL TEST ONLY v1"))
	for _, pattern := range [][]byte{[]byte("w8ro-channel-test.invalid"), []byte("internal/update.TestOrigin"), []byte("internal/update.TestCA"), []byte("ValidateTestChannel"), []byte("localrehearsal"), seed[:], {0x95, 0x9b, 0x30, 0x26, 0x17, 0xa1, 0xee, 0x57, 0xca, 0x4c, 0x57, 0x0f, 0x3c, 0xb1, 0xc1, 0xec, 0x0c, 0xe0, 0x57, 0x20, 0x61, 0xff, 0x21, 0x88, 0x1c, 0xb6, 0x02, 0x7a, 0x4b, 0x9a, 0x20, 0x7d}} {
		if bytes.Contains(data, pattern) {
			t.Fatal("production contains test surface")
		}
	}
	out, err = exec.Command(binary).CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "https://dl.w8ro.com/channel/v1/") {
		t.Fatal(err, string(out))
	}
	for _, test := range []struct{ version, channel string }{{"v1.0.0-rc.1", "rc"}, {"v1.0.0", "stable"}} {
		command := exec.Command("go", "build", "-ldflags=-X github.com/abenzerps/w8ro/internal/version.buildVersion="+test.version, "-o", binary, "./testdata/endpointprobe")
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
		out, err := exec.Command(binary).CombinedOutput()
		if err != nil || !strings.HasPrefix(string(out), "https://dl.w8ro.com/channel/v1/"+test.channel+".json\n") {
			t.Fatal("embedded channel", err, string(out))
		}
	}

}
func TestChannelTestSubprocess(t *testing.T) {
	command := exec.Command("go", "test", "-count=1", "-tags="+runtimeTestTags, "-run=^(TestUpdate|TestFloor|TestExpired|TestConcurrent|TestStore|TestDownload|TestChannelTest|TestHeavyUpdate|TestRefreshChannel|TestReadNoticeStatus)", ".")
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("channeltest: %v\\n%s", err, out)
	}
	t.Logf("channeltest runtime: %s", out)
}
