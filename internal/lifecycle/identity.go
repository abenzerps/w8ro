package lifecycle

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/semver"
)

func CheckPlatform(file *os.File, platform string) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	switch platform {
	case "darwin/arm64":
		binary, err := macho.NewFile(file)
		if err != nil || binary.Cpu != macho.CpuArm64 || binary.Type != macho.TypeExec {
			return failure("candidate_invalid")
		}
	case "linux/amd64":
		binary, err := elf.NewFile(file)
		if err != nil || binary.Machine != elf.EM_X86_64 || binary.Class != elf.ELFCLASS64 || (binary.Type != elf.ET_EXEC && binary.Type != elf.ET_DYN) {
			return failure("candidate_invalid")
		}
	default:
		return failure("unsupported_platform")
	}
	return nil
}

const candidateIdentityBudget = 30 * time.Second

func inspectIdentity(ctx context.Context, path string, legacyAllowed bool, run func(context.Context, string, []string) ([]byte, int, error)) (Identity, bool, error) {
	return inspectIdentityWithBudget(ctx, path, legacyAllowed, run, 4*time.Second)
}

func inspectCandidateIdentity(ctx context.Context, path string, run func(context.Context, string, []string) ([]byte, int, error)) (Identity, error) {
	identity, _, err := inspectIdentityWithBudget(ctx, path, false, run, candidateIdentityBudget)
	return identity, err
}

func inspectIdentityWithBudget(ctx context.Context, path string, legacyAllowed bool, run func(context.Context, string, []string) ([]byte, int, error), budget time.Duration) (Identity, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	raw, exit, err := run(ctx, path, []string{"version", "--json"})
	if ctx.Err() != nil {
		return Identity{}, false, ctx.Err()
	}
	if err != nil {
		return Identity{}, false, err
	}
	if exit == 0 {
		var wire struct {
			Schema   int    `json:"schema_version"`
			Version  string `json:"version"`
			Revision string `json:"revision"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&wire) != nil || wire.Schema != 1 || !validIdentity(Identity{wire.Version, wire.Revision}) {
			return Identity{}, false, failure("candidate_invalid")
		}
		var extra any
		if decoder.Decode(&extra) != io.EOF {
			return Identity{}, false, failure("candidate_invalid")
		}
		return Identity{wire.Version, wire.Revision}, false, nil
	}
	if !legacyAllowed {
		return Identity{}, false, failure("candidate_invalid")
	}
	raw, exit, err = run(ctx, path, []string{"version"})
	if ctx.Err() != nil {
		return Identity{}, false, ctx.Err()
	}
	if err != nil || exit != 0 {
		return Identity{}, false, failure("installed_invalid")
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) != 3 || lines[2] != "" || !strings.HasPrefix(lines[0], "w8ro ") || !strings.HasPrefix(lines[1], "revision ") {
		return Identity{}, false, failure("installed_invalid")
	}
	identity := Identity{strings.TrimPrefix(lines[0], "w8ro "), strings.TrimPrefix(lines[1], "revision ")}
	if !validIdentity(identity) {
		return Identity{}, false, failure("installed_invalid")
	}
	return identity, true, nil
}

func validIdentity(identity Identity) bool {
	if _, err := semver.Parse(identity.Version); err != nil {
		return false
	}
	if identity.Revision == "" || len(identity.Revision) > 128 {
		return false
	}
	for _, c := range identity.Revision {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '.' && c != '_' {
			return false
		}
	}
	return true
}

func newer(left, right string) bool {
	l, le := semver.Parse(left)
	r, re := semver.Parse(right)
	return le == nil && re == nil && semver.Compare(l, r) > 0
}

var errProcessBound = errors.New("binary identity process rejected")
