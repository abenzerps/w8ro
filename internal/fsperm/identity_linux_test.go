//go:build linux

package fsperm

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const testPasswd = "root:x:0:0:root:/root:/bin/sh\nalice:x:1000:1000::/home/alice:/bin/sh\n"
const testGroup = "root:x:0:\nalice:x:1000:\n"

func TestPolicyFromSource(t *testing.T) {
	for _, tt := range []struct {
		name, passwd, group string
		want                bool
	}{
		{"private-primary-member", testPasswd, testGroup, true},
		{"explicit-self", testPasswd, "root:x:0:\nalice:x:1000:alice\n", true},
		{"additional-member", testPasswd, "alice:x:1000:alice,bob\n", false},
		{"second-primary", testPasswd + "bob:x:1001:1000::/home/bob:/bin/sh\n", testGroup, false},
		{"empty-group-without-owner", strings.ReplaceAll(testPasswd, "1000:1000", "1000:1001"), testGroup, false},
		{"missing-passwd-user", "root:x:0:0:root:/root:/bin/sh\n", testGroup, false},
		{"malformed-passwd", testPasswd + "broken\n", testGroup, false},
		{"malformed-group", testPasswd, testGroup + "broken\n", false},
		{"duplicate-uid", testPasswd + "bob:x:1000:1001::/:/bin/sh\n", testGroup, false},
		{"duplicate-gid", testPasswd, testGroup + "other:x:1000:\n", false},
		{"overflow", strings.ReplaceAll(testPasswd, "1000:1000", "4294967296:1000"), testGroup, false},
		{"no-final-newline", strings.TrimSuffix(testPasswd, "\n"), testGroup, false},
		{"oversized-passwd", strings.Repeat("x", identityLimit+1), testGroup, false},
		{"oversized-group", testPasswd, strings.Repeat("x", identityLimit+1), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			passwd, group := filepath.Join(root, "passwd"), filepath.Join(root, "group")
			if err := os.WriteFile(passwd, []byte(tt.passwd), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(group, []byte(tt.group), 0600); err != nil {
				t.Fatal(err)
			}
			facts := func(fd int) (unix.Stat_t, error) { st, err := statIdentity(fd); st.Uid = 0; return st, err }
			got := loadSource(1000, source{passwd, group, facts})
			if got.Private != tt.want || got.Owner != 1000 || tt.want && got.Primary != 1000 {
				t.Fatalf("policy %+v want private=%v", got, tt.want)
			}
		})
	}
}

func TestIdentitySourceFailsClosed(t *testing.T) {
	for _, name := range []string{"owner", "group-write", "other-write", "directory", "read-error", "missing", "symlink", "stat-drift"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			passwd, group := filepath.Join(root, "passwd"), filepath.Join(root, "group")
			if err := os.WriteFile(passwd, []byte(testPasswd), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(group, []byte(testGroup), 0600); err != nil {
				t.Fatal(err)
			}
			calls := 0
			facts := func(fd int) (unix.Stat_t, error) {
				st, err := statIdentity(fd)
				st.Uid = 0
				calls++
				switch name {
				case "owner":
					st.Uid = 1
				case "group-write":
					st.Mode |= 0020
				case "other-write":
					st.Mode |= 0002
				case "directory":
					st.Mode = unix.S_IFDIR | 0755
				case "read-error":
					err = errors.New("unavailable")
				case "stat-drift":
					if calls > 1 {
						st.Gid++
					}
				}
				return st, err
			}
			if name == "missing" {
				passwd = filepath.Join(root, "missing")
			}
			if name == "symlink" {
				link := filepath.Join(root, "link")
				if err := os.Symlink(passwd, link); err != nil {
					t.Fatal(err)
				}
				passwd = link
			}
			if got := loadSource(1000, source{passwd, group, facts}); got.Private {
				t.Fatalf("unsafe source admitted: %+v", got)
			}
		})
	}
}

func FuzzPolicyFromText(f *testing.F) {
	f.Add(testPasswd, testGroup)
	f.Add("invalid\n", testGroup)
	f.Fuzz(func(t *testing.T, passwd, group string) {
		got := policyFromText(1000, passwd, group)
		if got.Owner != 1000 {
			t.Fatal("changed owner")
		}
		if got.Private && Admit(0777, got.Primary, ScopeOwned, got).Allowed {
			t.Fatal("other-write admitted")
		}
	})
}
