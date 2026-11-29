//go:build linux

package fsperm

import (
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const identityLimit = 1 << 20

type source struct {
	passwd, group string
	facts         func(int) (unix.Stat_t, error)
}

func Load(euid uint32) Policy {
	return loadSource(euid, source{"/etc/passwd", "/etc/group", statIdentity})
}

func statIdentity(fd int) (unix.Stat_t, error) {
	var st unix.Stat_t
	err := unix.Fstat(fd, &st)
	return st, err
}

func readIdentity(path string, facts func(int) (unix.Stat_t, error)) (string, bool) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", false
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	st, err := facts(fd)
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != 0 || st.Mode&0o022 != 0 || st.Size < 0 || st.Size > identityLimit {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(f, identityLimit+1))
	if err != nil || len(data) > identityLimit || int64(len(data)) != st.Size || len(data) == 0 || data[len(data)-1] != '\n' {
		return "", false
	}
	after, err := facts(fd)
	if err != nil || st.Dev != after.Dev || st.Ino != after.Ino || st.Uid != after.Uid || st.Gid != after.Gid || st.Mode != after.Mode || st.Size != after.Size || st.Mtim != after.Mtim || st.Ctim != after.Ctim {
		return "", false
	}
	return string(data), true
}

func loadSource(euid uint32, s source) Policy {
	strict := Policy{Owner: euid}
	passwd, ok := readIdentity(s.passwd, s.facts)
	if !ok {
		return strict
	}
	group, ok := readIdentity(s.group, s.facts)
	if !ok {
		return strict
	}
	return policyFromText(euid, passwd, group)
}

type account struct {
	name     string
	uid, gid uint32
}

func numeric(s string) (uint32, bool) {
	if s == "" {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(s, 10, 32)
	return uint32(n), err == nil
}

func validName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c <= 0x20 || c == 0x7f || c == ':' || c == ',' {
			return false
		}
	}
	return true
}

func policyFromText(euid uint32, passwd, group string) Policy {
	strict := Policy{Owner: euid}
	accounts := []account{}
	names, uids := map[string]bool{}, map[uint32]bool{}
	var owner account
	found := false
	for _, line := range strings.Split(strings.TrimSuffix(passwd, "\n"), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) != 7 || !validName(fields[0]) || strings.ContainsAny(line, "\x00\r") {
			return strict
		}
		uid, uok := numeric(fields[2])
		gid, gok := numeric(fields[3])
		if !uok || !gok || names[fields[0]] || uids[uid] {
			return strict
		}
		names[fields[0]], uids[uid] = true, true
		a := account{fields[0], uid, gid}
		accounts = append(accounts, a)
		if uid == euid {
			owner, found = a, true
		}
	}
	if !found {
		return strict
	}
	gids, groups := map[uint32]bool{}, map[string]bool{}
	matched := false
	for _, line := range strings.Split(strings.TrimSuffix(group, "\n"), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) != 4 || !validName(fields[0]) || strings.ContainsAny(line, "\x00\r") {
			return strict
		}
		gid, ok := numeric(fields[2])
		if !ok || gids[gid] || groups[fields[0]] {
			return strict
		}
		gids[gid], groups[fields[0]] = true, true
		members := []string{}
		if fields[3] != "" {
			members = strings.Split(fields[3], ",")
		}
		for _, member := range members {
			if !validName(member) {
				return strict
			}
			if gid == owner.gid && member != owner.name {
				return strict
			}
		}
		if gid == owner.gid {
			matched = true
		}
	}
	if !matched {
		return strict
	}
	for _, a := range accounts {
		if a.gid == owner.gid && a.uid != euid {
			return strict
		}
	}
	return Policy{Owner: euid, Primary: owner.gid, Private: true}
}
