package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/abenzerps/w8ro/internal/providers"
)

const maxProfileFileBytes = 4 << 10

// decodedProfile owns only private, process-local values. It is never serialized
// to diagnostics or evidence; import uses an explicit private file projection.
type decodedProfile struct {
	values map[string][]byte
}

func (profile *decodedProfile) dispose() {
	if profile != nil {
		for name, value := range profile.values {
			clear(value)
			delete(profile.values, name)
		}
	}
}

func invalidProfile() error { return errors.New(codeSourceInvalid) }

func profileIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range []byte(value) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != ':' && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

func decodeProfileFile(document []byte, filename string, spec providers.ProfileSpec) (profile *decodedProfile, err error) {
	if len(document) == 0 || len(document) > maxProfileFileBytes || !utf8.Valid(document) ||
		filename != spec.Provider+".json" {
		return nil, invalidProfile()
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	profile = &decodedProfile{values: make(map[string][]byte)}
	defer func() {
		if err != nil {
			profile.dispose()
			profile = nil
		}
	}()
	if !profileDelimiter(decoder, '{') {
		return profile, invalidProfile()
	}
	seen := make(map[string]bool)
	for decoder.More() {
		name, ok := profileString(decoder)
		if !ok || seen[name] {
			return profile, invalidProfile()
		}
		seen[name] = true
		switch name {
		case "schema_version":
			token, tokenErr := decoder.Token()
			if tokenErr != nil || token != json.Number("1") {
				return profile, invalidProfile()
			}
		case "provider", "profile_id", "profile_version":
			value, valid := profileString(decoder)
			if !valid || !profileIdentifier(value) {
				return profile, invalidProfile()
			}
			expected := spec.Provider
			if name == "profile_id" {
				expected = spec.ProfileID
			}
			if name == "profile_version" {
				expected = spec.ProfileVersion
			}
			if value != expected {
				return profile, invalidProfile()
			}
		case "values":
			if readProfileValueTokens(decoder, spec, profile) != nil {
				return profile, invalidProfile()
			}
		default:
			return profile, invalidProfile()
		}
	}
	if len(seen) != 5 || !profileDelimiter(decoder, '}') || decoder.InputOffset() != int64(len(document)) {
		return profile, invalidProfile()
	}
	return profile, nil
}

func profileDelimiter(decoder *json.Decoder, expected json.Delim) bool {
	token, err := decoder.Token()
	return err == nil && token == expected
}

func profileString(decoder *json.Decoder) (string, bool) {
	token, err := decoder.Token()
	value, ok := token.(string)
	return value, err == nil && ok
}

func readProfileValueTokens(decoder *json.Decoder, spec providers.ProfileSpec, profile *decodedProfile) error {
	if !profileDelimiter(decoder, '{') {
		return invalidProfile()
	}
	for decoder.More() {
		name, ok := profileString(decoder)
		if !ok {
			return invalidProfile()
		}
		if _, exists := profile.values[name]; exists {
			return invalidProfile()
		}
		var required *providers.ProfileValueSpec
		for index := range spec.Values {
			if spec.Values[index].Name == name {
				required = &spec.Values[index]
				break
			}
		}
		if required == nil {
			return invalidProfile()
		}
		value, err := profileValueBytes(decoder, *required)
		if err != nil {
			return err
		}
		profile.values[name] = value
	}
	if len(profile.values) != len(spec.Values) || !profileDelimiter(decoder, '}') {
		return invalidProfile()
	}
	return nil
}

// profileFileOps is a per-call, package-private test seam. Production passes its
// zero value and uses the real fstat result and effective uid without mutation.
type profileFileOps struct {
	afterStat         func(directory bool, stat *unix.Stat_t)
	afterAncestorStat func(stat *unix.Stat_t)
}

func checkedProfileAncestor(fd int, ops profileFileOps) error {
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil {
		return invalidProfile()
	}
	if ops.afterAncestorStat != nil {
		ops.afterAncestorStat(&stat)
	}
	mode := uint32(stat.Mode)
	stickyRoot := stat.Uid == 0 && mode&unix.S_ISVTX != 0
	if mode&unix.S_IFMT != unix.S_IFDIR ||
		(stat.Uid != 0 && stat.Uid != uint32(os.Geteuid())) || //nolint:gosec // Effective UID has the native unsigned representation.
		(mode&0o002 != 0 && !stickyRoot) {
		return invalidProfile()
	}
	return nil
}

func checkedProfileStat(file *os.File, directory bool, ops profileFileOps) error {
	var stat unix.Stat_t
	if unix.Fstat(int(file.Fd()), &stat) != nil {
		return invalidProfile()
	}
	if ops.afterStat != nil {
		ops.afterStat(directory, &stat)
	}
	kind, mode := uint32(unix.S_IFREG), uint32(0o600)
	if directory {
		kind, mode = unix.S_IFDIR, 0o700
	}
	if uint32(stat.Mode)&unix.S_IFMT != kind || uint32(stat.Mode)&0o7777 != mode ||
		stat.Uid != uint32(os.Geteuid()) || (!directory && (stat.Nlink != 1 || stat.Size > maxProfileFileBytes)) { //nolint:gosec // Native file descriptors, ownership IDs and mode bits preserve their OS representation.
		return invalidProfile()
	}
	return nil
}

const profileDirectoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK

// openProfileDirectory walks from / using descriptors. No path component may
// redirect the read to a symlink target between validation and use, and every
// intermediate ancestor directory must be owned by root or the effective uid
// without non-sticky world-writable permissions.
func openProfileDirectory(path string, ops profileFileOps) (*os.File, error) {
	cleaned, err := cleanAbsolute(path)
	if err != nil || cleaned != path {
		return nil, invalidProfile()
	}
	fd, err := unix.Open("/", profileDirectoryFlags, 0)
	if err != nil {
		return nil, invalidProfile()
	}
	if checkedProfileAncestor(fd, ops) != nil {
		_ = unix.Close(fd)
		return nil, invalidProfile()
	}
	components := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	for index, component := range components {
		next, openErr := unix.Openat(fd, component, profileDirectoryFlags, 0)
		_ = unix.Close(fd)
		if openErr != nil {
			return nil, invalidProfile()
		}
		fd = next
		if index < len(components)-1 && checkedProfileAncestor(fd, ops) != nil {
			_ = unix.Close(fd)
			return nil, invalidProfile()
		}
	}
	return os.NewFile(uintptr(fd), cleaned), nil
}

func readProfilesDirectory(path string, specs []providers.ProfileSpec) (map[string]*decodedProfile, error) {
	return readProfilesDirectoryWithOps(path, specs, profileFileOps{})
}

func readProfilesDirectoryWithOps(path string, specs []providers.ProfileSpec, ops profileFileOps) (profiles map[string]*decodedProfile, err error) {
	directory, err := openProfileDirectory(path, ops)
	if err != nil {
		return nil, invalidProfile()
	}
	defer func() { _ = directory.Close() }()
	if checkedProfileStat(directory, true, ops) != nil {
		return nil, invalidProfile()
	}
	// Read a bounded inventory from the admitted directory descriptor itself.
	names, readErr := directory.Readdirnames(len(specs) + 1)
	if readErr != nil && readErr != io.EOF {
		return nil, invalidProfile()
	}
	if len(names) != len(specs) {
		return nil, invalidProfile()
	}
	expected := make(map[string]providers.ProfileSpec, len(specs))
	for _, spec := range specs {
		if !profileIdentifier(spec.Provider) || strings.ContainsAny(spec.Provider, ":.") {
			return nil, invalidProfile()
		}
		name := spec.Provider + ".json"
		if _, exists := expected[name]; exists {
			return nil, invalidProfile()
		}
		expected[name] = spec
	}
	profiles = make(map[string]*decodedProfile, len(specs))
	defer func() {
		if err != nil {
			disposeProfiles(profiles)
			profiles = nil
		}
	}()
	for _, name := range names {
		spec, found := expected[name]
		if !found {
			return profiles, invalidProfile()
		}
		profile, readErr := readProfileAt(directory, name, spec, ops)
		if readErr != nil {
			return profiles, invalidProfile()
		}
		profiles[spec.Provider] = profile
	}
	return profiles, nil
}

func readProfileAt(directory *os.File, name string, spec providers.ProfileSpec, ops profileFileOps) (*decodedProfile, error) {
	fd, err := unix.Openat(int(directory.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, invalidProfile()
	}
	file := os.NewFile(uintptr(fd), name)
	defer func() { _ = file.Close() }()
	if checkedProfileStat(file, false, ops) != nil {
		return nil, invalidProfile()
	}
	document, err := io.ReadAll(io.LimitReader(file, maxProfileFileBytes+1))
	defer clear(document)
	if err != nil || checkedProfileStat(file, false, profileFileOps{}) != nil {
		return nil, invalidProfile()
	}
	return decodeProfileFile(document, name, spec)
}

func disposeProfiles(profiles map[string]*decodedProfile) {
	for _, profile := range profiles {
		profile.dispose()
	}
}

// Decode only the private value token into mutable byte buffers. Metadata/key
// tokens may be strings; no secret value is materialized as a Go string.
func profileValueBytes(decoder *json.Decoder, spec providers.ProfileValueSpec) (value []byte, err error) {
	var raw json.RawMessage
	if decoder.Decode(&raw) != nil {
		clear(raw)
		return nil, invalidProfile()
	}
	defer clear(raw)
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, invalidProfile()
	}
	defer func() {
		if err != nil {
			clear(value)
			value = nil
		}
	}()
	value = make([]byte, 0, min(len(raw)-2, spec.MaxBytes))
	for i := 1; i < len(raw)-1; i++ {
		c := raw[i]
		if c == '\\' {
			i++
			switch raw[i] {
			case '"', '\\', '/':
				c = raw[i]
			case 'u':
				if i+4 >= len(raw)-1 {
					return value, invalidProfile()
				}
				var decoded uint16
				for j := 0; j < 4; j++ {
					i++
					digit := raw[i]
					switch {
					case digit >= '0' && digit <= '9':
						digit -= '0'
					case digit >= 'a' && digit <= 'f':
						digit = digit - 'a' + 10
					case digit >= 'A' && digit <= 'F':
						digit = digit - 'A' + 10
					default:
						return value, invalidProfile()
					}
					decoded = decoded*16 + uint16(digit)
				}
				if decoded < 0x21 || decoded > 0x7e {
					return value, invalidProfile()
				}
				c = byte(decoded)
			default:
				return value, invalidProfile()
			}
		}
		if c < 0x21 || c > 0x7e || len(value) >= spec.MaxBytes {
			return value, invalidProfile()
		}
		value = append(value, c)
	}
	if len(value) < spec.MinBytes {
		return value, invalidProfile()
	}
	return value, nil
}
