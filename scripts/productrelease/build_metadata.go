package main

import (
	"debug/buildinfo"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"strings"

	"golang.org/x/sys/unix"
)

type buildTarget struct{ name, goos, goarch, goarm64 string }

var releaseTargets = []buildTarget{{"w8ro-darwin-arm64", "darwin", "arm64", "v8.0"}, {"w8ro-linux-amd64", "linux", "amd64", ""}}

const versionSymbol = "github.com/abenzerps/w8ro/internal/version.buildVersion"
const revisionSymbol = "github.com/abenzerps/w8ro/internal/version.buildRevision"

func nativeDarwin(t buildTarget) bool {
	return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" && t.goos == "darwin"
}

func verifyBuildBinary(path string, target buildTarget, version, commit string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return failure("build_metadata_invalid", nil)
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()
	return verifyBuildBinaryFile(file, target, version, commit)
}

func verifyBuildBinaryFile(file *os.File, target buildTarget, version, commit string) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return failure("build_metadata_invalid", nil)
	}
	if err := rejectTestArtifact(file); err != nil {
		return err
	}
	info, err := buildinfo.Read(file)
	if err != nil {
		return failure("build_metadata_invalid", nil)
	}
	recorded, err := checkBuildSettings(info, target, version, commit)
	if err != nil {
		return err
	}
	if recorded {
		return nil
	}
	if err := verifyLinkedVersionFile(file, target, version, commit); err != nil {
		return failure("build_metadata_invalid", nil)
	}
	return nil
}

func checkBuildSettings(info *debug.BuildInfo, target buildTarget, version, commit string) (bool, error) {
	settings := map[string]string{}
	for _, setting := range info.Settings {
		if _, ok := settings[setting.Key]; ok {
			return false, failure("build_metadata_invalid", nil)
		}
		settings[setting.Key] = setting.Value
	}
	if settings["GOOS"] != target.goos || settings["GOARCH"] != target.goarch || settings["CGO_ENABLED"] != "0" {
		return false, failure("build_metadata_invalid", nil)
	}
	if settings["-tags"] != "" || testBuildMarker([]byte(settings["-ldflags"])) {
		return false, failure("test_artifact_refused", nil)
	}
	if flags, ok := settings["-ldflags"]; ok {
		tokens := strings.Fields(flags)
		for _, want := range []string{versionSymbol + "=" + version, revisionSymbol + "=" + commit} {
			count := 0
			symbol, _, _ := strings.Cut(want, "=")
			for i, token := range tokens {
				if i > 0 && tokens[i-1] == "-X" && strings.HasPrefix(token, symbol+"=") {
					if token != want {
						return false, failure("build_metadata_invalid", nil)
					}
					count++
				}
			}
			if count != 1 {
				return false, failure("build_metadata_invalid", nil)
			}
		}
		return true, nil
	}
	return false, nil
}

func linkedString(read func(uint64, uint64) ([]byte, error), address uint64, order binary.ByteOrder, want string) error {
	header, err := read(address, 16)
	if err != nil {
		return err
	}
	pointer, length := order.Uint64(header[:8]), order.Uint64(header[8:])
	if length != uint64(len(want)) || length > 4096 {
		return errors.New("linked string length")
	}
	value, err := read(pointer, length)
	if err != nil || string(value) != want {
		return errors.New("linked string mismatch")
	}
	return nil
}
func readSection(reader io.ReaderAt, base, size, address, length uint64) ([]byte, error) {
	if address < base || length > 4096 || address-base > size || length > size-(address-base) {
		return nil, errors.New("symbol outside section")
	}
	// ELF/Mach-O section offsets and release files are bounded before this read.
	offset := address - base
	if offset > 1<<63-1 {
		return nil, errors.New("symbol offset overflow")
	}
	data := make([]byte, int(length))
	_, err := reader.ReadAt(data, int64(offset))
	return data, err
}
func verifyLinkedVersionFile(reader io.ReaderAt, target buildTarget, version, commit string) error {
	values := map[string]string{versionSymbol: version, revisionSymbol: commit}
	if target.goos == "linux" {
		file, err := elf.NewFile(reader)
		if err != nil {
			return err
		}
		if file.Class != elf.ELFCLASS64 || file.Machine != elf.EM_X86_64 {
			return errors.New("wrong ELF target")
		}
		symbols, err := file.Symbols()
		if err != nil {
			return err
		}
		read := func(address, length uint64) ([]byte, error) {
			for _, section := range file.Sections {
				if address >= section.Addr && address-section.Addr < section.Size {
					return readSection(section, section.Addr, section.Size, address, length)
				}
			}
			return nil, errors.New("symbol section missing")
		}
		for _, symbol := range symbols {
			if want, ok := values[symbol.Name]; ok {
				if err := linkedString(read, symbol.Value, file.ByteOrder, want); err != nil {
					return err
				}
				delete(values, symbol.Name)
			}
		}
	} else {
		file, err := macho.NewFile(reader)
		if err != nil {
			return err
		}
		if file.Cpu != macho.CpuArm64 || file.Symtab == nil {
			return errors.New("wrong Mach-O target")
		}
		read := func(address, length uint64) ([]byte, error) {
			for _, section := range file.Sections {
				if address >= section.Addr && address-section.Addr < section.Size {
					return readSection(section, section.Addr, section.Size, address, length)
				}
			}
			return nil, errors.New("symbol section missing")
		}
		for _, symbol := range file.Symtab.Syms {
			name := strings.TrimPrefix(symbol.Name, "_")
			if want, ok := values[name]; ok {
				if err := linkedString(read, symbol.Value, file.ByteOrder, want); err != nil {
					return err
				}
				delete(values, name)
			}
		}
	}
	if len(values) != 0 {
		return errors.New("version symbols missing")
	}
	return nil
}
