//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/posixacl"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"golang.org/x/sys/unix"
)

type namedACLService struct {
	serviceCommandService
	policy fsperm.Policy
}

func (service namedACLService) Status(ctx context.Context) (w8runtime.StatusReport, error) {
	return service.serviceCommandService.Status(fsperm.WithTestPolicy(ctx, service.policy))
}

type namedACLComposer struct{ service serviceCommandService }

func (composer namedACLComposer) Compose(context.Context) (serviceCommandService, error) {
	return composer.service, nil
}

func TestNamedGroupAccessAndDefaultACLGuideInstallAndStatus(t *testing.T) {
	for _, component := range []string{".config", ".config/systemd", ".config/systemd/user"} {
		for _, attr := range []string{"system.posix_acl_access", "system.posix_acl_default"} {
			t.Run(component+"/"+attr, func(t *testing.T) {
				fixture := newPreparationFixture(t)
				path := filepath.Join(fixture.home, component)
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
				var st unix.Stat_t
				if err := unix.Stat(path, &st); err != nil {
					t.Fatal(err)
				}
				policy := fsperm.Policy{Owner: st.Uid, Primary: st.Gid, Private: true}
				data := namedGroupACL(st.Gid + 1)
				if err := unix.Setxattr(path, attr, data, 0); err != nil {
					t.Fatal(err)
				}
				c := installCommandFixture(t)
				c.installer.Home = fixture.home
				c.installer.Service = &installServiceComposition{command: fixture.recorder}
				c.context = func() (context.Context, func()) {
					return fsperm.WithTestPolicy(context.Background(), policy), func() {}
				}
				var out, stderr bytes.Buffer
				want := "Named user or group ACL entries on ~/" + component + " prevent this operation. Review the ACL permissions, then retry. (permission_denied)"
				code := runInstallCommand([]string{"--no-launch"}, strings.NewReader(""), &out, &stderr, c)
				if code != 1 || !strings.Contains(out.String(), "w8ro install: error: "+want+"\n") || stderr.Len() != 0 || strings.Contains(out.String(), "service_failed") {
					t.Fatalf("install ACL result %d/%q/%q", code, out.String(), stderr.String())
				}
				adapter, err := w8runtime.New(fixture.recorder)
				if err != nil {
					t.Fatal(err)
				}
				out.Reset()
				stderr.Reset()
				code = runServiceCommand([]string{"status"}, &out, &stderr, namedACLComposer{namedACLService{adapter, policy}})
				if code != 1 || out.Len() != 0 || stderr.String() != "w8ro: "+want+"\n" {
					t.Fatalf("status ACL result %d/%q/%q", code, out.String(), stderr.String())
				}
				if len(fixture.mutatingCalls()) != 0 {
					t.Fatal("ACL rejection mutated manager")
				}
			})
		}
	}
}

func namedGroupACL(group uint32) []byte {
	entries := []posixacl.Entry{{Tag: posixacl.TagUserObj, Perm: 7, ID: ^uint32(0)}, {Tag: posixacl.TagGroupObj, Perm: 5, ID: ^uint32(0)}, {Tag: posixacl.TagGroup, Perm: 7, ID: group}, {Tag: posixacl.TagMask, Perm: 7, ID: ^uint32(0)}, {Tag: posixacl.TagOther, Perm: 5, ID: ^uint32(0)}}
	var data bytes.Buffer
	_ = binary.Write(&data, binary.LittleEndian, uint32(2))
	for _, entry := range entries {
		_ = binary.Write(&data, binary.LittleEndian, uint16(entry.Tag))
		_ = binary.Write(&data, binary.LittleEndian, entry.Perm)
		_ = binary.Write(&data, binary.LittleEndian, entry.ID)
	}
	return data.Bytes()
}
