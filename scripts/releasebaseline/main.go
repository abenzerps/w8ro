package main

import (
	"bytes"
	"crypto/sha256"
	"debug/macho"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

const minimumRuns = 20

var fullObjectID = regexp.MustCompile(`^[0-9a-f]{40}$|^[0-9a-f]{64}$`)

type artifactInfo struct {
	bytes            int64
	sha256           string
	segments         []segmentInfo
	sections         []sectionInfo
	segmentFileBytes uint64
	paddingFileBytes uint64
}

type segmentInfo struct {
	name      string
	fileBytes uint64
	vmBytes   uint64
}

type sectionInfo struct {
	segment string
	name    string
	bytes   uint64
	storage string
}

type fileRange struct {
	offset uint64
	end    uint64
}

type commandSpec struct {
	name       string
	args       []string
	wantStdout string
}

type commandSamples struct {
	cold []time.Duration
	warm []time.Duration
}

type durationSummary struct {
	median time.Duration
	max    time.Duration
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "w8ro release baseline: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, output io.Writer) (returnErr error) {
	flags := flag.NewFlagSet("releasebaseline", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	artifactPath := flags.String("artifact", "", "release artifact path")
	measurementParent := flags.String("measurement-parent", "", "safe parent for isolated measurement homes")
	sourceCommit := flags.String("source-commit", "", "source object ID stamped into the artifact")
	productVersion := flags.String("version", "", "product version stamped into the artifact")
	runs := flags.Int("runs", 21, "cold/warm sample pairs")
	if err := flags.Parse(args); err != nil {
		return errors.New("invalid arguments")
	}
	if flags.NArg() != 0 || *artifactPath == "" || !filepath.IsAbs(*measurementParent) ||
		!fullObjectID.MatchString(*sourceCommit) || !validProductVersion(*productVersion) {
		return errors.New("artifact, full lowercase source commit and product version are required")
	}
	if *runs < minimumRuns {
		return fmt.Errorf("runs must be at least %d", minimumRuns)
	}
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return errors.New("measurement requires native macOS arm64")
	}

	artifact, err := inspectArtifact(*artifactPath)
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp(*measurementParent, ".w8ro-startup-baseline-")
	if err != nil {
		return fmt.Errorf("create isolated measurement root: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(root); err != nil && returnErr == nil {
			returnErr = fmt.Errorf("clean isolated measurement root: %w", err)
		}
	}()
	if err := os.Chmod(root, 0o700); err != nil { //nolint:gosec // This is a private directory; owner execute permission is required for traversal.
		return fmt.Errorf("protect isolated measurement root: %w", err)
	}

	specs := baselineCommands(*productVersion, *sourceCommit)

	for _, spec := range specs {
		if err := verifyCommand(*artifactPath, root, spec); err != nil {
			return err
		}
	}

	fmt.Fprintf(output, "artifact.source_commit=%s\n", *sourceCommit)
	fmt.Fprintf(output, "artifact.sha256=%s\n", artifact.sha256)
	fmt.Fprintf(output, "artifact.bytes=%d\n", artifact.bytes)
	fmt.Fprintln(output, "artifact.format=Mach-O 64-bit executable arm64")
	for _, segment := range artifact.segments {
		fmt.Fprintf(output, "segment|%s|file_bytes=%d|vm_bytes=%d\n",
			segment.name, segment.fileBytes, segment.vmBytes)
	}
	fmt.Fprintf(output, "file_layout.segment_file_bytes=%d\n", artifact.segmentFileBytes)
	fmt.Fprintf(output, "file_layout.padding_bytes=%d\n", artifact.paddingFileBytes)
	for _, section := range artifact.sections {
		fmt.Fprintf(output, "section|%s|%s|bytes=%d|storage=%s\n",
			section.segment, section.name, section.bytes, section.storage)
	}

	for _, spec := range specs {
		samples, err := measureCommand(*artifactPath, root, spec, *runs)
		if err != nil {
			return err
		}
		if err := writeSamples(output, spec, "cold", samples.cold); err != nil {
			return err
		}
		if err := writeSamples(output, spec, "warm", samples.warm); err != nil {
			return err
		}
	}
	return nil
}

func baselineCommands(productVersion, sourceCommit string) []commandSpec {
	return []commandSpec{
		{
			name:       "version",
			args:       []string{"version"},
			wantStdout: "w8ro " + productVersion + "\nrevision " + sourceCommit + "\n",
		},
		{
			name:       "help",
			args:       []string{"help"},
			wantStdout: app.CommandHelp(""),
		},
	}
}

func validProductVersion(value string) bool {
	return value != "" && value[0] == 'v'
}

func inspectArtifact(path string) (artifactInfo, error) {
	stat, err := os.Stat(path)
	if err != nil {
		return artifactInfo{}, fmt.Errorf("inspect artifact: %w", err)
	}
	if !stat.Mode().IsRegular() || stat.Mode().Perm()&0o111 == 0 {
		return artifactInfo{}, errors.New("artifact must be a regular executable file")
	}

	file, err := os.Open(path)
	if err != nil {
		return artifactInfo{}, fmt.Errorf("open artifact: %w", err)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		_ = file.Close()
		return artifactInfo{}, fmt.Errorf("hash artifact: %w", err)
	}
	if err := file.Close(); err != nil {
		return artifactInfo{}, fmt.Errorf("close artifact: %w", err)
	}

	machO, err := macho.Open(path)
	if err != nil {
		return artifactInfo{}, fmt.Errorf("parse Mach-O artifact: %w", err)
	}
	defer func() { _ = machO.Close() }()
	if machO.Magic != macho.Magic64 || machO.Cpu != macho.CpuArm64 || machO.Type != macho.TypeExec {
		return artifactInfo{}, errors.New("artifact must be a 64-bit arm64 Mach-O executable")
	}

	result := artifactInfo{
		bytes:  stat.Size(),
		sha256: hex.EncodeToString(hash.Sum(nil)),
	}
	artifactBytes := uint64(stat.Size()) //nolint:gosec // The admitted regular Mach-O file has a nonnegative file size.
	var ranges []fileRange
	for _, load := range machO.Loads {
		segment, ok := load.(*macho.Segment)
		if !ok {
			continue
		}
		result.segments = append(result.segments, segmentInfo{
			name:      segment.Name,
			fileBytes: segment.Filesz,
			vmBytes:   segment.Memsz,
		})
		if segment.Offset > artifactBytes || segment.Filesz > artifactBytes-segment.Offset ||
			segment.Filesz > artifactBytes-result.segmentFileBytes {
			return artifactInfo{}, errors.New("Mach-O segment file sizes exceed artifact size")
		}
		result.segmentFileBytes += segment.Filesz
		if segment.Filesz > 0 {
			ranges = append(ranges, fileRange{offset: segment.Offset, end: segment.Offset + segment.Filesz})
		}
	}
	sort.Slice(ranges, func(left, right int) bool { return ranges[left].offset < ranges[right].offset })
	var cursor uint64
	for _, current := range ranges {
		if current.offset < cursor {
			return artifactInfo{}, errors.New("Mach-O file-backed segments overlap")
		}
		result.paddingFileBytes += current.offset - cursor
		cursor = current.end
	}
	result.paddingFileBytes += artifactBytes - cursor
	if result.segmentFileBytes+result.paddingFileBytes != artifactBytes {
		return artifactInfo{}, errors.New("Mach-O file layout does not reconcile to artifact size")
	}
	for _, section := range machO.Sections {
		result.sections = append(result.sections, sectionInfo{
			segment: section.Seg,
			name:    section.Name,
			bytes:   section.Size,
			storage: sectionStorage(section.Flags),
		})
	}
	return result, nil
}

func sectionStorage(flags uint32) string {
	switch flags & 0xff {
	case 0x1, 0xc, 0x12:
		return "zerofill"
	default:
		return "file"
	}
}

func verifyCommand(artifactPath, root string, spec commandSpec) error {
	verifyRoot := filepath.Join(root, "verify-"+spec.name)
	home := filepath.Join(verifyRoot, "home")
	work := filepath.Join(verifyRoot, "work")
	temporary := filepath.Join(verifyRoot, "tmp")
	for _, path := range []string{home, work, temporary} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return fmt.Errorf("prepare %s verification: %w", spec.name, err)
		}
		if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // This is a private directory; owner execute permission is required for traversal.
			return fmt.Errorf("protect %s verification: %w", spec.name, err)
		}
	}
	before, err := snapshotTree(verifyRoot)
	if err != nil {
		return fmt.Errorf("snapshot %s verification: %w", spec.name, err)
	}
	_, err = runCommand(artifactPath, work, home, temporary, spec)
	if err != nil {
		return fmt.Errorf("verify %s: %w", spec.name, err)
	}
	after, err := snapshotTree(verifyRoot)
	if err != nil {
		return fmt.Errorf("snapshot %s verification result: %w", spec.name, err)
	}
	if !bytes.Equal(before, after) {
		return fmt.Errorf("%s verification mutated its isolated filesystem", spec.name)
	}
	return nil
}

func measureCommand(artifactPath, root string, spec commandSpec, runs int) (commandSamples, error) {
	result := commandSamples{
		cold: make([]time.Duration, 0, runs),
		warm: make([]time.Duration, 0, runs),
	}
	for index := 0; index < runs; index++ {
		sampleRoot := filepath.Join(root, fmt.Sprintf("sample-%s-%02d", spec.name, index+1))
		home := filepath.Join(sampleRoot, "home")
		work := filepath.Join(sampleRoot, "work")
		temporary := filepath.Join(sampleRoot, "tmp")
		for _, path := range []string{home, work, temporary} {
			if err := os.MkdirAll(path, 0o700); err != nil {
				return commandSamples{}, fmt.Errorf("prepare %s sample %d: %w", spec.name, index+1, err)
			}
			if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // This is a private directory; owner execute permission is required for traversal.
				return commandSamples{}, fmt.Errorf("protect %s sample %d: %w", spec.name, index+1, err)
			}
		}

		sampleArtifact := filepath.Join(sampleRoot, "w8ro")
		if err := copyExecutable(artifactPath, sampleArtifact); err != nil {
			return commandSamples{}, fmt.Errorf("materialize %s sample %d: %w", spec.name, index+1, err)
		}
		before, err := snapshotTree(sampleRoot)
		if err != nil {
			return commandSamples{}, fmt.Errorf("snapshot %s sample %d: %w", spec.name, index+1, err)
		}

		cold, err := runCommand(sampleArtifact, work, home, temporary, spec)
		if err != nil {
			return commandSamples{}, fmt.Errorf("cold %s sample %d: %w", spec.name, index+1, err)
		}
		warm, err := runCommand(sampleArtifact, work, home, temporary, spec)
		if err != nil {
			return commandSamples{}, fmt.Errorf("warm %s sample %d: %w", spec.name, index+1, err)
		}
		after, err := snapshotTree(sampleRoot)
		if err != nil {
			return commandSamples{}, fmt.Errorf("snapshot %s sample %d result: %w", spec.name, index+1, err)
		}
		if !bytes.Equal(before, after) {
			return commandSamples{}, fmt.Errorf("%s sample %d mutated its isolated filesystem", spec.name, index+1)
		}
		result.cold = append(result.cold, cold)
		result.warm = append(result.warm, warm)
		if err := os.RemoveAll(sampleRoot); err != nil {
			return commandSamples{}, fmt.Errorf("clean %s sample %d: %w", spec.name, index+1, err)
		}
	}
	return result, nil
}

func copyExecutable(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o500) //nolint:gosec // The measured executable is intentionally owner read/execute only.
	if err != nil {
		_ = input.Close()
		return err
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = input.Close()
		_ = output.Close()
		return err
	}
	if err := input.Close(); err != nil {
		_ = output.Close()
		return err
	}
	if err := output.Sync(); err != nil {
		_ = output.Close()
		return err
	}
	if err := output.Close(); err != nil {
		return err
	}
	return os.Chmod(destination, 0o500) //nolint:gosec // The measured executable is intentionally owner read/execute only.
}

func runCommand(path, work, home, temporary string, spec commandSpec) (time.Duration, error) {
	command := exec.Command(path, spec.args...)
	command.Dir = work
	command.Env = []string{
		"HOME=" + home,
		"LANG=C",
		"LC_ALL=C",
		"PATH=/usr/bin:/bin",
		"TERM=dumb",
		"TMPDIR=" + temporary,
		"TZ=UTC",
	}
	command.Stdin = bytes.NewReader(nil)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	start := time.Now()
	err := command.Run()
	elapsed := time.Since(start)
	if err != nil {
		return 0, fmt.Errorf("exit: %w", err)
	}
	if stdout.String() != spec.wantStdout || stderr.Len() != 0 {
		return 0, fmt.Errorf("output mismatch: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	return elapsed, nil
}

func snapshotTree(root string) ([]byte, error) {
	var records []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		record := relative + "|" + info.Mode().String() + "|" + strconv.FormatInt(info.Size(), 10)
		if info.Mode().IsRegular() {
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(content)
			record += "|" + hex.EncodeToString(sum[:])
		} else if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			record += "|" + target
		}
		records = append(records, record)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(records)
	return []byte(strings.Join(records, "\n")), nil
}

func summarize(samples []time.Duration) (durationSummary, error) {
	if len(samples) == 0 {
		return durationSummary{}, errors.New("duration samples are empty")
	}
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(left, right int) bool { return sorted[left] < sorted[right] })
	middle := len(sorted) / 2
	median := sorted[middle]
	if len(sorted)%2 == 0 {
		median = sorted[middle-1] + (sorted[middle]-sorted[middle-1])/2
	}
	return durationSummary{median: median, max: sorted[len(sorted)-1]}, nil
}

func writeSamples(output io.Writer, spec commandSpec, phase string, samples []time.Duration) error {
	summary, err := summarize(samples)
	if err != nil {
		return err
	}
	nanoseconds := make([]string, 0, len(samples))
	for _, sample := range samples {
		nanoseconds = append(nanoseconds, strconv.FormatInt(sample.Nanoseconds(), 10))
	}
	_, err = fmt.Fprintf(output,
		"startup|command=%s|argv=%s|phase=%s|n=%d|median_ns=%d|max_ns=%d|samples_ns=%s\n",
		spec.name,
		strconv.Quote(strings.Join(spec.args, " ")),
		phase,
		len(samples),
		summary.median.Nanoseconds(),
		summary.max.Nanoseconds(),
		strings.Join(nanoseconds, ","),
	)
	return err
}
